// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

// Package kratos provides tracing middleware for Kratos v3 request/response
// HTTP and unary gRPC clients and servers. Transport metadata and extracted
// context are applied before caller-supplied span options, so explicit options
// retain precedence.
package kratos

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	clienttrace "net/http/httptrace"
	"net/url"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/baggage"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
	appsechttpsec "github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/httpsec"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/httptrace"

	kratoserrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/middleware/circuitbreaker"
	"github.com/go-kratos/kratos/v3/transport"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/status"
)

// The named package key also coordinates unary span deduplication with the
// generic gRPC interceptors. They consume the direction/method marker once.
const component = instrumentation.PackageGoKratosV3

// callState belongs to one middleware invocation, never to the shared config.
type callState struct {
	grpcMethod      string
	grpcSpan        *tracer.Span
	grpcPriority    int
	grpcHeaders     metadata.MD
	grpcBaggage     map[string]string
	grpcPolicy      atomic.Pointer[grpcErrorPolicy]
	received        atomic.Bool
	checkReply      bool
	initialReply    http.Header
	initialResponse *http.Response
	initialStatus   int
}

type grpcErrorPolicy struct {
	check        func(error, codes.Code) bool
	noDebugStack bool
}

// The generic unary interceptor can supply its error policy without importing
// the Kratos integration or finishing the span before the middleware returns.
func (s *callState) KratosGRPCMethod() string { return s.grpcMethod }

func (s *callState) KratosGRPCSpan() *tracer.Span { return s.grpcSpan }

func (s *callState) KratosGRPCPriority() int { return s.grpcPriority }

func (s *callState) KratosGRPCHeaders() metadata.MD { return s.grpcHeaders }

func (s *callState) KratosGRPCBaggage() map[string]string { return s.grpcBaggage }

func (s *callState) SetGRPCErrorPolicy(check func(error, codes.Code) bool, noDebugStack bool) {
	s.grpcPolicy.Store(&grpcErrorPolicy{check: check, noDebugStack: noDebugStack})
}

// A structural interface avoids importing the HTTP transport, allowing
// Orchestrion and otelc to inject this middleware into transport constructors.
type httpTransporter interface {
	transport.Transporter
	httpRequest
}

type httpRequest interface {
	Request() *http.Request
	PathTemplate() string
}

// Custom HTTP clients can expose a response even when they reuse an
// empty reply header and do not run net/http trace hooks.
type httpClientResponse interface {
	Response() *http.Response
}

var instr *instrumentation.Instrumentation

func init() {
	instr = instrumentation.Load(component)
}

// Server returns middleware that traces Kratos request/response HTTP and unary
// gRPC server calls. For HTTP, also register HTTPServerFilter to capture the
// final response status and include response encoding in the span duration.
func Server(opts ...Option) middleware.Middleware {
	cfg := new(config)
	serverDefaults(cfg)
	applyOptions(cfg, opts)
	prepareSpanConfig(cfg, ext.SpanKindServer)
	return cfg.server
}

func (cfg *config) server(handler middleware.Handler) middleware.Handler {
	return func(ctx context.Context, req any) (reply any, err error) {
		tr, ok := transport.FromServerContext(ctx)
		if !ok {
			return handler(ctx, req)
		}

		var inferredSpan *tracer.Span
		if tr.Kind() == transport.KindHTTP {
			if httpTr, ok := tr.(httpTransporter); ok && httpTr.Request() != nil {
				inferredSpan, ctx = httptrace.StartInferredSpanFromRequest(ctx, httpTr.Request())
			}
		}

		tags := startSpanTags(cfg, tr, ext.SpanKindServer)
		var parentCtx *tracer.SpanContext
		if header := tr.RequestHeader(); header != nil {
			if spanctx, extractErr := tracer.Extract(headerCarrier{Header: header}); extractErr == nil {
				parentCtx = spanctx
				if spanctx != nil {
					var items map[string]string
					spanctx.ForeachBaggageItem(func(key, value string) bool {
						if items == nil {
							items = make(map[string]string)
						}
						items[key] = value
						return true
					})
					if len(items) > 0 {
						ctx = baggage.SetAll(ctx, items)
						if tr.Kind() == transport.KindHTTP {
							httptrace.SetBaggageTags(tags, items)
						}
					}
				}
			}
		}

		spanOpts := startSpanOptions(cfg, tags)
		if inferredSpan != nil {
			spanOpts = append(spanOpts, tracer.ChildOf(inferredSpan.Context()))
		} else if parentCtx != nil {
			if links := parentCtx.SpanLinks(); links != nil {
				spanOpts = append(spanOpts, tracer.WithSpanLinks(links))
			}
			spanOpts = append(spanOpts, tracer.ChildOf(parentCtx))
		}
		spanOpts = append(spanOpts, cfg.spanOpts...)

		span, spanCtx := tracer.StartSpanFromContext(ctx, operationName(tr, instrumentation.ComponentServer), spanOpts...)
		var call *callState
		if tr.Kind() == transport.KindGRPC {
			call = &callState{grpcMethod: ext.SpanKindServer + ":" + tr.Operation(), grpcSpan: span}
			spanCtx = context.WithValue(spanCtx, component, call)
		}
		if tr.Kind() != transport.KindHTTP {
			defer func() { finishSpan(span, tr, err, ext.SpanKindServer, cfg, 0, call) }()
			return handler(spanCtx, req)
		}

		var recordPanic func(*tracer.Span)
		defer func() {
			if state, ok := ctx.Value(httpResponseKey{}).(*httpResponseState); ok {
				requestErr, panicFn := err, recordPanic
				state.register(func(code int) {
					cfg.finishHTTPServer(span, inferredSpan, tr, requestErr, panicFn, code)
				})
				return
			}
			cfg.finishHTTPServer(span, inferredSpan, tr, err, recordPanic, 0)
		}()

		completed := false
		var recovered any
		var pending func(*tracer.Span)
		func() {
			defer func() {
				if !completed {
					recovered = recover()
					pending = cfg.captureHTTPPanic(recovered, span, inferredSpan)
					if recovered != nil {
						recordPanic = pending
						panic(recovered)
					}
				}
			}()
			reply, err = handler(spanCtx, req)
			completed = true
		}()
		// With GODEBUG=panicnil=1, recovering panic(nil) returns nil.
		// Unlike runtime.Goexit, it returns control to this point.
		if !completed {
			recordPanic = pending
			panic(recovered)
		}
		return reply, err
	}
}

func (cfg *config) captureHTTPPanic(value any, span, inferredSpan *tracer.Span) func(*tracer.Span) {
	// A tracer restart between span starts can give them different settings.
	// Capture once if either needs the stack; each span applies its own policy.
	noStack := cfg.noDebugStack || (!span.DebugStackEnabled() && !inferredSpan.DebugStackEnabled())
	return httptrace.CapturePanic(value, noStack)
}

func (cfg *config) finishHTTPServer(span, inferredSpan *tracer.Span, tr transport.Transporter, err error, recordPanic func(*tracer.Span), code int) {
	if recordPanic != nil {
		// A committed or recovered 5xx describes the response, not
		// the cause of the failure. Keep the original panic error.
		for _, s := range []*tracer.Span{span, inferredSpan} {
			if s == nil {
				continue
			}
			if code > 0 {
				setHTTPStatus(s, code, cfg)
			}
			recordPanic(s)
			s.Finish()
		}
		return
	}
	finishSpan(span, tr, err, ext.SpanKindServer, cfg, code, nil)
	if inferredSpan != nil {
		finishInferredHTTPSpan(inferredSpan, err, cfg, code)
	}
}

// Client returns middleware that traces Kratos request/response HTTP and unary
// gRPC client calls and injects the trace context into outgoing headers.
func Client(opts ...Option) middleware.Middleware {
	cfg := new(config)
	clientDefaults(cfg)
	applyOptions(cfg, opts)
	prepareSpanConfig(cfg, ext.SpanKindClient)
	return cfg.client
}

func (cfg *config) client(handler middleware.Handler) middleware.Handler {
	return func(ctx context.Context, req any) (reply any, err error) {
		tr, ok := transport.FromClientContext(ctx)
		if !ok {
			return handler(ctx, req)
		}

		spanOpts := startSpanOptions(cfg, startSpanTags(cfg, tr, ext.SpanKindClient))
		spanOpts = append(spanOpts, cfg.spanOpts...)
		span, spanCtx := tracer.StartSpanFromContext(ctx, operationName(tr, instrumentation.ComponentClient), spanOpts...)
		var call *callState
		defer func() { finishSpan(span, tr, err, ext.SpanKindClient, cfg, 0, call) }()
		if tr.Kind() == transport.KindGRPC {
			call = &callState{grpcMethod: ext.SpanKindClient + ":" + tr.Operation(), grpcSpan: span}
			spanCtx = context.WithValue(spanCtx, component, call)
		} else if tr.Kind() == transport.KindHTTP {
			// Local middleware errors can look identical to decoded responses.
			// A custom RoundTripper need not fire net/http trace hooks.
			call = new(callState)
			if ht, ok := tr.(httpTransporter); ok && isKratosHTTPTransport(ht) {
				spanCtx = &responseContext{Context: spanCtx, tr: ht, call: call}
			} else {
				// A custom transport may expose only a reply header. Do not
				// count headers left over from a previous attempt.
				call.checkReply = true
				if client, ok := tr.(httpClientResponse); ok {
					call.initialResponse = client.Response() //nolint:bodyclose // Borrowed from the transport; the decoder owns the body.
					if call.initialResponse != nil {
						call.initialStatus = call.initialResponse.StatusCode
					}
				}
				if h := tr.ReplyHeader(); hasHeader(h) {
					call.initialReply = make(http.Header)
					for _, key := range h.Keys() {
						call.initialReply[key] = slices.Clone(h.Values(key))
					}
				}
				spanCtx = clienttrace.WithClientTrace(spanCtx, &clienttrace.ClientTrace{
					GotFirstResponseByte: func() { call.received.Store(true) },
				})
			}
		}
		for key, value := range baggage.All(ctx) {
			span.SetBaggageItem(key, value)
		}
		out, restore := injectContext(spanCtx, span, tr, call)
		if call != nil && call.grpcSpan != nil {
			call.grpcPriority, _ = span.Context().SamplingPriority()
		}
		if restore != nil {
			defer restore()
		}
		return handler(out, req)
	}
}

// Kratos v3 looks up the client transport in Client.do only after
// http.Client.Do succeeds, immediately before storing the response headers.
// This also covers custom RoundTrippers that skip httptrace and return nil
// or reused headers. Only count the Invoke handler, not auxiliary Client.Do
// calls or HTTP trace callbacks that inherit the same context.
type responseContext struct {
	context.Context
	tr   httpTransporter
	call *callState
}

func (c *responseContext) Value(key any) any {
	v := c.Context.Value(key)
	if v == c.tr && !c.call.received.Load() {
		if fromHTTPInvoke() {
			c.call.received.Store(true)
		}
	}
	return v
}

func fromHTTPInvoke() bool {
	// Context.Value can be forwarded through arbitrarily many middleware
	// wrappers. Grow only if the lookup or its callers were truncated.
	for pcs := make([]uintptr, 16); ; pcs = make([]uintptr, len(pcs)*2) {
		n := runtime.Callers(3, pcs)
		frames := runtime.CallersFrames(pcs[:n])
		for {
			frame, more := frames.Next()
			if strings.HasSuffix(frame.Function, "github.com/go-kratos/kratos/v3/transport.FromClientContext") {
				const client = "github.com/go-kratos/kratos/v3/transport/http.(*Client)."
				caller, hasParent := frames.Next()
				if !hasParent {
					break
				}
				parent, _ := frames.Next()
				return strings.HasSuffix(caller.Function, client+"do") && strings.Contains(parent.Function, client+"invoke.func")
			}
			if !more {
				break
			}
		}
		if n < len(pcs) {
			return false
		}
	}
}

// net/http wraps request failures in url.Error, but a decoded Kratos error
// can itself wrap a URL parsing error. The outermost of the two wins.
func hasHTTPResponse(err error, call *callState, tr transport.Transporter) bool {
	e, ok := errors.AsType[*kratoserrors.Error](err)
	// Compare the actual sentinel, not errors.Is: Kratos considers
	// a remote error with the same code and reason equal to it.
	if !ok || e == circuitbreaker.ErrNotAllowed {
		return false
	}
	if requestErr, ok := errors.AsType[*url.Error](err); ok {
		if cause, _ := errors.AsType[*url.Error](e.Unwrap()); cause != requestErr {
			return false
		}
	}
	if call == nil {
		return false
	}
	if call.received.Load() {
		return true
	}
	if !call.checkReply {
		return false
	}
	if client, ok := tr.(httpClientResponse); ok {
		// A retry may fail locally with the previous response still set.
		resp := client.Response() //nolint:bodyclose // Inspect the borrowed response without consuming or closing it.
		if resp != nil && resp.StatusCode == int(e.Code) {
			if call.initialResponse == nil || resp.StatusCode != call.initialStatus {
				return true
			}
			if resp != call.initialResponse && freshResponse(call.initialResponse, resp, client.Response(), e) { //nolint:bodyclose // Borrowed from the transport.
				return true
			}
		}
	}
	return call.replyChanged(tr.ReplyHeader())
}

// A shallow copy has a new address even after a local failure. Only use
// identities that are stable across reads of the current response.
func freshResponse(previous, current, again *http.Response, err *kratoserrors.Error) bool {
	if again == nil {
		return false
	}
	if current == again || (current.Request != nil && current.Request == again.Request && current.Request != previous.Request) {
		return true
	}
	// A retry can replace both the header map and the body with
	// empty placeholders. Inspect size without reading a borrowed body.
	header := reflect.ValueOf(current.Header).Pointer()
	newHeader := header != 0 && header == reflect.ValueOf(again.Header).Pointer() && header != reflect.ValueOf(previous.Header).Pointer()
	if current.ContentLength > 0 && current.ContentLength == again.ContentLength && current.ContentLength != previous.ContentLength {
		return true
	}
	if r := bodyReader(current.Body); r != nil && r == bodyReader(again.Body) && r != bodyReader(previous.Body) {
		return true
	}
	// Retry cleanup can replace even an already empty map. Without a
	// distinct request or body, only accept a new empty map for the
	// status-only error returned by Kratos decoding an empty response.
	if len(current.Header) == 0 && (err.Reason != kratoserrors.UnknownReason || err.Message != "" || len(err.Metadata) != 0) {
		return false
	}
	return newHeader
}

// Compare the underlying reader, not the (possibly non-comparable)
// wrapper. Size survives decoding; the capacity of a drained bytes.Buffer
// cannot distinguish a response from a reset or preallocated buffer.
func bodyReader(body io.Reader) io.Reader {
	// Bound traversal in case a wrapper embeds itself through an interface.
	for range 8 {
		switch r := body.(type) {
		case *bytes.Buffer:
			// Cleanup can retain the old ContentLength. A changed
			// length is checked separately in freshResponse.
			if r != nil && r.Len() > 0 {
				return r
			}
			return nil
		case *strings.Reader:
			if r != nil && r.Size() > 0 {
				return r
			}
			return nil
		case *bytes.Reader:
			if r != nil && r.Size() > 0 {
				return r
			}
			return nil
		}
		v := reflect.Indirect(reflect.ValueOf(body))
		if v.Kind() != reflect.Struct {
			return nil
		}
		body = nil
		for i := range v.NumField() {
			if f := v.Field(i); f.CanInterface() && v.Type().Field(i).Anonymous {
				if reader, ok := reflect.TypeAssert[io.Reader](f); ok {
					body = reader
					break
				}
			}
		}
	}
	return nil
}

func (c *callState) replyChanged(h transport.Header) bool {
	if !hasHeader(h) {
		return false
	}
	if c.initialReply == nil {
		return true
	}
	keys := h.Keys()
	// Clearing stale headers before a retry is not a response. A
	// response with no headers needs independent evidence from HTTP.
	if len(keys) == 0 {
		return false
	}
	if len(keys) != len(c.initialReply) {
		return true
	}
	for _, key := range keys {
		if before, ok := c.initialReply[key]; !ok || !slices.Equal(before, h.Values(key)) {
			return true
		}
	}
	return false
}

// net/http embeds the full URL in transport errors. Only report a copy:
// query parameters, fragments and credentials do not belong in error.message.
func clientTransportError(err error, tr transport.Transporter) error {
	requestErr, ok := errors.AsType[*url.Error](err)
	if !ok {
		return err
	}
	if requestErr == nil || requestErr.Err == nil {
		return errors.New("HTTP transport error")
	}
	safe := *requestErr
	// net/http includes the raw Location header in malformed redirect
	// errors. Format through url.Error so fmt also catches panicking causes.
	safe.URL = ""
	if cause := safe.Error(); strings.ContainsAny(cause, "?#@%") || strings.Contains(cause, "://") {
		safe.Err = errors.New("HTTP transport error")
	}
	failed, parseErr := url.Parse(requestErr.URL)
	if parseErr == nil && failed.Opaque == "" {
		clean := sanitizedURL(*failed)
		safe.URL = clean.String()
	}
	if err == requestErr {
		return &safe
	}
	// Preserve application redaction while removing URL copies in wrapper
	// text, including a relative RequestURI without the scheme or host.
	outer := err.Error()
	message := strings.ReplaceAll(outer, requestErr.Error(), safe.Error())
	if requestErr.URL != "" {
		message = strings.ReplaceAll(message, requestErr.URL, safe.URL)
	}
	// A redirect can fail on a different URL from the one in the wrapper.
	if ht, ok := tr.(httpTransporter); ok {
		if req := ht.Request(); req != nil && req.URL != nil {
			message = redactRequestURL(message, req.URL)
		}
	}
	if failed != nil {
		message = redactRequestURL(message, failed)
	}
	if message == outer {
		return err
	}
	return errors.New(message)
}

func sanitizedURL(u url.URL) url.URL {
	u.User = nil
	u.RawQuery, u.ForceQuery, u.Fragment = "", false, ""
	return u
}

func redactRequestURL(message string, u *url.URL) string {
	clean := sanitizedURL(*u)
	if raw := u.String(); raw != "" && raw != clean.String() {
		message = strings.ReplaceAll(message, raw, clean.String())
	}
	if uri := u.RequestURI(); uri != clean.RequestURI() {
		message = strings.ReplaceAll(message, uri, clean.RequestURI())
	}
	return message
}

// Kratos may return a typed nil header map before a request exists.
func hasHeader(h transport.Header) bool {
	v := reflect.ValueOf(h)
	return h != nil && ((v.Kind() != reflect.Map && v.Kind() != reflect.Pointer) || !v.IsNil())
}

func injectContext(ctx context.Context, span *tracer.Span, tr transport.Transporter, call *callState) (context.Context, func()) {
	header := tr.RequestHeader()
	var carrier tracer.TextMapWriter
	var grpc *grpcCarrier
	// The Kratos HTTP transport snapshots RequestHeader at construction.
	// A preceding middleware can replace the map on the request it sends.
	httpTr, isHTTP := tr.(httpTransporter)
	if isHTTP && tr.Kind() == transport.KindHTTP && isKratosHTTPTransport(httpTr) && httpTr.Request() != nil {
		carrier = requestCarrier(httpTr.Request())
	} else if hasHeader(header) {
		carrier = headerCarrier{Header: header}
		if tr.Kind() == transport.KindGRPC {
			// Kratos appends its headers to outgoing metadata. Remove only the
			// keys actually injected, from a copy of the caller's metadata.
			md, _ := metadata.FromOutgoingContext(ctx)
			grpc = &grpcCarrier{Header: header, md: md}
			carrier = grpc
		}
	} else if isHTTP && tr.Kind() == transport.KindHTTP {
		if req := httpTr.Request(); req != nil {
			carrier = requestCarrier(req)
		}
	}
	var attempt httpAttempt
	var beforeRequest http.Header
	if tr.Kind() == transport.KindHTTP && carrier != nil {
		if h, ok := carrier.(tracer.HTTPHeadersCarrier); ok {
			attempt.raw = http.Header(h)
		} else if !canDeleteHeader(header) && isHTTP && httpTr.Request() != nil {
			// An opaque wrapper may be backed by the request actually sent.
			// Use its deletable map so both accessors see this attempt.
			raw := requestCarrier(httpTr.Request())
			attempt.raw = http.Header(raw)
			beforeRequest = maps.Clone(attempt.raw)
			carrier = raw
		} else if !canDeleteHeader(header) {
			// No way to undo Set on this carrier. Give the next handler
			// an attempt-local header rather than leaking an empty value.
			local := attemptHeader{make(http.Header)}
			for _, key := range header.Keys() {
				for _, value := range header.Values(key) {
					local.Add(key, value)
				}
			}
			ctx = transport.NewClientContext(ctx, withRequestHeader(tr, local))
			carrier = tracer.HTTPHeadersCarrier(local.Header)
		} else {
			attempt.header = header
		}
		if attempt.raw != nil || attempt.header != nil {
			attempt.before = attempt.baggage()
		}
	}
	if carrier != nil {
		if err := tracer.Inject(span.Context(), carrier); err != nil {
			instr.Logger().Warn("contrib/go-kratos/kratos.v3: failed to inject trace headers: %s", err.Error())
		}
	}
	if beforeRequest != nil {
		ctx = transport.NewClientContext(ctx, withRequestHeader(tr, requestView(attempt.raw, beforeRequest, header)))
	}
	if attempt.raw != nil || attempt.header != nil {
		attempt.after = attempt.baggage()
		if len(attempt.before)+len(attempt.after) > 0 {
			return ctx, attempt.restore
		}
	}
	if grpc != nil {
		call.grpcHeaders = grpc.injected
		// A custom propagator can use baggage to select its sampling
		// header. Keep that selection stable across middleware changes.
		span.Context().ForeachBaggageItem(func(key, value string) bool {
			if call.grpcBaggage == nil {
				call.grpcBaggage = make(map[string]string)
			}
			call.grpcBaggage[key] = value
			return true
		})
		if grpc.md != nil {
			ctx = metadata.NewOutgoingContext(ctx, grpc.md)
		}
		if len(grpc.saved) > 0 {
			return ctx, grpc.restoreBaggage
		}
	}
	return ctx, nil
}

type attemptHeader struct{ http.Header }

// Keep the request live. Only caller fields that differ from the wire
// need an overlay, and the tracer's writes take precedence over them.
func requestView(raw, before http.Header, header transport.Header) transport.Header {
	var caller http.Header
	for _, key := range header.Keys() {
		values := header.Values(key)
		// HTTPHeadersCarrier.Set replaces the slice even on a same-value
		// retry. The shallow snapshot retains the original backing array.
		old, current := before.Values(key), raw.Values(key)
		if len(old) != len(current) || (len(old) > 0 && &old[0] != &current[0]) || slices.Equal(values, current) {
			continue
		}
		if caller == nil {
			caller = make(http.Header)
		}
		for _, value := range values {
			caller.Add(key, value)
		}
	}
	if caller == nil {
		return attemptHeader{raw}
	}
	return requestOverlay{attemptHeader{raw}, caller}
}

type requestOverlay struct {
	attemptHeader
	caller http.Header
}

func (h requestOverlay) Get(key string) string {
	if values := h.Values(key); len(values) != 0 {
		return values[0]
	}
	return ""
}

func (h requestOverlay) Values(key string) []string {
	if values := h.caller.Values(key); values != nil {
		return values
	}
	return h.Header.Values(key)
}

func (h requestOverlay) Keys() []string {
	keys := h.attemptHeader.Keys()
	for key := range h.caller {
		if _, ok := h.Header[key]; !ok {
			keys = append(keys, key)
		}
	}
	return keys
}

func (h requestOverlay) Set(key, value string) {
	h.caller.Del(key)
	h.Header.Set(key, value)
}

func (h requestOverlay) Add(key, value string) {
	// Only forward the new value, not any caller-only fields.
	if h.caller.Values(key) != nil {
		h.caller.Add(key, value)
	}
	h.Header.Add(key, value)
}

func (h requestOverlay) Del(key string) {
	h.caller.Del(key)
	h.Header.Del(key)
}

func (h attemptHeader) Keys() []string { return slices.Collect(maps.Keys(h.Header)) }

type attemptTransport struct {
	transport.Transporter
	header transport.Header
}

func (t attemptTransport) RequestHeader() transport.Header { return t.header }

func withRequestHeader(tr transport.Transporter, header transport.Header) transport.Transporter {
	base := attemptTransport{tr, header}
	req, ok := tr.(httpRequest)
	if !ok {
		return base
	}
	type response interface{ Response() http.ResponseWriter }
	if resp, ok := tr.(response); ok {
		return struct {
			attemptTransport
			httpRequest
			response
		}{base, req, resp}
	}
	return struct {
		attemptTransport
		httpRequest
	}{base, req}
}

func canDeleteHeader(h transport.Header) bool {
	switch h.(type) {
	case interface{ Del(string) }, interface{ Delete(string) }:
		return true
	}
	t := reflect.TypeOf(h)
	return t.Kind() == reflect.Map && t.Key() == reflect.TypeFor[string]()
}

// Keep the original carrier for injection: the tracer handles repeated
// HTTP baggage fields and removes alternate spellings on that carrier.
type httpAttempt struct {
	raw           http.Header
	header        transport.Header
	before, after http.Header
}

func (a *httpAttempt) baggage() http.Header {
	var out http.Header
	save := func(key string, values []string) {
		keyLower := strings.ToLower(key)
		if keyLower == tracer.DefaultBaggageHeader || strings.HasPrefix(keyLower, tracer.DefaultBaggageHeaderPrefix) {
			if out == nil {
				out = make(http.Header)
			}
			out[key] = slices.Clone(values)
		}
	}
	if a.raw != nil {
		for key, values := range a.raw {
			save(key, values)
		}
	} else {
		for _, key := range a.header.Keys() {
			save(key, a.header.Values(key))
		}
	}
	return out
}

func (a *httpAttempt) restore() {
	var replacedBaggage bool
	for key, injected := range a.after {
		var sent []string
		if a.raw != nil {
			sent = a.raw[key]
		} else {
			sent = a.header.Values(key)
		}
		if len(sent) < len(injected) || !slices.Equal(sent[:len(injected)], injected) {
			if strings.EqualFold(key, tracer.DefaultBaggageHeader) {
				replacedBaggage = true
			}
			continue // downstream replacement
		}
		if !slices.Equal(injected, a.before[key]) {
			a.set(key, append(a.before[key], sent[len(injected):]...))
		}
	}
	// Injection can canonicalize "baggage" to "Baggage". Restore a
	// removed spelling only when the injected header was not replaced.
	for key, values := range a.before {
		if _, ok := a.after[key]; ok || a.raw == nil {
			continue
		}
		if _, replaced := a.raw[key]; !replaced && !replacedBaggage {
			a.raw[key] = values
		}
	}
}

func (a *httpAttempt) set(key string, values []string) {
	if a.raw != nil {
		if _, existed := a.before[key]; existed || len(values) > 0 {
			a.raw[key] = values
		} else {
			delete(a.raw, key)
		}
		return
	}
	if len(values) > 0 {
		a.header.Set(key, values[0])
		for _, value := range values[1:] {
			a.header.Add(key, value)
		}
		return
	}
	// transport.Header has no Delete. Prefer a transport's own method
	// and support named header maps without assuming key casing.
	switch h := a.header.(type) {
	case interface{ Del(string) }:
		h.Del(key)
	case interface{ Delete(string) }:
		h.Delete(key)
	default:
		reflect.ValueOf(h).SetMapIndex(reflect.ValueOf(key), reflect.Value{})
	}
}

// Custom response transporters may send a separate RequestHeader carrier.
// Importing the concrete HTTP package here would create an instrumentation cycle.
func isKratosHTTPTransport(tr httpTransporter) bool {
	t := reflect.TypeOf(tr)
	return t.Kind() == reflect.Pointer && t.Elem().PkgPath() == "github.com/go-kratos/kratos/v3/transport/http" &&
		t.Elem().Name() == "Transport"
}

func requestCarrier(req *http.Request) tracer.HTTPHeadersCarrier {
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	return tracer.HTTPHeadersCarrier(req.Header)
}

type grpcCarrier struct {
	transport.Header
	injected metadata.MD
	md       metadata.MD
	saved    []savedBaggage
}

// DatadogStagedHeaders marks the preparatory injection: a unary gRPC
// interceptor can still supply tags before sending the client request.
func (*grpcCarrier) DatadogStagedHeaders() {}

type savedBaggage struct {
	key, injected string
	original      []string
}

func (c *grpcCarrier) restoreBaggage() {
	for _, h := range slices.Backward(c.saved) {
		// Keep downstream replacements and values appended after injection.
		sent := c.Header.Values(h.key)
		if len(sent) == 0 || sent[0] != h.injected {
			continue
		}
		values := append(h.original, sent[1:]...)
		c.Header.Set(h.key, values[0])
		for _, v := range values[1:] {
			c.Header.Add(h.key, v)
		}
	}
}

// Kratos appends its request headers to outgoing metadata. Merge baggage
// from both sources before Set replaces the header and removes the old copy.
func (c *grpcCarrier) CallerBaggage() string {
	const key = tracer.DefaultBaggageHeader
	request := c.Header.Values(key)
	outgoing := c.md.Get(key)
	if len(request) == 0 {
		return strings.Join(outgoing, ",")
	}
	if len(outgoing) == 0 {
		return strings.Join(request, ",")
	}

	// Kratos appends middleware headers last. Only a valid member can
	// override a value from the outgoing metadata.
	keys := make(map[string]struct{})
	for _, field := range request {
		for member := range strings.SplitSeq(field, ",") {
			if k, v, ok := strings.Cut(member, "="); ok && strings.TrimSpace(v) != "" {
				keys[strings.TrimSpace(k)] = struct{}{}
			}
		}
	}
	var merged strings.Builder
	merged.WriteString(strings.Join(request, ","))
	for _, field := range outgoing {
		for member := range strings.SplitSeq(field, ",") {
			k, _, _ := strings.Cut(member, "=")
			if _, replaced := keys[strings.TrimSpace(k)]; !replaced {
				merged.WriteByte(',')
				merged.WriteString(member)
			}
		}
	}
	return merged.String()
}

func (c *grpcCarrier) Set(key, value string) {
	// Opaque W3C baggage keys may contain '%' in their legacy header
	// names. gRPC rejects the entire RPC for an invalid metadata key.
	key = strings.ToLower(key)
	if key == "" {
		return
	}
	for _, ch := range key {
		if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-' || ch == '_' || ch == '.') {
			return
		}
	}
	// Keep the staged values even for custom sampling fields whose names
	// overlap with legacy baggage. The interceptor compares them on refresh.
	if c.injected == nil {
		c.injected = metadata.MD{}
	}
	c.injected.Set(key, value)
	if key == tracer.DefaultBaggageHeader || strings.HasPrefix(key, tracer.DefaultBaggageHeaderPrefix) {
		// Kratos reuses the transport across retries. Header has no Delete,
		// so keep new baggage in the attempt-local metadata when possible.
		original := c.Header.Values(key)
		if len(original) == 0 {
			if c.md == nil {
				c.md = metadata.MD{}
			}
			c.md.Set(key, value)
			return
		}
		c.saved = append(c.saved, savedBaggage{key: key, injected: value, original: slices.Clone(original)})
	}
	c.Header.Set(key, value)
	c.md.Delete(key)
}

func startSpanTags(cfg *config, tr transport.Transporter, spanKind string) map[string]any {
	tags := make(map[string]any, 12)
	resource, operation := resourceName(tr), tr.Operation()
	httpClient := tr.Kind() == transport.KindHTTP && spanKind == ext.SpanKindClient
	if httpClient {
		resource, _, _ = strings.Cut(resource, "?")
		operation, _, _ = strings.Cut(operation, "?")
	}
	tags[ext.ResourceName] = resource
	tags[ext.RPCSystem] = "kratos"

	service, method := splitOperation(operation)
	if service != "" {
		tags[ext.RPCService] = service
	}
	if method != "" {
		tags[ext.RPCMethod] = method
	}

	if tr.Kind() == transport.KindHTTP {
		if httpTr, ok := tr.(httpTransporter); ok && httpTr.Request() != nil {
			req := httpTr.Request()
			spanType := ext.SpanTypeHTTP
			httpURL := httptrace.URLFromClientRequest(req, cfg.queryString)
			if spanKind == ext.SpanKindServer {
				spanType = ext.SpanTypeWeb
				httpURL = httptrace.URLFromRequest(req, cfg.queryString)
			}
			tags[ext.SpanType] = spanType
			tags[ext.HTTPMethod] = req.Method
			tags[ext.HTTPURL] = httpURL
			httptrace.SetHeaderTagsFromRequest(tags, req, cfg.headerTags)
			if spanKind == ext.SpanKindServer {
				tags[ext.HTTPUserAgent] = req.UserAgent()
				appsechttpsec.SetSecurityTestingHeaderTags(tags, req.Header)
				httptrace.SetClientIPTagsFromRequest(tags, req)
				if req.Host != "" {
					tags["http.host"] = req.Host
				}
			} else {
				tags[ext.NetworkDestinationName] = req.URL.Hostname()
				if port, err := strconv.Atoi(req.URL.Port()); err == nil {
					tags[ext.NetworkDestinationPort] = port
				}
			}
			route := httpTr.PathTemplate()
			if httpClient {
				route, _, _ = strings.Cut(route, "?")
			}
			if route != "" {
				tags[ext.HTTPRoute] = route
			}
			if cfg.otelEnabled {
				setOTelHTTPTags(tags, req, route, spanKind, cfg.queryString)
			}
		}
	} else if tr.Kind() == transport.KindGRPC {
		tags[ext.SpanType] = ext.AppTypeRPC
		tags[ext.GRPCFullMethod] = tr.Operation()
		if spanKind == ext.SpanKindClient {
			host, port := endpointHostPort(tr.Endpoint())
			if host != "" {
				tags[ext.PeerHostname] = host
				tags[ext.TargetHost] = host
			}
			if port != "" {
				tags[ext.TargetPort] = port
			}
		}
	}

	return tags
}

func setOTelHTTPTags(tags map[string]any, req *http.Request, route, spanKind string, queryString bool) {
	method, token, original := httptrace.NormalizeHTTPMethod(req.Method)
	tags[ext.HTTPRequestMethod] = method
	if original != "" {
		tags[ext.HTTPRequestMethodOriginal] = original
	}
	delete(tags, ext.HTTPMethod)
	delete(tags, ext.HTTPURL)
	delete(tags, "http.host")
	delete(tags, ext.HTTPUserAgent)
	if spanKind == ext.SpanKindClient {
		tags[ext.ResourceName] = token
		tags[ext.URLFull] = httptrace.URLFullFromClientRequest(req, queryString)
		address, port := httptrace.ServerAddressPortFromClientRequest(req)
		if address != "" {
			tags[ext.ServerAddress] = address
		}
		if port > 0 {
			tags[ext.ServerPort] = port
		}
		delete(tags, ext.NetworkDestinationName)
		delete(tags, ext.NetworkDestinationPort)
		return
	}
	tags[ext.ResourceName] = httptrace.ServerSpanName(req.Method, route)
	scheme := "http"
	if req.TLS != nil {
		scheme = "https"
	}
	tags[ext.URLScheme] = scheme
	if req.URL != nil {
		tags[ext.URLPath] = req.URL.Path
		if fullURL, err := url.Parse(httptrace.URLFromRequest(req, queryString)); err == nil && fullURL.RawQuery != "" {
			tags[ext.URLQuery] = fullURL.RawQuery
		}
	}
	if req.UserAgent() != "" {
		tags[ext.UserAgentOriginal] = req.UserAgent()
	}
	host := req.Host
	if req.URL != nil && req.URL.Host != "" {
		host = req.URL.Host
	}
	authority := &http.Request{URL: &url.URL{Scheme: scheme, Host: host}}
	address, port := httptrace.ServerAddressPortFromClientRequest(authority)
	if address != "" {
		tags[ext.ServerAddress] = address
	}
	if port > 0 && !((port == 80 && scheme == "http") || (port == 443 && scheme == "https")) {
		tags[ext.ServerPort] = port
	}
	if ip, ok := tags[ext.HTTPClientIP]; ok {
		tags[ext.ClientAddress] = ip
	}
	if ip, ok := tags[ext.NetworkClientIP]; ok {
		tags[ext.NetworkPeerAddress] = ip
	}
	delete(tags, ext.HTTPClientIP)
	delete(tags, ext.NetworkClientIP)
}

func startSpanOptions(cfg *config, tags map[string]any) []tracer.StartSpanOption {
	spanOpts := make([]tracer.StartSpanOption, 0, 3)
	spanOpts = append(spanOpts, tracer.WithTags(tags))
	spanOpts = append(spanOpts, tracer.WithStartSpanConfig(cfg.spanConfig))
	if cfg.serviceNameOption != nil {
		spanOpts = append(spanOpts, cfg.serviceNameOption)
	}
	return spanOpts
}

func prepareSpanConfig(cfg *config, spanKind string) {
	staticOpts := []tracer.StartSpanOption{
		tracer.Tag(ext.Component, string(component)),
		tracer.Tag(ext.SpanKind, spanKind),
	}
	if spanKind == ext.SpanKindServer {
		staticOpts = append(staticOpts, tracer.Measured())
	}
	if cfg.serviceNameStatic {
		staticOpts = append(staticOpts, instrumentation.ServiceNameWithSource(cfg.serviceName.String(), cfg.serviceSource))
	} else {
		// The default service can be configured when the tracer starts, after
		// applications have constructed their middleware. Cache the option but
		// keep resolving the value lazily until the tracer is initialized.
		serviceName := cfg.serviceName
		serviceSource := cfg.serviceSource
		cfg.serviceNameOption = func(spanCfg *tracer.StartSpanConfig) {
			spanCfg.Tags[ext.KeyServiceSource] = instrumentation.ServiceOverride{
				Name:   serviceName.String(),
				Source: serviceSource,
			}
		}
	}
	cfg.spanConfig = tracer.NewStartSpanConfig(staticOpts...)
}

func finishSpan(span *tracer.Span, tr transport.Transporter, err error, spanKind string, cfg *config, httpStatus int, call *callState) {
	noDebugStack := cfg.noDebugStack
	if tr.Kind() == transport.KindGRPC {
		// An explicit RPC status takes precedence over its underlying cause.
		st, ok := status.FromError(err)
		if !ok {
			if errors.Is(err, io.EOF) {
				err = nil
			}
			st = status.FromContextError(err)
		}
		code := st.Code()
		span.SetTag("grpc.code", code.String())
		ignore := code == codes.Canceled
		if call != nil && err != nil {
			if policy := call.grpcPolicy.Load(); policy != nil {
				ignore = !policy.check(err, code)
				noDebugStack = noDebugStack || policy.noDebugStack
			}
		}
		if ignore {
			span.Finish()
			return
		}
	}
	if tr.Kind() == transport.KindHTTP && httpStatus > 0 {
		setHTTPStatus(span, httpStatus, cfg)
		if err == nil && cfg.isStatusError(httpStatus) {
			err = kratoserrors.New(httpStatus, "", http.StatusText(httpStatus))
		}
	}
	if err == nil {
		span.Finish()
		return
	}

	kratosErr := kratoserrors.FromError(err)
	markError := true
	hasProtocolStatus := tr.Kind() != transport.KindHTTP || spanKind == ext.SpanKindServer
	if tr.Kind() == transport.KindHTTP {
		// A client-side transport failure has no response status to classify and
		// must remain an error. Kratos HTTP response errors use *kratoserrors.Error.
		if spanKind == ext.SpanKindClient {
			hasProtocolStatus = hasHTTPResponse(err, call, tr)
			if !hasProtocolStatus {
				err = clientTransportError(err, tr)
			}
		}
		if hasProtocolStatus {
			statusCode := int(kratosErr.Code)
			if httpStatus > 0 {
				statusCode = httpStatus
			}
			setHTTPStatus(span, statusCode, cfg)
			markError = cfg.isStatusError(statusCode)
		}
	}
	if hasProtocolStatus {
		span.SetTag("kratos.status_code", kratosErr.Code)
		if kratosErr.Reason != "" {
			span.SetTag("kratos.error_reason", kratosErr.Reason)
		}
	}
	var finishOpts []tracer.FinishOption
	if markError {
		if tr.Kind() == transport.KindHTTP && cfg.otelEnabled && hasProtocolStatus {
			setSpanError(span, err, cfg.noDebugStack)
			code := int(kratosErr.Code)
			if httpStatus > 0 {
				code = httpStatus
			}
			span.SetTag(ext.ErrorType, strconv.Itoa(code))
			span.Finish()
			return
		}
		finishOpts = append(finishOpts, tracer.WithError(err))
		if noDebugStack {
			finishOpts = append(finishOpts, tracer.NoDebugStack())
		}
	}
	span.Finish(finishOpts...)
}

func finishInferredHTTPSpan(span *tracer.Span, err error, cfg *config, responseStatus int) {
	if responseStatus > 0 {
		setHTTPStatus(span, responseStatus, cfg)
		if !cfg.isStatusError(responseStatus) {
			span.Finish()
			return
		}
		err = kratoserrors.New(responseStatus, "", http.StatusText(responseStatus))
	}
	if err == nil {
		span.Finish()
		return
	}
	statusCode := int(kratoserrors.FromError(err).Code)
	setHTTPStatus(span, statusCode, cfg)
	if !cfg.isStatusError(statusCode) {
		span.Finish()
		return
	}
	if cfg.otelEnabled {
		setSpanError(span, err, cfg.noDebugStack)
		span.SetTag(ext.ErrorType, strconv.Itoa(statusCode))
		span.Finish()
		return
	}
	finishOpts := []tracer.FinishOption{tracer.WithError(err)}
	if cfg.noDebugStack {
		finishOpts = append(finishOpts, tracer.NoDebugStack())
	}
	span.Finish(finishOpts...)
}

func setSpanError(span *tracer.Span, err error, noStack bool) {
	key := ext.Error
	if noStack {
		key = ext.ErrorNoStackTrace
	}
	span.SetTag(key, err)
}

func setHTTPStatus(span *tracer.Span, statusCode int, cfg *config) {
	key := ext.HTTPCode
	if cfg.otelEnabled {
		key = ext.HTTPResponseStatusCode
		if cfg.isStatusError(statusCode) {
			span.SetTag(ext.ErrorType, strconv.Itoa(statusCode))
		}
	}
	span.SetTag(key, strconv.Itoa(statusCode))
}

func operationName(_ transport.Transporter, componentType instrumentation.Component) string {
	if componentType == instrumentation.ComponentClient {
		return "kratos.client.request"
	}
	return "kratos.server.request"
}

func splitOperation(operation string) (service, method string) {
	operation = strings.TrimPrefix(operation, "/")
	service, method, _ = strings.Cut(operation, "/")
	return service, method
}

func resourceName(tr transport.Transporter) string {
	if operation := tr.Operation(); operation != "" {
		return operation
	}
	if tr.Kind() == transport.KindHTTP {
		if httpTr, ok := tr.(httpTransporter); ok && httpTr.Request() != nil && httpTr.PathTemplate() != "" {
			return httpTr.Request().Method + " " + httpTr.PathTemplate()
		}
	}
	return "unknown"
}

func endpointHostPort(endpoint string) (host, port string) {
	lowerEndpoint := strings.ToLower(endpoint)
	if strings.HasPrefix(lowerEndpoint, "unix:") || strings.HasPrefix(lowerEndpoint, "unix-abstract:") {
		return "", ""
	}
	target := endpoint
	scheme, _, _ := strings.Cut(lowerEndpoint, ":")
	if strings.Contains(endpoint, "://") || resolver.Get(scheme) != nil {
		parsed, err := url.Parse(endpoint)
		if err != nil {
			return "", ""
		}
		switch {
		case parsed.Opaque != "":
			target = parsed.Opaque
		case parsed.Path != "":
			target = strings.TrimPrefix(parsed.Path, "/")
		default:
			target = parsed.Host
		}
	}
	if target == "" {
		return "", ""
	}
	host, port, err := net.SplitHostPort(target)
	if err == nil {
		return host, port
	}
	return strings.Trim(target, "[]"), ""
}

type headerCarrier struct {
	transport.Header
}

func (c headerCarrier) ForeachKey(handler func(key, val string) error) error {
	for _, key := range c.Keys() {
		for _, value := range c.Values(key) {
			if err := handler(key, value); err != nil {
				return err
			}
		}
	}
	return nil
}
