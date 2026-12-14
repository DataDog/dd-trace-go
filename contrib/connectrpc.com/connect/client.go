// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package connect

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/textproto"
	"slices"
	"sync"
	"sync/atomic"

	connectrpc "connectrpc.com/connect"

	"github.com/DataDog/dd-trace-go/v2/contrib/connectrpc.com/connecttrace"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
)

func (cfg *config) traceUnaryClient(ctx context.Context, spec connectrpc.Spec, request connectrpc.AnyRequest, next connectrpc.UnaryFunc) (response connectrpc.AnyResponse, err error) {
	peer := request.Peer()
	protocol := connecttrace.ProtocolFor(peer.Protocol)
	span, ctx := cfg.core.StartCallSpan(ctx, instrumentation.ComponentClient, sharedSpec(spec), protocol, request)
	finish := connecttrace.SpanFinish{Procedure: spec.Procedure, Protocol: protocol, CallContext: ctx}
	var guard connecttrace.Guard
	defer cfg.core.FinishOnReturn(&guard, &span, &err, &finish, nil)
	guard.Run(func() {
		connecttrace.NewPeerTags(peer.Addr).Set(span)
		header := request.Header()
		cfg.core.Inject(ctx, tracer.HTTPHeadersCarrier(header))
		cfg.core.SetMetadataTags(span, maps.All(header))
		cfg.core.SetRequestTags(span, request.Any(), protocol)
		response, err = next(ctx, request)
		// The client's HTTP method is only known once the request has been sent.
		finish.Mode = connecttrace.UnaryFinishMode(protocol, request.HTTPMethod(), false)
	})
	return response, err
}

func (cfg *config) traceStreamingClient(ctx context.Context, spec connectrpc.Spec, next connectrpc.StreamingClientFunc) (conn connectrpc.StreamingClientConn) {
	var span *tracer.Span
	if cfg.core.StreamCalls() {
		span, ctx = cfg.core.StartCallSpan(ctx, instrumentation.ComponentClient, sharedSpec(spec), nil, nil)
	} else {
		ctx = cfg.core.MarkHandled(ctx, instrumentation.ComponentClient, spec.Procedure, nil)
	}
	var peer connectrpc.Peer
	var guard connecttrace.Guard
	defer cfg.core.FinishOnOpenAbort(&guard, &span, func() *connecttrace.Protocol {
		// Unknown if opening the connection panicked or called runtime.Goexit before it reported
		// its protocol.
		return connecttrace.ProtocolFor(peer.Protocol)
	}, spec.Procedure)
	opened := false
	// The span of ctx as the stream opens: without a call span, the application's, which an
	// interceptor within this one may finish, and the span pool recycle, while the stream opens.
	var opening *tracer.SpanContext
	if span, ok := tracer.SpanFromContext(ctx); ok {
		opening = span.Context()
	}
	// Before FinishOnOpenAbort finishes span.
	defer func() {
		if !opened {
			cfg.linkAbortedOpen(ctx, spec.Procedure, opening)
		}
	}()
	guard.Run(func() {
		conn = next(ctx, spec)
		// The protocol is only known once the connection exists.
		peer = conn.Peer()
		protocol, peerTags := connecttrace.ProtocolFor(peer.Protocol), connecttrace.NewPeerTags(peer.Addr)
		if span != nil {
			connecttrace.SetProtocolTags(span, protocol, spec.Procedure)
			peerTags.Set(span)
		}
		if span != nil || cfg.core.StreamMessages() {
			conn = newStreamingClientConn(ctx, cfg, conn, span, opening, spec, protocol, peerTags)
		} else if opening != nil {
			// Without spans, the stream has the trace headers of the application's span.
			stream := &injectingClientConn{StreamingClientConn: conn}
			stream.headers.injectSpanContext(opening, cfg, conn.RequestHeader())
			cfg.core.LinkPassThroughHeaderTarget(ctx, &stream.headers)
			if len(stream.headers.injected) > 0 {
				conn = stream
			}
		}
		opened = true
	})
	return conn
}

// linkAbortedOpen links the trace headers of opening, the context of the span of ctx as the stream
// began to open, to the call to procedure that ctx is marked as handling, whose stream failed to
// open, unless the stream linked its own. The streams passed through to the call then don't read
// the span of ctx: FinishOnOpenAbort is about to finish a call span, and the application may
// finish its own before a stream is passed through, or before the opening failed.
//
// The opening panicked or called runtime.Goexit: a panic of the propagator would replace that
// failure, so it is dropped, and the call is left without a target.
func (cfg *config) linkAbortedOpen(ctx context.Context, procedure string, opening *tracer.SpanContext) {
	if cfg.core.PassedThroughHeaderTarget(ctx, procedure, nil) != nil {
		return
	}
	defer func() { _ = recover() }()
	headers := new(traceHeaders)
	headers.injectSpanContext(opening, cfg, make(http.Header))
	cfg.core.LinkPassThroughHeaderTarget(ctx, headers)
}

// passThrough returns conn, a stream that ClaimCall passes through to the traced stream that ctx
// is marked as handling, with the traced stream's trace headers.
func (cfg *config) passThrough(ctx context.Context, procedure string, conn connectrpc.StreamingClientConn) connectrpc.StreamingClientConn {
	stream := &injectingClientConn{StreamingClientConn: conn}
	if target := cfg.core.PassedThroughHeaderTarget(ctx, procedure, nil); target != nil {
		stream.headers.init(conn.RequestHeader())
		target.InjectPassedThroughInto(&stream.headers)
	} else {
		// The traced stream is still opening, and an interceptor within its tracing one may have
		// finished the application's span: inject the span that the opening started with. An
		// opening that fails links the trace headers first.
		stream.headers.injectSpanContext(cfg.core.PassedThroughSpanContext(ctx, procedure, nil), cfg, conn.RequestHeader())
	}
	if len(stream.headers.injected) == 0 {
		return conn
	}
	return stream
}

// traceHeaders holds the trace headers injected into a client stream's request header when the
// stream opened. connect merges the headers of a server-streaming request, and since v1.19.0 those
// of a CallInfo, into the stream's afterwards, and the application may add some before the first
// Send: dedupe drops the values thus added to a trace header other than W3C baggage, a list that
// the application may extend, so that the server receives it once.
// The trace headers are recorded so that the streams passed through to this one get them without
// reading the span, which the span pool may recycle once its finish has been claimed.
type traceHeaders struct {
	header http.Header
	// injected holds the canonical keys and the values of the trace headers, in pairs: a key with
	// several values, which a propagator may add through the tracer.HTTPHeadersCarrier, has a pair
	// per value, one after the other. It starts in buf, which fits those of the default propagation
	// styles.
	injected   []string
	buf        [12]string
	dedupeOnce sync.Once
}

// init prepares h to record the trace headers written into header.
func (h *traceHeaders) init(header http.Header) {
	h.header = header
	h.injected = h.buf[:0]
}

// headerValues identifies the values that header key holds by their first element and their
// number: http.Header's Set, with which tracer.HTTPHeadersCarrier injects, stores a new slice, and
// its Add appends in place to values that have room for one more.
type headerValues struct {
	key   string
	first *string
	n     int
}

func firstValue(values []string) *string {
	if len(values) == 0 {
		return nil
	}
	return &values[0]
}

// injectSpanContext injects the trace headers of spanContext, unless it is nil, into header, and
// records them. It injects through a tracer.HTTPHeadersCarrier, as for unary calls, which
// propagators may require.
func (h *traceHeaders) injectSpanContext(spanContext *tracer.SpanContext, cfg *config, header http.Header) {
	h.init(header)
	if spanContext == nil {
		return
	}
	// A request header holds a few keys when the stream opens.
	var buf [16]headerValues
	before := buf[:0]
	for key, values := range header {
		before = append(before, headerValues{key, firstValue(values), len(values)})
	}
	cfg.core.InjectSpanContext(spanContext, tracer.HTTPHeadersCarrier(header))
	for key, values := range header {
		if len(values) > 0 && !slices.Contains(before, headerValues{key, &values[0], len(values)}) {
			for _, value := range values {
				h.injected = append(h.injected, key, value)
			}
		}
	}
}

// Set implements tracer.TextMapWriter, which InjectPassedThroughInto writes the trace headers of
// the traced stream into: it replaces the values of key, and adds the later values of a key that
// has several, which follow one another.
func (h *traceHeaders) Set(key, value string) {
	key = textproto.CanonicalMIMEHeaderKey(key)
	if n := len(h.injected); n > 0 && h.injected[n-2] == key {
		h.header[key] = append(h.header[key], value)
	} else {
		h.header[key] = []string{value}
	}
	h.injected = append(h.injected, key, value)
}

// InjectPassedThroughInto implements connecttrace.PassThroughHeaderTarget.
func (h *traceHeaders) InjectPassedThroughInto(carrier tracer.TextMapWriter) {
	for i := 0; i < len(h.injected); i += 2 {
		carrier.Set(h.injected[i], h.injected[i+1])
	}
}

// dedupe drops the values added to the trace headers since they were injected, once. connect sends
// the request header with the first Send or CloseRequest, which call it first. A trace header whose
// value was replaced or deleted is left as it is.
func (h *traceHeaders) dedupe() {
	h.dedupeOnce.Do(h.dropAdded)
}

// baggageHeader is the canonical key of the W3C baggage header.
const baggageHeader = "Baggage"

func (h *traceHeaders) dropAdded() {
	for i := 0; i < len(h.injected); {
		key := h.injected[i]
		n := 1 // the values injected into key
		for i+2*n < len(h.injected) && h.injected[i+2*n] == key {
			n++
		}
		// W3C baggage keeps the application's members, which the server's tracer may read.
		if values := h.header[key]; key != baggageHeader && len(values) > n && h.injectedAt(i, values[:n]) {
			h.header[key] = values[:n:n]
		}
		i += 2 * n
	}
}

// injectedAt reports whether values are those of the key whose first pair starts at i.
func (h *traceHeaders) injectedAt(i int, values []string) bool {
	for j, value := range values {
		if h.injected[i+2*j+1] != value {
			return false
		}
	}
	return true
}

// injectingClientConn is a stream without spans whose trace headers are deduplicated (see
// traceHeaders).
type injectingClientConn struct {
	connectrpc.StreamingClientConn
	headers traceHeaders
}

func (c *injectingClientConn) Send(message any) error {
	c.headers.dedupe()
	return c.StreamingClientConn.Send(message)
}

func (c *injectingClientConn) CloseRequest() error {
	c.headers.dedupe()
	return c.StreamingClientConn.CloseRequest()
}

// streamingClientConn traces the operations of a client stream. Its call finishes the call span
// once the stream has reached a terminal state (or its context is done) and no operation is in
// flight.
type streamingClientConn struct {
	connectrpc.StreamingClientConn
	cfg *config
	// spec is cached so that no conn method is called while recovering from a panic.
	spec          connectrpc.Spec
	protocol      *connecttrace.Protocol
	messages      connecttrace.ClientMessages
	messageFinish connecttrace.SpanFinish
	receives      atomic.Int32
	headers       traceHeaders
	call          connecttrace.ClientCall
}

// newStreamingClientConn wraps conn, the stream of a call to spec that opened with the span
// context opening: the call span's, or without one the application's span's, which the
// application may have finished while the stream opened.
func newStreamingClientConn(ctx context.Context, cfg *config, conn connectrpc.StreamingClientConn, span *tracer.Span, opening *tracer.SpanContext, spec connectrpc.Spec, protocol *connecttrace.Protocol, peer connecttrace.PeerTags) *streamingClientConn {
	stream := &streamingClientConn{
		StreamingClientConn: conn,
		cfg:                 cfg,
		spec:                spec,
		protocol:            protocol,
		messageFinish:       connecttrace.SpanFinish{Procedure: spec.Procedure, Protocol: protocol, Mode: messageFinishMode, CallContext: ctx},
	}
	// Before Init starts the context watcher, which may finish span: the streams passed through to
	// this one then no longer read it.
	stream.headers.injectSpanContext(opening, cfg, conn.RequestHeader())
	cfg.core.LinkPassThroughHeaderTarget(ctx, &stream.headers)
	if cfg.core.StreamMessages() {
		stream.messages.Init(ctx, cfg.core, sharedSpec(spec), protocol, peer)
	}
	stream.call.Init(ctx, cfg.core, span, connecttrace.SpanFinish{Procedure: spec.Procedure, Protocol: protocol, CallContext: ctx})
	return stream
}

func (c *streamingClientConn) Send(message any) (err error) {
	traced := c.call.Begin()
	var span *tracer.Span
	var guard connecttrace.Guard
	defer c.cfg.core.FinishOnReturn(&guard, &span, &err, &c.messageFinish, func(err error, isPanic bool) {
		c.endSend(err, isPanic, c.exitEnds(&guard))
	})
	guard.Run(func() {
		// Send(nil) only flushes the request headers.
		if message != nil && traced && c.cfg.core.StreamMessages() {
			span = c.messages.Start()
			c.cfg.core.SetRequestTags(span, message, c.protocol)
		}
		c.headers.dedupe()
		c.tagMetadata(span, traced)
		err = c.StreamingClientConn.Send(message)
	})
	return err
}

func (c *streamingClientConn) Receive(message any) (err error) {
	traced := c.call.Begin()
	var span *tracer.Span
	var guard connecttrace.Guard
	defer c.cfg.core.FinishOnReturn(&guard, &span, &err, &c.messageFinish, c.endReceive)
	guard.Run(func() {
		if traced && c.cfg.core.StreamMessages() {
			span = c.messages.Start()
		}
		err = c.StreamingClientConn.Receive(message)
		// The metadata is read before connect sends the request, so before any response is received.
		c.call.TagPendingMetadata(span)
	})
	return err
}

func (c *streamingClientConn) CloseRequest() (err error) {
	traced := c.call.Begin()
	var noSpan *tracer.Span
	var guard connecttrace.Guard
	defer c.cfg.core.FinishOnReturn(&guard, &noSpan, &err, &c.messageFinish, func(err error, isPanic bool) {
		c.endCloseRequest(err, isPanic, c.exitEnds(&guard))
	})
	guard.Run(func() {
		c.headers.dedupe()
		c.tagMetadata(nil, traced)
		err = c.StreamingClientConn.CloseRequest()
	})
	return err
}

func (c *streamingClientConn) CloseResponse() (err error) {
	c.call.Begin()
	var noSpan *tracer.Span
	var guard connecttrace.Guard
	defer c.cfg.core.FinishOnReturn(&guard, &noSpan, &err, &c.messageFinish, c.endAlways)
	guard.Run(func() { err = c.StreamingClientConn.CloseResponse() })
	return err
}

// endSend ends a Send, which ends the stream if exited is set (see exitEnds). An error wrapping
// io.EOF means the server ended the stream, and Receive reports why.
func (c *streamingClientConn) endSend(err error, isPanic, exited bool) {
	c.call.End(err, isPanic, exited || (err != nil && !c.cfg.core.IsExpectedStreamEOF(err)), false)
}

// endCloseRequest ends CloseRequest, which ends the stream if it fails, or if exited is set (see
// exitEnds).
func (c *streamingClientConn) endCloseRequest(err error, isPanic, exited bool) {
	c.call.End(err, isPanic, exited || err != nil, false)
}

// exitEnds reports whether a Send or CloseRequest whose traced code guard ran ends the stream
// because that code called runtime.Goexit, as t.FailNow does in an interceptor or fake connection.
// connect.Client.CallServerStream runs them before it returns the stream, which it then neither
// returns nor closes: the call span finishes there, without an error, as FinishOnReturn finishes
// the operation's span. The callers of the other streaming RPCs hold their streams.
func (c *streamingClientConn) exitEnds(guard *connecttrace.Guard) bool {
	return c.spec.StreamType == connectrpc.StreamTypeServer && guard.Exited()
}

// endReceive ends a Receive, whose message span records what it returned. The call span of a
// client-streaming RPC records what CloseAndReceive returns. CloseAndReceive reads the single
// response with two Receives: a first one that returns an error wrapping io.EOF, whatever its code,
// means that the response has no message; a second one that returns a message, that it has more
// than one; and a second one that returns an error wrapping io.EOF, that the RPC succeeded.
//
// A caller that reads the stream through ClientStreamForClient.Conn() makes the same calls, so it
// can't be told apart while it stops where CloseAndReceive does: after a first Receive that returns
// the end of the stream, after a second one that returns a message, or after a second one that
// returns a coded end of the stream. Its call span then records CloseAndReceive's result too:
// generated code calls CloseAndReceive; Conn is meant for wrapping the stream in another high-level
// API, which checks the response the same way; gRPC defines these cardinality violations as
// CodeUnimplemented; and connect.v2's transports check them for every caller. Only such a caller
// makes a third Receive, which undoes the verdict of a second one that returned a message: the
// stream then ends as any other.
func (c *streamingClientConn) endReceive(err error, isPanic bool) {
	if isPanic || c.spec.StreamType != connectrpc.StreamTypeClient {
		c.call.EndReceive(err, isPanic, false)
		return
	}
	switch c.receives.Add(1) {
	case 1:
		if errors.Is(err, io.EOF) {
			// The end of the response, which has no message, is CloseAndReceive's result: the end
			// of the context while this Receive ran is not.
			c.call.SetResult(connectrpc.NewError(connectrpc.CodeUnimplemented, errors.New("unary response has zero messages")))
			c.call.EndReceive(nil, false, true)
			return
		}
	case 2:
		switch {
		case err == nil:
			c.call.SetResult(connectrpc.NewError(connectrpc.CodeUnimplemented, errors.New("unary response has multiple messages")))
		case errors.Is(err, io.EOF):
			// The response is complete, which ends the RPC cleanly.
			c.call.EndReceive(nil, false, true)
			return
		}
	default:
		c.call.SetResult(nil)
	}
	c.call.EndReceive(err, false, false)
}

func (c *streamingClientConn) endAlways(err error, isPanic bool) {
	c.call.End(err, isPanic, true, false)
}

// tagMetadata tags the request metadata once per stream (see
// connecttrace.ClientCall.ClaimMetadata). Once connect has sent it, net/http may modify it while
// sending.
func (c *streamingClientConn) tagMetadata(messageSpan *tracer.Span, traced bool) {
	claimed, span, keep := c.call.ClaimMetadata(messageSpan, traced)
	if !claimed {
		return
	}
	header := c.RequestHeader()
	switch {
	case span != nil:
		c.cfg.core.SetMetadataTags(span, maps.All(header))
	case keep:
		c.call.KeepMetadata(header.Clone())
	}
}
