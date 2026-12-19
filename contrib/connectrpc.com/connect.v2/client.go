// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package connect

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/DataDog/dd-trace-go/v2/contrib/connectrpc.com/connecttrace"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
)

func (cfg *config) traceClient(ctx context.Context, spec connectrpc.Spec, next connectrpc.ClientFunc) (connectrpc.ClientStream, error) {
	info, ok := connectrpc.CallInfoForClientContext(ctx)
	if !ok {
		// Only outside of a connect.Client call: attach the CallInfo that the transport fills in
		// and that the call span is injected into.
		ctx, info = connectrpc.NewClientContext(ctx)
	}
	ctx, traced := cfg.core.ClaimCall(ctx, instrumentation.ComponentClient, spec.Procedure, info)
	if !traced {
		// A call to the same procedure that shares the CallInfo, such as one opened through another
		// client with the traced call's context, is passed through too: keep it in the trace. A call
		// to an untraced procedure sends no trace headers.
		passedThrough := cfg.core.PassedThroughTraced(ctx, instrumentation.ComponentClient, spec.Procedure, info)
		// A call to another procedure sharing the CallInfo may have replaced the traced call's
		// trace headers, which the interceptors and transport that next wraps may send while they
		// open the stream: inject them first. Those within this one may change them again.
		if !passedThrough {
			clearInjected(info.RequestHeader())
		} else {
			cfg.injectPassedThrough(ctx, spec.Procedure, info)
		}
		stream, err := next(ctx, spec)
		switch {
		case err != nil || !passedThrough:
		case cfg.sendsTraceHeaders(stream):
			cfg.injectPassedThrough(ctx, spec.Procedure, info)
		default:
			clearInjected(info.RequestHeader())
		}
		return stream, err
	}
	return cfg.traceClientCall(ctx, spec, info, next)
}

// injectPassedThrough injects into the request header of info the trace headers of the traced
// call to procedure that the call is passed through to.
func (cfg *config) injectPassedThrough(ctx context.Context, procedure string, info *connectrpc.CallInfo) {
	if target := cfg.core.PassedThroughTarget(ctx, procedure, info); target != nil {
		target.InjectPassedThrough()
		return
	}
	// The traced call is still opening its stream, and an interceptor within its tracing one may
	// have finished the application's span: inject the span that the opening started with, if any.
	// An opening that returns links the call to the trace headers that it injected, except a
	// stream without spans whose ctx has no span.
	header := info.RequestHeader()
	spanContext := cfg.core.PassedThroughSpanContext(ctx, procedure, info)
	keepAddedBaggage(header, func() { cfg.injectSpanContext(spanContext, header) })
}

func (cfg *config) traceClientCall(ctx context.Context, spec connectrpc.Spec, info *connectrpc.CallInfo, next connectrpc.ClientFunc) (stream connectrpc.ClientStream, err error) {
	unary := spec.StreamType == connectrpc.StreamTypeUnary
	var span *tracer.Span
	if unary || cfg.core.StreamCalls() {
		// The protocol is only known once the transport has opened the stream, and the span must
		// start before: the in-process transport serves the call on the context passed to next.
		span, ctx = cfg.core.StartCallSpan(ctx, instrumentation.ComponentClient, sharedSpec(spec), nil, info)
	} else {
		ctx = cfg.core.MarkHandled(ctx, instrumentation.ComponentClient, spec.Procedure, info)
	}
	var protocol *connecttrace.Protocol
	var guard connecttrace.Guard
	defer cfg.core.FinishOnOpenAbort(&guard, &span, func() *connecttrace.Protocol {
		if protocol == nil {
			// next didn't return a stream.
			protocol, _ = openedCall(span, spec, info, nil)
		}
		return protocol
	}, spec.Procedure)
	header := info.RequestHeader()
	var injected []injectedSlice
	returned := false
	// Before FinishOnOpenAbort finishes span.
	defer func() {
		if !returned {
			cfg.linkFailedOpen(ctx, spec.Procedure, info, header, injected)
		}
	}()
	guard.Run(func() {
		callerBaggage := appBaggage(header)
		// The interceptors and transport that next wraps may send the request header while they
		// open the stream: inject first, replacing the trace headers of an earlier call.
		cfg.inject(ctx, header)
		// A stream that sends no trace headers (see sendsTraceHeaders) gives back the application's
		// W3C baggage that the injection replaced. It is told now: an interceptor within this one
		// may remove the injected baggage, as a tracing one does for such a stream.
		replaced := replacedBaggage(header, callerBaggage)
		injected = injectedSlices(header)
		stream, err = next(ctx, spec)
		if err != nil {
			// No stream, so no Close: connect.Client returns the error as is.
			stream = nil
		}
		var peer connecttrace.PeerTags
		protocol, peer = openedCall(span, spec, info, stream)
		if err != nil {
			return
		}
		// An interceptor within this one, or a call that it made sharing the CallInfo, may have
		// changed the trace headers. The transport sends them when the stream opens, at its first
		// SendHeaders, Send, CloseSend or Receive (see prepare). Without a call span, they are the
		// application's span's, which the application may have finished while next opened the
		// stream: they are written back without reading it again.
		sendsTraceHeaders := cfg.sendsTraceHeaders(stream)
		switch {
		case !sendsTraceHeaders:
			dropTraceHeaders(header, replaced)
			injected = nil
		case injectionChanged(header, injected):
			keepAddedBaggage(header, func() {
				if span == nil {
					restoreInjected(header, injected)
					return
				}
				cfg.inject(ctx, header)
			})
			injected = injectedSlices(header)
		}
		// The calls passed through to this one get its trace headers from the stream or, without
		// spans, from the values injected: the call span, or without one the application's span,
		// may finish while the stream is open.
		if span != nil || cfg.core.StreamMessages() {
			traced := newClientStream(ctx, cfg, stream, span, spec, header, protocol, peer)
			if sendsTraceHeaders {
				traced.injectCtx, traced.injected = ctx, injected
			} else {
				traced.withoutTraceHeaders = true
			}
			traced.receiveAwaitsWrite = awaitsWrite(spec, info, stream)
			traced.closeSendDefers = streamPackage(stream) == inProcessPackage
			cfg.core.LinkPassThroughTarget(ctx, traced)
			stream = traced
		} else if _, ok := tracer.SpanFromContext(ctx); ok {
			cfg.core.LinkPassThroughTarget(ctx, &injectedTarget{header: header, injected: injected})
		}
	})
	returned = true
	if err != nil {
		cfg.linkFailedOpen(ctx, spec.Procedure, info, header, injected)
		cfg.core.FinishSpan(span, err, connecttrace.SpanFinish{Procedure: spec.Procedure, Protocol: protocol, CallContext: ctx})
	}
	return stream, err
}

// linkFailedOpen links the trace headers that the call to procedure that ctx is marked as handling
// injected into header to the call, whose stream failed to open, unless the stream linked itself.
// The calls passed through to the call then don't read the span of ctx: the call span, if any, is
// about to finish, and the application may finish its own before a call is passed through.
func (cfg *config) linkFailedOpen(ctx context.Context, procedure string, info *connectrpc.CallInfo, header *connectrpc.Header, injected []injectedSlice) {
	if cfg.core.PassedThroughTarget(ctx, procedure, info) != nil {
		return
	}
	cfg.core.LinkPassThroughTarget(ctx, &injectedTarget{header: header, injected: injected})
}

// injectSpanContext replaces the trace headers that an earlier call injected into header with
// those of spanContext, unless it is nil.
func (cfg *config) injectSpanContext(spanContext *tracer.SpanContext, header *connectrpc.Header) {
	clearInjected(header)
	if spanContext == nil {
		return
	}
	carrier, merging := injectionCarrier(header, spanContext)
	cfg.core.InjectSpanContext(spanContext, carrier)
	merging.finish()
}

// injectedTarget is the connecttrace.PassThroughTarget of a client call without a traced stream:
// its stream failed to open, or has neither a call span nor message spans.
type injectedTarget struct {
	header   *connectrpc.Header
	injected []injectedSlice
}

// InjectPassedThrough implements connecttrace.PassThroughTarget: it writes back the values that
// the call injected.
func (t *injectedTarget) InjectPassedThrough() {
	keepAddedBaggage(t.header, func() { restoreInjected(t.header, t.injected) })
}

// openedCall returns the protocol and the peer of the call that next opened stream for, or failed
// or panicked opening one if stream is nil, and sets their tags on span. They are read once, by the
// goroutine that opens the stream: a later call that reuses the CallInfo resets them. A call that
// failed to open has them only if a transport carried it: an interceptor within this one may fail
// it before the transport runs, or after it opened the stream. A stream of connectinprocess's own
// types has its protocol whatever the CallInfo describes (see describes); a stream of connecthttp's
// that the CallInfo doesn't describe has an unknown one. Only a call that the CallInfo describes
// has a peer.
func openedCall(span *tracer.Span, spec connectrpc.Spec, info *connectrpc.CallInfo, stream connectrpc.ClientStream) (*connecttrace.Protocol, connecttrace.PeerTags) {
	protocol := connecttrace.ProtocolFor("")
	var peer connecttrace.PeerTags
	switch {
	case describes(spec, info, stream):
		protocol = transportProtocol(info)
		peer = connecttrace.NewPeerTags(info.PeerAddr)
	case streamPackage(stream) == inProcessPackage:
		protocol = connecttrace.InProcessProtocol()
	}
	connecttrace.SetProtocolTags(span, protocol, spec.Procedure)
	peer.Set(span)
	return protocol, peer
}

// carried reports whether the transport fields of info, which the transport that carries a call
// fills in with the call's Spec, may describe the call to spec. They describe another call when an
// interceptor within this one made a call to another procedure sharing the CallInfo, then failed
// this one or returned its own stream without calling the transport.
func carried(spec connectrpc.Spec, info *connectrpc.CallInfo) bool {
	return info.Spec.Procedure == spec.Procedure
}

// describes reports whether the transport fields of info describe stream, which next opened for
// the call to spec, or the call's failed opening if stream is nil. connect.Client resets them for
// each call sharing the CallInfo: once the transport has opened stream, an interceptor within this
// one may make a call to the same procedure through another transport, whose Spec matches (see
// carried), and return stream. A stream of connecthttp's own types is then told by the CallInfo's
// TransportInfo, which connecthttp sets to its ClientInfo, though not from a call through another
// connecthttp transport, and one of connectinprocess's by its Protocol, which connectinprocess
// leaves empty. Another stream, such as the wrapper of an interceptor within this one, which may
// hide either, is taken for the call that the CallInfo describes.
func describes(spec connectrpc.Spec, info *connectrpc.CallInfo, stream connectrpc.ClientStream) bool {
	if !carried(spec, info) {
		return false
	}
	switch streamPackage(stream) {
	case httpPackage:
		_, overHTTP := info.TransportInfo.(*connecthttp.ClientInfo)
		return overHTTP
	case inProcessPackage:
		return info.Protocol == ""
	}
	return true
}

// clientStream traces the operations of a client stream. Its call finishes the call span once the
// RPC has reached a terminal state (or its context is done) and no operation is in flight.
type clientStream struct {
	// stream is not embedded, so that no method skips the bookkeeping.
	stream connectrpc.ClientStream
	cfg    *config
	// span is nil with WithStreamCalls(false).
	span *tracer.Span
	spec connectrpc.Spec
	// header is the CallInfo's request header. No other CallInfo field is read once the stream is
	// open: a later call that reuses the CallInfo resets them.
	header   *connectrpc.Header
	protocol *connecttrace.Protocol
	// traceMessages is false for unary RPCs, which have no message spans.
	traceMessages bool
	// singleRequest and singleResponse are set when the caller sends, or receives, a single
	// message, as connect.Client does for unary and server-streaming, or unary and
	// client-streaming RPCs.
	singleRequest, singleResponse bool
	// sendEOFEnds is set on a single-request stream whose caller abandons it once SendHeaders or
	// Send returns io.EOF (see abandonsAfterSendEOF): the EOF is then the call's error. Otherwise,
	// as on other streams, Receive reports why the server ended the call.
	sendEOFEnds   bool
	messages      connecttrace.ClientMessages
	messageFinish connecttrace.SpanFinish
	// singleFinish classifies the message spans of the Send of a stream with sendEOFEnds, and of a
	// single-response stream's first Receive: they carry the call's only request or response, so
	// an io.EOF is an error.
	singleFinish connecttrace.SpanFinish
	// receiveStarted is set by the first Receive of a single-response stream. Only that Receive
	// uses responseDropped, which it sets if Close made it drop its error: it read no response.
	receiveStarted  atomic.Bool
	responseDropped bool
	closing         atomic.Bool
	// receiveAwaitsWrite is set on a stream whose first Receive may wait for a write-side operation
	// to send the request header (see awaitsWrite).
	receiveAwaitsWrite bool
	// closeSendDefers is set on a stream of connectinprocess's own types, whose CloseSend doesn't
	// send the request header (see prepare).
	closeSendDefers bool
	// prepareOnce runs prepare once, in the first operation that may send the request header.
	prepareOnce sync.Once
	// injectCtx holds the call span, if any, that the trace headers are injected from again, and
	// injected the value slices of header that the injection wrote once the stream was open, which
	// are written back instead (see injectAgain).
	injectCtx context.Context
	injected  []injectedSlice
	call      connecttrace.ClientCall
	// withoutTraceHeaders is set on a stream that sends no trace headers (see sendsTraceHeaders):
	// prepare removes those that a call sharing the CallInfo injected since the stream opened.
	withoutTraceHeaders bool
}

func newClientStream(ctx context.Context, cfg *config, stream connectrpc.ClientStream, span *tracer.Span, spec connectrpc.Spec, header *connectrpc.Header, protocol *connecttrace.Protocol, peer connecttrace.PeerTags) *clientStream {
	unary := spec.StreamType == connectrpc.StreamTypeUnary
	s := &clientStream{
		stream:         stream,
		cfg:            cfg,
		span:           span,
		spec:           spec,
		header:         header,
		protocol:       protocol,
		traceMessages:  !unary && cfg.core.StreamMessages(),
		singleRequest:  unary || spec.StreamType == connectrpc.StreamTypeServer,
		singleResponse: unary || spec.StreamType == connectrpc.StreamTypeClient,
		messageFinish:  connecttrace.SpanFinish{Procedure: spec.Procedure, Protocol: protocol, Mode: messageFinishMode, CallContext: ctx},
		singleFinish:   connecttrace.SpanFinish{Procedure: spec.Procedure, Protocol: protocol, CallContext: ctx},
	}
	s.sendEOFEnds = s.singleRequest && abandonsAfterSendEOF(spec.StreamType)
	if s.traceMessages {
		s.messages.Init(ctx, cfg.core, sharedSpec(spec), protocol, peer)
	}
	callFinish := connecttrace.SpanFinish{Procedure: spec.Procedure, Protocol: protocol, CallContext: ctx}
	if unary {
		// connecthttp reports a not-modified error only for a Connect GET answered with a 304, so
		// the request's HTTP method is GET whenever one is reported.
		callFinish.Mode = connecttrace.UnaryFinishMode(protocol, http.MethodGet, false)
	}
	s.call.Init(ctx, cfg.core, span, callFinish)
	return s
}

func (s *clientStream) SendHeaders() (err error) {
	traced := s.call.Begin()
	var noSpan *tracer.Span
	var guard connecttrace.Guard
	defer s.cfg.core.FinishOnReturn(&guard, &noSpan, &err, &s.messageFinish, func(err error, isPanic bool) {
		s.endWrite(err, isPanic, false)
	})
	guard.Run(func() {
		s.prepare(nil, traced)
		err = s.stream.SendHeaders()
	})
	return err
}

func (s *clientStream) Send(message any) (err error) {
	traced := s.call.Begin()
	var span *tracer.Span
	finish := &s.messageFinish
	if s.sendEOFEnds {
		finish = &s.singleFinish
	}
	var guard connecttrace.Guard
	defer s.cfg.core.FinishOnReturn(&guard, &span, &err, finish, func(err error, isPanic bool) {
		s.endWrite(err, isPanic, s.exitEnds(&guard))
	})
	guard.Run(func() {
		switch {
		case !traced:
		case s.spec.StreamType == connectrpc.StreamTypeUnary:
			s.cfg.core.SetRequestTags(s.span, message, s.protocol)
		case message != nil && s.traceMessages:
			// Send(nil) only flushes the request headers.
			span = s.messages.Start()
			s.cfg.core.SetRequestTags(span, message, s.protocol)
		}
		s.prepare(span, traced)
		err = s.stream.Send(message)
	})
	return err
}

func (s *clientStream) CloseSend() (err error) {
	traced := s.call.Begin()
	var noSpan *tracer.Span
	var guard connecttrace.Guard
	defer s.cfg.core.FinishOnReturn(&guard, &noSpan, &err, &s.messageFinish, func(err error, isPanic bool) {
		s.endCloseSend(err, isPanic, s.exitEnds(&guard))
	})
	guard.Run(func() {
		if !s.closeSendDefers {
			s.prepare(nil, traced)
		}
		err = s.stream.CloseSend()
	})
	return err
}

func (s *clientStream) Receive(message any) (err error) {
	traced := s.call.Begin()
	var span *tracer.Span
	// outcome is the error that the spans see.
	var outcome error
	response := s.singleResponse && !s.receiveStarted.Swap(true)
	var guard connecttrace.Guard
	finish, end := &s.messageFinish, s.endReceive
	if response {
		finish = &s.singleFinish
		end = func(err error, isPanic bool) { s.endResponse(err, isPanic, guard.Exited()) }
	}
	defer s.cfg.core.FinishOnReturn(&guard, &span, &outcome, finish, end)
	guard.Run(func() {
		if traced && s.traceMessages {
			span = s.messages.Start()
		}
		if !s.receiveAwaitsWrite {
			s.prepare(span, traced)
		}
		closedBefore := s.closing.Load()
		err = s.stream.Receive(message)
		// Close unblocks a pending Receive, which then fails because the stream was torn down: like
		// canceling the context, abandoning a stream with Close is not an error. A server's verdict
		// comes from the response, which Close only discards, so a Receive that was running before
		// Close keeps it, and so does connecthttp's error for a rejecting HTTP status, of a response
		// or a WebSocket upgrade, even wrapped in or joined with an interceptor's error (see
		// isServerVerdict and isHTTPStatusError). Other errors are dropped: telling
		// them from the teardown would mean reading connecthttp's ClientInfo, which in connect
		// v2.0.1 and earlier races the transport unless the transport's own Receive has returned,
		// and an interceptor within this one may fail the Receive without calling it.
		if !s.closing.Load() || (!closedBefore && (isServerVerdict(err) || isHTTPStatusError(err))) {
			outcome = err
		} else if response && err != nil {
			s.responseDropped = true
		}
		s.call.TagPendingMetadata(span)
	})
	return err
}

// isServerVerdict reports whether err holds a peer's verdict, even wrapped in or joined with
// another error (see holdsVerdict). A panic while unwrapping err reports false.
func isServerVerdict(err error) (verdict bool) {
	defer func() { _ = recover() }()
	return holdsVerdict(err)
}

// isHTTPStatusError reports whether err holds connecthttp's error for a response whose HTTP status
// rejects the call, as a proxy's or a load balancer's may, or for a WebSocket upgrade that such a
// status rejects (connect v2.2.0 and later), even wrapped in or joined with another error, as
// isServerVerdict finds a verdict (see holdsVerdict). connect v2.0.2 and earlier report the former
// as a local error, and connect marks the latter remote but with a cause, so isServerVerdict
// doesn't take either for a verdict: they are recognizable only by their message. A panic while
// unwrapping err reports false.
//
// TODO: drop the former once the go.mod minimum of connect marks it remote
// (connectrpc/connect-go#1055).
func isHTTPStatusError(err error) (rejected bool) {
	defer func() { _ = recover() }()
	return holdsConnectError(err, func(connectErr *connectrpc.Error) bool {
		message := connectErr.Message()
		return strings.HasPrefix(message, "HTTP status ") || strings.HasPrefix(message, "dial WebSocket: HTTP status ")
	})
}

func (s *clientStream) Close() (err error) {
	s.call.Begin()
	var noSpan *tracer.Span
	var guard connecttrace.Guard
	defer s.cfg.core.FinishOnReturn(&guard, &noSpan, &err, &s.messageFinish, s.endAlways)
	guard.Run(func() {
		s.closing.Store(true)
		err = s.stream.Close()
	})
	return err
}

// endWrite ends SendHeaders and Send, which ends the stream if exited is set (see exitEnds). An
// error that means that the server ended the stream (see writeEnded) doesn't end it: Receive
// reports why. A stream with sendEOFEnds is different: its caller abandons it after any failed
// write, so every error ends it, and an EOF is an error.
func (s *clientStream) endWrite(err error, isPanic, exited bool) {
	terminal := exited || (err != nil && (s.sendEOFEnds || !s.writeEnded(err)))
	s.call.End(err, isPanic, terminal, s.sendEOFEnds)
}

// exitEnds reports whether a Send or CloseSend whose traced code guard ran ends the stream because
// that code called runtime.Goexit, as t.FailNow does in an interceptor or fake transport.
// connect.Client.CallServerStream runs them before it returns the stream, which it then neither
// returns nor closes: the call span finishes there, without an error, as FinishOnReturn finishes
// the operation's span. CallUnary closes its stream as the goroutine exits, and the callers of the
// other RPCs hold theirs.
func (s *clientStream) exitEnds(guard *connecttrace.Guard) bool {
	return s.spec.StreamType == connectrpc.StreamTypeServer && guard.Exited()
}

// writeEnded reports whether err, a SendHeaders or Send error, means that the server has already
// ended the stream. connect.Client keeps the stream of a unary or server-streaming RPC after any
// error that matches io.EOF under errors.Is, and connect v2.1.0 and later document that error for
// every stream; with earlier versions, a client or bidi stream ends at an error other than
// connect's end-of-stream signal (see connecttrace.Config.IsExpectedStreamEOF).
func (s *clientStream) writeEnded(err error) bool {
	if s.singleRequest || connectV21OrLater {
		return errors.Is(err, io.EOF)
	}
	return s.cfg.core.IsExpectedStreamEOF(err)
}

// endCloseSend ends CloseSend, which ends the stream if it fails, or if exited is set (see
// exitEnds).
func (s *clientStream) endCloseSend(err error, isPanic, exited bool) {
	s.call.End(err, isPanic, exited || err != nil, s.singleRequest)
}

func (s *clientStream) endReceive(err error, isPanic bool) {
	s.call.EndReceive(err, isPanic, false)
}

// endResponse ends the first Receive of a single-response stream, which reads its only response:
// an io.EOF means that the server sent none. A client stream ends there, as its caller may never
// call Close: the CloseAndReceive that protoc-gen-connect-go generated before v2.2.0 doesn't. A
// unary stream's response doesn't end it, nor does a not-modified error answering a GET (see
// connecttrace.ClientCall.EndUnaryReceive): connect.Client.CallUnary always calls Close, and
// returns its error too. A Receive whose error Close made it drop read no response either: it ends
// the stream as Close does, so that the end of the context while it ran is still recorded.
//
// exited reports that the Receive's traced code called runtime.Goexit, as t.FailNow does in a fake
// transport: it returned no response, so it gives no verdict, and Close or the end of the context
// ends the stream.
func (s *clientStream) endResponse(err error, isPanic, exited bool) {
	switch {
	case exited:
		s.call.EndReceive(err, isPanic, false)
	case s.responseDropped:
		s.endAlways(err, isPanic)
	case s.spec.StreamType == connectrpc.StreamTypeUnary:
		s.call.EndUnaryReceive(err, isPanic)
	default:
		s.call.EndReceive(err, isPanic, true)
	}
}

func (s *clientStream) endAlways(err error, isPanic bool) {
	s.call.End(err, isPanic, true, false)
}

// prepare runs once per stream, in the first operation that may send the request header, as
// connect.ClientStream documents: SendHeaders, Send, CloseSend unless closeSendDefers is set, and
// Receive unless receiveAwaitsWrite is set. connectinprocess dispatches the request at the first
// SendHeaders, Send or Receive, but never at CloseSend, so the CloseSend of a stream of its own
// types doesn't run prepare. A transport may leave the CallInfo's Protocol empty and send the
// request header at CloseSend all the same, so a stream that the CallInfo takes for an in-process
// one, of a custom transport or of an interceptor within this one that wraps connectinprocess's,
// runs prepare there. A wrapped connectinprocess stream is then prepared before the Receive that
// dispatches its request: the application may no longer set the request header then, as
// connect.ClientStream documents, but the trace headers that a call sharing the CallInfo injects
// in between are sent. It injects the trace headers again if a call sharing the
// CallInfo replaced them since the stream opened, such as one that a stream wrapper made from
// Send, or else drops the values that the application added to them (see dropAdded), and tags the
// request metadata (see connecttrace.ClientCall.ClaimMetadata). On a stream that sends no trace
// headers, it removes those that such a call injected instead.
func (s *clientStream) prepare(messageSpan *tracer.Span, traced bool) {
	s.prepareOnce.Do(func() {
		switch {
		case s.withoutTraceHeaders:
			clearInjected(s.header)
		case s.injectCtx != nil:
			if injectionReplaced(s.header, s.injected) {
				s.injectAgain(traced)
			} else {
				dropAdded(s.header, s.injected)
			}
		}
		switch _, span, keep := s.call.ClaimMetadata(messageSpan, traced); {
		case span != nil:
			s.cfg.core.SetMetadataTags(span, s.header.All())
		case keep:
			s.call.KeepMetadata(headerSnapshot(s.header))
		}
	})
	s.call.TagPendingMetadata(messageSpan)
}

// awaitsWrite reports whether the first Receive of stream, which next has just opened for the call
// to spec, may wait for a write-side operation to send the request header. The first Receive of a
// stream sends it, unless a write-side operation already has, as connect.ClientStream documents
// and as connectinprocess and custom transports may do, but connecthttp only does so in connect
// v2.1.0 and later (connectrpc/connect-go#1109, #1123). Before, its Receive doesn't run prepare,
// as it may run concurrently with the application setting the request header, which connect
// v2.1.0 and later no longer allow (connectrpc/connect-go#1128). A stream of connecthttp's or
// connectinprocess's own types is known by its type. Another stream, a custom transport's or the
// stream wrapper of an interceptor within this one, which may hide connecthttp's, is known by the
// CallInfo: connecthttp sets its ClientInfo as the TransportInfo when it opens the stream. If the
// CallInfo's transport fields describe another call (see carried), such as one that an interceptor
// within this one made sharing the CallInfo after the transport opened the stream, the stream may
// still be connecthttp's, so its Receive doesn't run prepare either: a custom transport's stream
// then misses it, as it does if the transport fills in the CallInfo's Spec only when it sends the
// request, such as at its first Receive, which connect.CallInfo allows: as connect.Client resets
// the fields for each call, their being empty can't tell its stream from a wrapped connecthttp one
// after such a call through such a transport that hasn't sent its request. A wrapped connecthttp
// stream after such a call to the same procedure, whose Spec matches, is taken for a custom
// transport's, whose Receive runs prepare: running it at the first write instead would race with a
// custom transport's first Receive that sends the request header concurrently.
//
// TODO: remove once the go.mod minimum of connect is v2.1.0 or later.
func awaitsWrite(spec connectrpc.Spec, info *connectrpc.CallInfo, stream connectrpc.ClientStream) bool {
	if connectV21OrLater {
		return false
	}
	switch streamPackage(stream) {
	case httpPackage:
		return true
	case inProcessPackage:
		return false
	}
	if !carried(spec, info) {
		return true
	}
	_, overHTTP := info.TransportInfo.(*connecthttp.ClientInfo)
	return overHTTP
}

var (
	// httpPackage is the import path of connecthttp.
	httpPackage = reflect.TypeFor[connecthttp.ClientInfo]().PkgPath()
	// inProcessPackage is the import path of connectinprocess, which is not imported for it.
	inProcessPackage = path.Join(path.Dir(httpPackage), "connectinprocess")
)

// streamPackage returns the import path of the package that declares the type of stream, or that
// its pointer type points to, such as connecthttp or connectinprocess for their own streams.
func streamPackage(stream connectrpc.ClientStream) string {
	if t := streamType(stream); t != nil {
		return t.PkgPath()
	}
	return ""
}

// streamType returns the type of stream, or the type that its pointer type points to.
func streamType(stream connectrpc.ClientStream) reflect.Type {
	t := reflect.TypeOf(stream)
	if t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t
}

// sendsTraceHeaders reports whether stream, which next opened, sends the trace headers: all streams
// do, except connecthttp's WebSocket streams without WithWebSocketTraceHeaders. connecthttp sends
// the request header of such a stream at its first operation, to a server that fails the call if
// the header holds a key that it didn't allow-list, which by default it doesn't: such a stream gets
// no trace headers, so that the call succeeds. Its server span continues the trace only through the
// WebSocket handshake, if the HTTP client is traced (see the package documentation).
func (cfg *config) sendsTraceHeaders(stream connectrpc.ClientStream) bool {
	return cfg.webSocketTraceHeaders || !isWebSocketStream(stream)
}

// webSocketStream names the type of connecthttp's WebSocket streams (see isWebSocketStream).
var webSocketStream = struct{ pkg, name string }{httpPackage, "websocketClientStream"}

// isWebSocketStream reports whether stream is one of connecthttp's WebSocket streams. connecthttp
// exports no way to tell them before they send the request header, so they are told by the name of
// their type, which connecthttp doesn't export: a stream that an interceptor within this one wraps
// isn't told, and its call fails on a server that doesn't list the trace headers.
// connectrpc/connect-go#1137 asked for a way, and connect's maintainers answered that servers
// should list the headers that they accept. The integration test TestWebSocket fails if connecthttp
// renames the type.
func isWebSocketStream(stream connectrpc.ClientStream) bool {
	t := streamType(stream)
	return t != nil && t.PkgPath() == webSocketStream.pkg && t.Name() == webSocketStream.name
}

// appBaggage returns the application's W3C baggage values in header, as clearInjected leaves them.
// They may alias header: the tracer replaces the slice if it injects baggage.
func appBaggage(header *connectrpc.Header) []string {
	values := header.Values(baggageKey)
	if !isInjected(values) {
		return values
	}
	var baggage []string
	if merged := mergedBaggage(values); merged != "" {
		baggage = append(baggage, merged)
	}
	return append(baggage, values[1:]...)
}

// replacedBaggage returns callerBaggage, the application's W3C baggage values that appBaggage
// returned before an injection into header, if the injection replaced or deleted them rather than
// merged them or left them, or nil.
func replacedBaggage(header *connectrpc.Header, callerBaggage []string) []string {
	if len(callerBaggage) == 0 {
		return nil
	}
	if values := header.Values(baggageKey); len(values) > 0 && (!isInjected(values) || mergedBaggage(values) != "") {
		return nil
	}
	return callerBaggage
}

// dropTraceHeaders removes the trace headers injected into header, for a stream that sends none
// (see sendsTraceHeaders), and gives back replaced, the application's W3C baggage that the call's
// injection replaced (see replacedBaggage), followed by the baggage values that header holds since
// and replaced doesn't: a re-injection keeps those of the application (see keepAddedBaggage). It
// gives replaced back even if an interceptor within this one removed the injected baggage, as a
// tracing one does for such a stream: that can't be told from a removal that the application
// meant, which removed the injected baggage, not replaced.
func dropTraceHeaders(header *connectrpc.Header, replaced []string) {
	clearInjected(header)
	if len(replaced) == 0 {
		return
	}
	baggage := slices.Clone(replaced)
	for _, value := range header.Values(baggageKey) {
		if !slices.Contains(replaced, value) {
			baggage = append(baggage, value)
		}
	}
	header.SetValues(baggageKey, baggage)
}

// injectAgain injects the trace headers into the request header again, replacing those of a call
// sharing the CallInfo. traced is the result of the running operation's Begin. The span pool may
// recycle a finished span, so the values that the stream injected once it was open are written
// back instead once the call span's finish has been claimed, and always without a call span: they
// are then those of the application's span, which the application may finish while the stream is
// open.
func (s *clientStream) injectAgain(traced bool) {
	keepAddedBaggage(s.header, func() {
		if traced && s.span != nil {
			s.cfg.inject(s.injectCtx, s.header)
			return
		}
		restoreInjected(s.header, s.injected)
	})
}

// InjectPassedThrough implements connecttrace.PassThroughTarget, for a call to the same procedure
// that shares the CallInfo. It holds the call span like an operation, so that the span can't finish
// while the trace headers are injected from it (see injectAgain), and releases it even if the
// injection panics. The panic belongs to the call passed through: the call span records it only if
// it escapes through an operation of this stream. A stream that sends no trace headers removes them
// instead.
func (s *clientStream) InjectPassedThrough() {
	if s.withoutTraceHeaders {
		clearInjected(s.header)
		return
	}
	traced := s.call.Begin()
	defer s.call.End(nil, false, false, false)
	s.injectAgain(traced)
}

// abandonsAfterSendEOF reports whether connect.Client abandons the stream of a unary or
// server-streaming RPC once the Send of its request returns io.EOF, which means that the server
// has already ended the call. connect v2.0.2 and earlier do: CallUnary returns Send's error and
// closes the stream, and CallServerStream returns the error without the stream, which nothing then
// closes, so the call span must finish at the Send. Later versions close the send side and return
// the server's response or error from Receive, which the call span then records.
//
// connect.Client is probed once rather than its version compared, so that a fork or a backport is
// traced by what it does. If the probe panics, the stream is taken to be abandoned: the call span
// then still finishes.
//
// TODO: remove once the go.mod minimum of connect keeps the stream (connectrpc/connect-go#1047).
func abandonsAfterSendEOF(streamType connectrpc.StreamType) bool {
	unary, server := sendEOFProbe()
	if streamType == connectrpc.StreamTypeUnary {
		return unary
	}
	return server
}

var sendEOFProbe = sync.OnceValues(func() (unary, server bool) {
	return probeSendEOF(connectrpc.StreamTypeUnary), probeSendEOF(connectrpc.StreamTypeServer)
})

func probeSendEOF(streamType connectrpc.StreamType) (abandons bool) {
	defer func() {
		if recover() != nil {
			abandons = true
		}
	}()
	probe := new(sendEOFStream)
	client := connectrpc.NewClient(probe)
	spec := connectrpc.Spec{StreamType: streamType, Procedure: "/dd-trace-go.probe/SendEOF"}
	var message struct{}
	if streamType == connectrpc.StreamTypeUnary {
		_ = client.CallUnary(context.Background(), spec, &message, &message)
		return !probe.received
	}
	stream, err := client.CallServerStream(context.Background(), spec, &message)
	if stream != nil {
		_ = stream.Close()
	}
	return err != nil || stream == nil
}

// sendEOFStream is a transport whose streams report, from Send, that the server has ended the call.
type sendEOFStream struct {
	received bool
}

func (s *sendEOFStream) NewClientStream(context.Context, connectrpc.Spec) (connectrpc.ClientStream, error) {
	return s, nil
}

func (*sendEOFStream) SendHeaders() error { return nil }
func (*sendEOFStream) Send(any) error     { return io.EOF }
func (*sendEOFStream) CloseSend() error   { return nil }
func (*sendEOFStream) Close() error       { return nil }

func (s *sendEOFStream) Receive(any) error {
	s.received = true
	return io.EOF
}
