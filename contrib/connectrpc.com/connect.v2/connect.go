// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

// Package connect provides tracing for connectrpc.com/connect/v2 clients and servers.
//
// The interceptors created by NewClientInterceptor and NewServerInterceptor start a
// "connect.client" or "connect.server" span for every RPC and, for streaming RPCs, a
// "connect.message" span for every message sent or received (see WithStreamCalls and
// WithStreamMessages). The rpc.system tag is "grpc" for both gRPC and gRPC-Web, and "connectrpc"
// for the Connect protocol and for transports without a wire protocol, such as connectinprocess.
// A client call span starts before the transport opens the stream, so its rpc.system and peer tags
// are set after it starts. A call that no transport carried, because opening its stream failed or
// panicked before one did or because an interceptor returned a stream of its own, has none of the
// rpc.system, rpc.grpc.full_method, rpc.connect_rpc.error_code and rpc.grpc.status_code tags, so
// the tracer derives no peer.service from its rpc.service; its error is still recorded. The same
// goes for a stream of connecthttp's that an interceptor returns after making a call to the same
// procedure through another transport with the context that it is given: that call shares the
// CallInfo, whose transport fields connect.Client resets, so the stream's protocol and peer are
// unknown.
//
// A client interceptor injects the trace headers into the CallInfo's request header before the
// interceptors and transport that it wraps open the stream, as they may send it while opening it,
// and injects them again once they have opened it if they changed them. A call that they make to
// the same procedure with the context they are given shares the traced call's CallInfo, and is part
// of its span rather than traced on its own. Through a CallInfo reused across calls (see
// connect.NewClientContext), a call removes the trace headers that an earlier call injected, before
// injecting its own if it is traced. The headers that the application set, or overwrote through the
// slice that Header.Values returns, are kept, unless an injection writes the same keys, and so are
// up to six values that it adds with Header.Add to the trace headers of an earlier call: past six,
// a call can't tell the earlier call's value from the application's, and keeps it too unless its
// own injection writes that key. Before it sends the request header, a call drops the values that
// the application added to its own trace headers once they were injected, as a proxy that forwards
// the trace headers it received with Header.Add may, so that the server receives them once; W3C
// baggage keeps them, and so does a stream without spans, which isn't wrapped. A call that injects
// its trace headers again keeps the members that the application added to W3C baggage. With LLM
// Observability, the tracer merges the W3C baggage that the application set into the baggage that
// it injects, without the llmobs.* members, or removes it if none is left: the calls through the
// CallInfo, and a stream that injects its trace headers again, keep the members that it merged.
// The tracer doesn't tell the client interceptor whether it merged the baggage, so the interceptor
// tells it from the baggage that the tracer injects: through a propagator that reads the request
// header before it injects (see tracer.WithPropagator), without LLM Observability, the baggage
// that the tracer replaces with the span's baggage items of all of its keys is taken for merged, so
// a stream that injects its trace headers again doesn't add back the members with those keys that
// the application added; and if the tracer injects no baggage, as when the span has no baggage
// items, the baggage is removed if it only holds the llmobs.* members that the tracer injects and
// members of the keys of the span's baggage items, or if its first other member exceeds 8192 bytes.
//
// A call to another procedure that an interceptor or a stream wrapper makes with the context that
// it is given shares the CallInfo too, and so the request header: connect sends the outer call's
// application headers with it, and resets the outer call's CallInfo. Its trace headers replace the
// outer call's (an untraced call removes them), and application headers that its injection
// overwrote stay overwritten, members that the application added to W3C baggage included. The outer
// call injects its trace headers again once its stream is open and, if the stream is traced (it has
// a call span or message spans), before its first method that sends the request header. That covers
// calls made before then, such as by the stream wrapper of an interceptor outside the tracing one,
// the order Orchestrion and otelc use. It doesn't cover a call that an interceptor within the
// tracing one makes while it opens the stream, if the request header is sent before the stream is
// open, nor one that the stream wrapper of such an interceptor makes; nor, for an outer call that
// is untraced or whose stream isn't traced, a call made once its stream is open. Give such calls a
// CallInfo of their own with connect.NewClientContext. A traced stream tells such a call from the
// application by the trace headers that it injected: if the application replaces or deletes all of
// them before the stream's first method that sends the request header, such as the only one that
// the B3 single header propagation style injects, the stream injects them again.
//
// With connecthttp.WithWebSocket, in connect v2.2.0 and later, a client sends the request header
// of a client-streaming or bidi RPC in the first WebSocket message, and the server fails the RPC
// with CodeInternal if it holds a header that the server didn't list with
// connecthttp.WithWebSocketAllowedHeaders; the list is empty by default. The client interceptor
// tells connecthttp's WebSocket streams by their type, and by default sends no trace headers on
// them, so that their RPCs succeed. Their spans are recorded, and the server spans of their RPCs,
// and of the calls passed through to them, continue the client's trace if the HTTP client of the
// transport is traced, as Orchestrion and otelc trace it, or as WrapClient from
// github.com/DataDog/dd-trace-go/contrib/net/http/v2 does: it injects the trace headers into the
// WebSocket handshake, and the server passes the handshake's headers to its interceptors as
// request headers without listing them, whether or not its HTTP handler is traced. Otherwise, the
// server spans start traces of their own. The application's W3C baggage is sent as it set it,
// unless a call sharing the CallInfo replaced it.
//
// To send the trace headers in the first WebSocket message instead, configure the client
// interceptor with WithWebSocketTraceHeaders, and list the headers that the client's tracer
// injects on every server that it calls. With the default propagation styles, they are
// x-datadog-trace-id, x-datadog-parent-id, x-datadog-sampling-priority, x-datadog-tags, traceparent
// and tracestate, plus x-datadog-origin for a trace with an origin, such as a Synthetic test's,
// baggage for W3C baggage, and ot-baggage-<key> for each baggage item of the span: the list has no
// wildcards, so a call fails if its span has a baggage item whose header isn't listed. With
// DD_TRACE_PROPAGATION_STYLE_INJECT=tracecontext,baggage, the tracer injects only traceparent,
// tracestate and baggage, which also carries the span's baggage items. Orchestrion and otelc add
// the client interceptor without WithWebSocketTraceHeaders to every call to connect.NewClient: opt
// out the call that creates such a client, with an //orchestrion:ignore or //otelc:ignore comment,
// and pass it a client interceptor configured with WithWebSocketTraceHeaders.
//
// connecthttp doesn't export the type of its WebSocket streams: the client interceptor injects the
// trace headers into a WebSocket stream that an interceptor within it wraps, as into any other, and
// the RPC fails unless the server lists them. A WebSocket stream without spans isn't wrapped
// either: it sends those that another call sharing the CallInfo injects once it is open. And the
// client interceptor injects the trace headers before the transport opens the stream, as the
// interceptors within it may send the request header while they open it: one that sends a WebSocket
// stream's sends them, before the client interceptor can tell the stream. Add an interceptor that
// wraps streams or sends their request header while it opens them outside the client interceptor
// instead.
//
// A server interceptor passed to connect.NewServer traces the calls routed to the unknown handler
// (see connect.Server.SetUnknownHandler) as bidi_streaming RPCs of an unrecognized method: the
// client chose their procedure, so their spans have the resource and rpc.method "_OTHER", as
// OpenTelemetry names such a method, and the requested method as rpc.method_original. So does a
// server interceptor that another one passed to connect.NewServer applies while SetUnknownHandler
// wraps the handler, but not one applied later, such as on the first call. Requests that the
// transport rejects before the interceptor chain runs, such as connecthttp requests with an
// unsupported HTTP method, content type or compression, or an invalid timeout, have no server
// span.
//
// A client call span finishes once the RPC has reached a terminal state and no other stream method
// is still running. The terminal states are Close; any Receive error (including io.EOF); the first
// successful Receive of a client-streaming RPC, which reads its only response; any CloseSend error;
// a SendHeaders or Send error other than io.EOF (with connect v2.1.0 and later, other than any
// error that matches io.EOF under errors.Is, as connect documents), after which Receive reports the
// server's error, or with connect v2.0.2 and earlier any such error on a unary or server-streaming
// RPC, as connect.Client then abandons the stream; a failure to open the stream; a panic in a
// stream method; and the end of the RPC's context, whose error is not recorded if a Receive that
// was running when it ended returns the end of the stream or the RPC's only response. A successful
// unary response, or a not-modified error answering a GET, leaves its span open until Close, which
// connect.Client.CallUnary returns the error of, or the end of the context: if the context ends
// first, a Close error is not recorded. Close or drain client streams, or cancel their context, as
// connect requires, or their spans are never finished. Close abandons a stream: the error of a
// Receive that returns once Close has been called is not recorded, unless that Receive was running
// when Close was called and returns the server's verdict: an error that holds a *connect.Error that
// reports IsRemote and, with connect v2.1.0 and later, which also mark remote the errors that the
// client side produces for a call, has no cause, even wrapped in or joined with an interceptor's
// error. connecthttp's error for a response whose HTTP status rejects the call, as a proxy's or a
// load balancer's may, is recorded too: connect v2.0.2 and earlier don't mark it remote, but its
// message starts with "HTTP status ". So is its error for a WebSocket upgrade that such a status
// rejects (connect v2.2.0 and later), marked remote but with a cause: its message starts with
// "dial WebSocket: HTTP status ". Other errors that race Close are not recorded, since they
// cannot be distinguished reliably from teardown errors. With connect v2.0.2 and earlier, whose
// connectinprocess returns all that the server sends on a client-streaming RPC, a caller that reads
// past the only response gets results that the call span doesn't record: the generated
// CloseAndReceive only reads the first. A client-streaming RPC's span finishes with its response,
// as the CloseAndReceive that protoc-gen-connect-go generated before v2.2.0 never closes the
// stream: an error that Close returns afterwards, which the CloseAndReceive generated since then
// returns to the caller, is not recorded.
//
// Finished message spans are held in memory until their call span finishes, and the tracer drops
// traces of more than 100,000 spans. For streams with many messages, use WithStreamMessages(false)
// or enable partial flushing (DD_TRACE_PARTIAL_FLUSH_ENABLED).
//
// With Orchestrion or otelc, direct calls to connect.NewClient and connect.NewServer are
// instrumented automatically, including generated clients and handlers. Calls through constructor
// function values are not matched, and earlier interceptors can reject an RPC before tracing runs.
package connect

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectproto"

	"github.com/DataDog/dd-trace-go/v2/contrib/connectrpc.com/connecttrace"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
)

var instr *instrumentation.Instrumentation

func init() {
	instr = instrumentation.Load(instrumentation.PackageConnectRPCV2)
}

// NewClientInterceptor returns an interceptor that traces clients.
func NewClientInterceptor(opts ...Option) connectrpc.ClientInterceptor {
	cfg := newInterceptorConfig(opts...)
	warnIfHeaderCopiesSlices()
	return func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
		return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
			return cfg.traceClient(ctx, spec, next)
		}
	}
}

// NewServerInterceptor returns an interceptor that traces servers.
func NewServerInterceptor(opts ...Option) connectrpc.ServerInterceptor {
	cfg := newInterceptorConfig(opts...)
	return func(next connectrpc.ServerFunc) connectrpc.ServerFunc {
		unrecognized := wrapsUnknownHandler()
		return func(ctx context.Context, spec connectrpc.Spec, stream connectrpc.ServerStream) error {
			return cfg.traceServer(ctx, spec, unrecognized, stream, next)
		}
	}
}

func newInterceptorConfig(opts ...Option) *config {
	cfg := newConfig(opts...)
	instr.Logger().Debug("contrib/connectrpc.com/connect.v2: configuring interceptor: %#v", cfg.core)
	return cfg
}

// sharedSpec returns the part of spec that spans are tagged with.
func sharedSpec(spec connectrpc.Spec) connecttrace.Spec {
	return connecttrace.Spec{Procedure: spec.Procedure, StreamType: connecttrace.StreamType(spec.StreamType)}
}

var messageFinishMode = connecttrace.FinishMode{AllowEOF: true}

// transportProtocol returns the protocol of the call that info describes. A transport fills in the
// Spec of a call that it carries, and its Protocol unless it has no wire protocol, like
// connectinprocess. Any other call, such as one whose stream an interceptor returned itself, has an
// unknown protocol.
func transportProtocol(info *connectrpc.CallInfo) *connecttrace.Protocol {
	if info.Protocol == "" && info.Spec.Procedure != "" {
		return connecttrace.InProcessProtocol()
	}
	return connecttrace.ProtocolFor(info.Protocol)
}

// connectV21OrLater reports whether connect is v2.1.0 or later, which changed the errors of a call
// (connectrpc/connect-go#1105): it also marks remote the errors that the client side produces for
// a call, each wrapping its local cause, while a peer's verdict has none, and connecthttp sends a
// remote error that a handler returns once its context has ended with the code of the end. In
// connect v2.0.2 and earlier, only a peer's verdict is remote, and connectinprocess may keep the
// cause that the handler gave it.
//
// TODO: remove once the go.mod minimum of connect is v2.1.0 or later.
var connectV21OrLater = !strings.HasPrefix(connectrpc.Version, "2.0.")

// library describes connect's errors. Code and IsRemote report a nil *connectrpc.Error as
// CodeUnknown and not remote.
var library = connecttrace.Library{
	InspectError: func(err error) connecttrace.ErrorInfo {
		connectErr, ok := errors.AsType[*connectrpc.Error](err)
		if !ok {
			return connecttrace.ErrorInfo{}
		}
		remote := connectErr.IsRemote()
		return connecttrace.ErrorInfo{
			Coded: true, Nil: connectErr == nil, Code: connecttrace.Code(connectErr.Code()), Remote: remote,
			ClientSide: remote && connectV21OrLater && connectErr.Unwrap() != nil,
		}
	},
	IsNotModified: connecthttp.IsNotModifiedError,
	HoldsVerdict:  holdsVerdict,
	ErrorDetails: func(err error, tags connecttrace.ErrorDetailTags) {
		if connectErr, ok := errors.AsType[*connectrpc.Error](err); ok && connectErr != nil {
			connecttrace.TagErrorDetails(tags, connectErr.Details(), connectproto.UnmarshalErrorDetail)
		}
	},
}

// holdsVerdict reports whether err's tree holds a peer's verdict, even behind another
// *connectrpc.Error, as an interceptor that adds context to the server's error with
// connectrpc.NewError(connectrpc.CodeOf(err), message).WithCause(err) returns, or beside other
// errors, as errors.Join joins them, and so does WithCause for an error that has a cause. A
// verdict is remote, without a cause with connect v2.1.0 and later (see connectV21OrLater).
func holdsVerdict(err error) bool {
	return holdsConnectError(err, isPeerVerdict)
}

// holdsConnectError reports whether err's tree holds a *connectrpc.Error for which matches, which
// isn't passed nil, reports true, walking it as holdsVerdict describes.
func holdsConnectError(err error, matches func(*connectrpc.Error) bool) bool {
	for err != nil {
		if connectErr, ok := err.(*connectrpc.Error); ok {
			if connectErr == nil {
				return false
			}
			if matches(connectErr) {
				return true
			}
			err = connectErr.Unwrap()
			continue
		}
		if connectErr := adaptedConnectError(err); connectErr != nil && matches(connectErr) {
			return true
		}
		switch wrapper := err.(type) {
		case interface{ Unwrap() error }:
			err = wrapper.Unwrap()
		case interface{ Unwrap() []error }:
			return slices.ContainsFunc(wrapper.Unwrap(), func(err error) bool { return holdsConnectError(err, matches) })
		default:
			return false
		}
	}
	return false
}

// isPeerVerdict reports whether connectErr, which isn't nil, is a peer's verdict: remote, without
// a cause with connect v2.1.0 and later (see connectV21OrLater).
func isPeerVerdict(connectErr *connectrpc.Error) bool {
	return connectErr.IsRemote() && (!connectV21OrLater || connectErr.Unwrap() == nil)
}

// adaptedConnectError returns the *connectrpc.Error that err's As method yields, if any, which
// errors.As checks as it checks err. Like errors.As, holdsConnectError then goes on with err's own
// chain, not with the yielded error's causes: an error that adapts itself with
// connectrpc.NewError(code, message).WithCause(err) is one of them, so they may lead back to err.
func adaptedConnectError(err error) *connectrpc.Error {
	as, ok := err.(interface{ As(any) bool })
	if !ok {
		return nil
	}
	var connectErr *connectrpc.Error
	if !as.As(&connectErr) {
		return nil
	}
	return connectErr
}

// cloneHeader copies header, keys and value slices: connect.Header has no Clone method.
func cloneHeader(header *connectrpc.Header) *connectrpc.Header {
	clone := new(connectrpc.Header)
	for key, values := range header.All() {
		clone.SetValues(key, slices.Clone(values))
	}
	return clone
}

// headerSnapshot copies header's keys and value slices into a map shaped like an http.Header.
func headerSnapshot(header *connectrpc.Header) map[string][]string {
	snapshot := make(map[string][]string, header.Len())
	for key, values := range header.All() {
		snapshot[key] = slices.Clone(values)
	}
	return snapshot
}

// headerCarrier adapts a connect header to tracer.TextMapWriter and tracer.TextMapReader.
type headerCarrier struct {
	header *connectrpc.Header
}

// Set replaces the values of key with value, marked as injected (see clearInjected), so that
// injecting into the header of a reused CallInfo doesn't duplicate the trace headers.
func (c headerCarrier) Set(key, value string) {
	setInjected(c.header, key, value, "")
}

// setInjected replaces the values of key in header with value, marked as injected. merged is the
// application's W3C baggage that the tracer merged into value, if any (see mergingCarrier).
func setInjected(header *connectrpc.Header, key, value, merged string) {
	values := make([]string, 1, injectedCap)
	values[0] = value
	spare := values[:injectedCap]
	spare[mergedSlot], spare[valueSlot], spare[markSlot] = merged, value, injectedMark
	header.SetValues(key, values)
}

// baggageKey is the canonical key of the W3C baggage header: connect.Header doesn't allocate to
// canonicalize it.
const baggageKey = "Baggage"

// injectedMark is the last element of the slices that headerCarrier.Set writes, past their length,
// after the application's merged baggage, if any, and the injected value. connect keeps the request
// header of a reused CallInfo, and connect.Header keeps the slices that SetValues is given and
// yields them from All: the mark tells the trace headers that an earlier call injected from those
// of the application. The application's Set or SetValues replaces a marked slice, while its Add
// appends to it in place, leaving the mark, until the slice is full. The injected value tells one
// that the application overwrote in place, through the slice that Header.Values returns, which
// aliases the header.
const injectedMark = "\x00dd-trace-go:injected"

// injectedCap is the capacity of the slices that headerCarrier.Set writes. After the injected
// value, they have room for addedRoom values that the application adds, then the slots past their
// length.
const injectedCap = 10

// The slots past the length of the slices that headerCarrier.Set writes, which the application's
// added values overwrite once they reach them.
const (
	// mergedSlot holds the application's W3C baggage that the tracer merged into the injected value,
	// if any.
	mergedSlot = injectedCap - 3
	// valueSlot holds the injected value, which tells one that the application overwrote in place.
	valueSlot = injectedCap - 2
	// markSlot holds injectedMark.
	markSlot = injectedCap - 1
)

// addedRoom is the number of values that the application can add to a slice that
// headerCarrier.Set wrote before they overwrite its slots.
const addedRoom = mergedSlot - 1

// warnIfHeaderCopiesSlices logs a warning, once, if connect.Header doesn't keep the slices that
// SetValues is given, spare capacity included, and yield them from All, as connect v2.0.0 documents.
// The marks would then be lost: clearInjected would leave an earlier call's trace headers in the
// header of a reused CallInfo. The behaviour belongs to connect.Header, not to a header, so one
// probe stands for all of them, at no cost per call.
var warnIfHeaderCopiesSlices = sync.OnceFunc(func() {
	if !headerKeepsSlices(new(connectrpc.Header)) {
		instr.Logger().Warn("contrib/connectrpc.com/connect.v2: connect.Header no longer keeps the slices it is given: calls through a reused CallInfo may send the trace headers of an earlier call")
	}
})

// headerKeepsSlices reports whether header keeps a slice that SetValues is given, and yields it
// from All with its spare capacity.
func headerKeepsSlices(header *connectrpc.Header) bool {
	values := make([]string, 1, 2)
	header.SetValues("Probe", values)
	for _, got := range header.All() {
		return cap(got) == cap(values) && &got[0] == &values[0]
	}
	return false
}

// isInjected reports whether values start with one that headerCarrier.Set wrote, and that the
// application hasn't overwritten since. Any others were added by the application.
func isInjected(values []string) bool {
	if len(values) == 0 || len(values) > mergedSlot || cap(values) != injectedCap {
		return false
	}
	spare := values[:injectedCap]
	return spare[markSlot] == injectedMark && spare[valueSlot] == values[0]
}

// mergedBaggage returns the application's W3C baggage that the tracer merged into the injected
// value of values, which isInjected reports, if any.
func mergedBaggage(values []string) string {
	return values[:injectedCap][mergedSlot]
}

// clearInjected removes the trace headers that an earlier call injected into header, keeping the
// values that the application added to them. An injection only replaces the keys that it writes:
// without this, a call through a reused CallInfo would send those that an earlier call wrote and
// it doesn't, such as x-datadog-origin or baggage, or all of them if it injects nothing. The
// application's W3C baggage that the tracer merged into an injected value takes its place, as the
// tracer read it, so that the next injection merges it again.
func clearInjected(header *connectrpc.Header) {
	if header.Len() == 0 {
		return
	}
	for key, values := range header.All() {
		switch {
		case !isInjected(values):
		case mergedBaggage(values) != "":
			header.SetValues(key, append([]string{mergedBaggage(values)}, values[1:]...))
		case len(values) == 1:
			header.Delete(key)
		default:
			header.SetValues(key, slices.Clone(values[1:]))
		}
	}
}

// injectedSlice identifies a value slice that headerCarrier.Set wrote into a header, and holds
// the value injected.
type injectedSlice struct {
	key string
	// first is the slice's first element, which identifies the slice: the application may
	// overwrite its value, through the slice that Header.Values returns.
	first *string
	value string
	// merged is the application's W3C baggage that the tracer merged into value, if any.
	merged string
}

// holdsSlice reports whether injected holds the value slice of key whose first element is first.
func holdsSlice(injected []injectedSlice, key string, first *string) bool {
	for _, slice := range injected {
		if slice.key == key && slice.first == first {
			return true
		}
	}
	return false
}

// injectedSlices returns the value slices of header that headerCarrier.Set wrote.
func injectedSlices(header *connectrpc.Header) []injectedSlice {
	var injected []injectedSlice
	for key, values := range header.All() {
		if isInjected(values) {
			if injected == nil {
				injected = make([]injectedSlice, 0, header.Len())
			}
			injected = append(injected, injectedSlice{key: key, first: &values[0], value: values[0], merged: mergedBaggage(values)})
		}
	}
	return injected
}

// restoreInjected replaces the trace headers injected into header with injected, which
// injectedSlices returned, without reading the span that they were injected from.
func restoreInjected(header *connectrpc.Header, injected []injectedSlice) {
	clearInjected(header)
	for _, slice := range injected {
		setInjected(header, slice.key, slice.value, slice.merged)
	}
}

// dropAdded drops the values added to the trace headers of header that are still those of
// injected, which injectedSlices returned, so that the server receives them once, as when a proxy
// forwards the trace headers it received with Header.Add. W3C baggage keeps them: it is a list that
// the application may extend. A trace header whose value was replaced or deleted is left as it is.
func dropAdded(header *connectrpc.Header, injected []injectedSlice) {
	for key, values := range header.All() {
		if len(values) > 1 && isInjected(values) && !strings.EqualFold(key, baggageKey) &&
			holdsSlice(injected, key, &values[0]) {
			header.SetValues(key, values[:1])
		}
	}
}

// keepAddedBaggage runs reinject, which injects the trace headers into header again, keeping the
// members that the application added to the W3C baggage header, as dropAdded does, and those that
// the tracer merged into the injected value (see mergingCarrier), even if reinject panics: reinject
// replaces them if it writes the baggage header. Only the members that the value it writes didn't
// merge are added back: with LLM Observability, the tracer merges them all again, and a value
// written back merged those that the application had set when it was injected, which a call
// sharing the CallInfo may have merged since with those added later. A call sharing the CallInfo
// that injected its own baggage has already replaced or merged them, as any injection does.
func keepAddedBaggage(header *connectrpc.Header, reinject func()) {
	var added []string
	if values := header.Values(baggageKey); !isInjected(values) {
		added = slices.Clone(values)
	} else if len(values) > 1 || mergedBaggage(values) != "" {
		if merged := mergedBaggage(values); merged != "" {
			added = append(added, merged)
		}
		added = append(added, values[1:]...)
	}
	if len(added) == 0 {
		reinject()
		return
	}
	defer func() {
		values := header.Values(baggageKey)
		if !isInjected(values) {
			// reinject wrote no baggage, or panicked before it did: clearInjected kept the
			// application's.
			return
		}
		merged := memberSet(mergedBaggage(values))
		for _, value := range added {
			if value = unmergedMembers(value, merged); value != "" {
				header.Add(baggageKey, value)
			}
		}
	}()
	reinject()
}

// memberSet returns the members of the W3C baggage value, without surrounding whitespace, or nil
// if value is empty. The application may forward the baggage of a request it serves, of any size,
// so keepAddedBaggage looks its members up in a set, in time linear in the size of the baggage.
func memberSet(value string) map[string]struct{} {
	if value == "" {
		return nil
	}
	members := make(map[string]struct{}, strings.Count(value, ",")+1)
	for member := range strings.SplitSeq(value, ",") {
		members[strings.TrimSpace(member)] = struct{}{}
	}
	return members
}

// unmergedMembers returns the members of the W3C baggage value that aren't in merged (see
// memberSet).
func unmergedMembers(value string, merged map[string]struct{}) string {
	if len(merged) == 0 {
		return value
	}
	var kept []string
	dropped := false
	for member := range strings.SplitSeq(value, ",") {
		if _, ok := merged[strings.TrimSpace(member)]; ok {
			dropped = true
		} else {
			kept = append(kept, member)
		}
	}
	if !dropped {
		return value
	}
	return strings.Join(kept, ",")
}

// injectionChanged reports whether the injected values of header are no longer exactly those of
// injected, which injectedSlices returned: something replaced, removed or injected some since.
func injectionChanged(header *connectrpc.Header, injected []injectedSlice) bool {
	kept, foreign := compareInjected(header, injected)
	return foreign || kept != len(injected)
}

// injectionReplaced reports whether a call sharing the CallInfo has replaced the injected values of
// header since injectedSlices returned injected: it has injected its own, or removed them all as an
// untraced call does. The application's changes to some of them are not a replacement, but its
// changes to all of them are mistaken for one, as the package documentation says.
func injectionReplaced(header *connectrpc.Header, injected []injectedSlice) bool {
	kept, foreign := compareInjected(header, injected)
	return foreign || (kept == 0 && len(injected) > 0)
}

// compareInjected counts the injected values of header that are still those of injected, and
// reports whether it has others.
func compareInjected(header *connectrpc.Header, injected []injectedSlice) (kept int, foreign bool) {
	for key, values := range header.All() {
		if !isInjected(values) {
			continue
		}
		if !holdsSlice(injected, key, &values[0]) {
			return kept, true
		}
		kept++
	}
	return kept, false
}

// ForeachKey calls handler with every value of every key, like tracer.HTTPHeadersCarrier, except
// that it joins the values of W3C baggage, a list that a header may repeat, into one: the tracer
// extracts only the last, and the client sends the members that the application adds as values of
// their own.
func (c headerCarrier) ForeachKey(handler func(key, value string) error) error {
	for key, values := range c.header.All() {
		if len(values) > 1 && strings.EqualFold(key, baggageKey) {
			values = []string{strings.Join(values, ",")}
		}
		for _, value := range values {
			if err := handler(key, value); err != nil {
				return err
			}
		}
	}
	return nil
}

// inject replaces the trace headers that an earlier call injected into header with those of the
// span of ctx, if any.
func (cfg *config) inject(ctx context.Context, header *connectrpc.Header) {
	var spanContext *tracer.SpanContext
	if span, ok := tracer.SpanFromContext(ctx); ok {
		spanContext = span.Context()
	}
	cfg.injectSpanContext(spanContext, header)
}

// injectionCarrier returns the carrier to inject spanContext into header, from which clearInjected
// removed an earlier injection: a mergingCarrier, also returned, if header holds the application's
// W3C baggage, or a headerCarrier, which costs no allocation.
func injectionCarrier(header *connectrpc.Header, spanContext *tracer.SpanContext) (tracer.TextMapWriter, *mergingCarrier) {
	if len(header.Values(baggageKey)) == 0 {
		return headerCarrier{header: header}, nil
	}
	merging := &mergingCarrier{headerCarrier: headerCarrier{header: header}, spanContext: spanContext}
	return merging, merging
}

// mergingCarrier is the headerCarrier of an injection into a header that holds the application's
// W3C baggage. With LLM Observability, the tracer reads it through ForeachKey, and merges its
// members, except the llmobs.* ones and those of the span's baggage items, into the baggage header
// that it injects, or deletes it if it injects none. Without LLM Observability, the tracer doesn't
// read it, and replaces it if it injects baggage, but a propagator may read it all the same (see
// tracer.WithPropagator): a read doesn't tell a merge. Set tells one by the value that it sets,
// and keeps the baggage that the tracer merged with that value, which clearInjected gives back.
// finish deletes the baggage that the tracer would have deleted: it can only delete from its own
// carriers.
type mergingCarrier struct {
	headerCarrier
	// spanContext is the span context that the tracer injects, whose baggage items win over the
	// application's members of their keys.
	spanContext *tracer.SpanContext
	// read is the application's baggage that the tracer read, if it did.
	read string
	// set is whether the tracer set the baggage header.
	set bool
}

func (c *mergingCarrier) ForeachKey(handler func(key, value string) error) error {
	return c.headerCarrier.ForeachKey(func(key, value string) error {
		if strings.EqualFold(key, baggageKey) {
			c.read = value
		}
		return handler(key, value)
	})
}

func (c *mergingCarrier) Set(key, value string) {
	if !strings.EqualFold(key, baggageKey) {
		c.headerCarrier.Set(key, value)
		return
	}
	c.set = true
	merged := ""
	if c.read != "" && mergedInto(c.read, value, c.spanContext.ForeachBaggageItem) {
		merged = c.read
	}
	setInjected(c.header, key, value, merged)
}

// finish deletes the application's baggage if the tracer read it, set no baggage header, and
// would have merged none of its members: it has none that the tracer merges, or the first one
// exceeds the tracer's limit on bytes, where the tracer stops. c may be nil.
func (c *mergingCarrier) finish() {
	if c == nil || c.read == "" || c.set {
		return
	}
	ownKeys := make(map[string]struct{})
	c.spanContext.ForeachBaggageItem(func(key, value string) bool {
		if value != "" {
			ownKeys[key] = struct{}{}
		}
		return true
	})
	for member := range strings.SplitSeq(c.read, ",") {
		member = strings.TrimSpace(member)
		key, ok := mergeableKey(member)
		if !ok {
			continue
		}
		if _, own := ownKeys[key]; own {
			continue
		}
		if len(member) <= baggageMaxBytes {
			return
		}
		break
	}
	c.header.Delete(baggageKey)
}

// mergedInto reports whether the baggage value that the tracer injected after it read the
// application's baggage read merged it. The tracer's value starts with the llmobs.* and the span's
// baggage items, and goes on with read's members in order, except those that it skips (see
// mergeableKey) and those of the keys of the span's baggage items with a value, which win, up to
// one that would exceed its limits on baggage. Those keys are those of spanBaggage, the span's
// baggage items: the tracer injects the items up to one past its limits, but skips the members of
// all of their keys. value merged read if, after some of its first members, taken for the
// tracer's own, it has the members that the tracer would have merged then, and no other: as they
// keep their text, a repeated member is matched once for each time read has it. Otherwise the
// tracer replaced read, as it does without LLM Observability. The tracer doesn't tell which: a
// value that replaced read with the span's baggage items of all of its keys is taken for a merge,
// as the package documentation says.
func mergedInto(read, value string, spanBaggage func(handler func(key, value string) bool)) bool {
	members := strings.Split(value, ",")
	for i, member := range members {
		members[i] = strings.TrimSpace(member)
	}
	ownKeys := make(map[string]struct{}, len(members))
	spanBaggage(func(key, value string) bool {
		if value != "" {
			ownKeys[key] = struct{}{}
		}
		return true
	})
	// The tracer's value has at most baggageMaxMembers members, so this tries as many splits.
	for own := 0; ; own++ {
		if mergedAfter(read, value, members[own:], ownKeys) {
			return true
		}
		if own == len(members) {
			return false
		}
		if key, val, ok := strings.Cut(members[own], "="); ok && strings.TrimSpace(val) != "" {
			ownKeys[strings.TrimSpace(key)] = struct{}{}
		}
	}
}

// mergedAfter reports whether merged, the members of the baggage value after the tracer's own,
// whose keys are ownKeys, are those that the tracer would have merged from read (see mergedInto).
func mergedAfter(read, value string, merged []string, ownKeys map[string]struct{}) bool {
	for member := range strings.SplitSeq(read, ",") {
		member = strings.TrimSpace(member)
		key, ok := mergeableKey(member)
		if _, own := ownKeys[key]; !ok || own {
			continue
		}
		if len(merged) == 0 {
			return strings.Count(value, ",")+1 >= baggageMaxMembers || len(value)+len(",")+len(member) > baggageMaxBytes
		}
		if merged[0] != member {
			return false
		}
		merged = merged[1:]
	}
	return len(merged) == 0
}

// baggageMaxMembers and baggageMaxBytes are the tracer's limits on the W3C baggage that it injects.
const (
	baggageMaxMembers = 64
	baggageMaxBytes   = 8192
)

// mergeableKey returns the key of a member of the application's W3C baggage, and reports whether
// the tracer merges it with LLM Observability: it skips the members without a key and those of
// llmobsBaggageKeys.
func mergeableKey(member string) (key string, ok bool) {
	key, _, ok = strings.Cut(member, "=")
	key = strings.TrimSpace(key)
	return key, ok && key != "" && !slices.Contains(llmobsBaggageKeys, key)
}

// llmobsBaggageKeys are the keys of the llmobs.* baggage members that the tracer injects itself
// with LLM Observability.
var llmobsBaggageKeys = []string{
	"llmobs.parent_id", "llmobs.trace_id", "llmobs.ml_app", "llmobs.session_id", "llmobs.sample_rate",
	"llmobs.sampling_decision", "llmobs.parent_agent_span_id", "llmobs.parent_agent_name",
}
