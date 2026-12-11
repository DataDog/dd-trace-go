// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024 Datadog, Inc.

package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"sync"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/dyngo"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/emitter/httpsec"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/httptrace"
	"github.com/DataDog/dd-trace-go/v2/internal/appsec/emitter/waf"
)

var _ io.Closer = (*RequestState)(nil)

// RequestState manages the state of a single request through its lifecycle
type RequestState struct {
	Mu          *sync.Mutex
	Context     context.Context
	afterHandle func()

	// HTTP components
	wrappedResponseWriter http.ResponseWriter
	fakeResponseWriter    *fakeResponseWriter

	// Body processing
	requestBuffer  *bodyBuffer
	responseBuffer *bodyBuffer

	// Processing state
	State MessageType
	// responseFinalized guards the once-only response analysis and span finalization.
	responseFinalized bool
	// ackBodyMessagesUntilEndOfStream is resolved per request, since a gateway can only be
	// identified from the request headers. See [RequestHeaders.AckBodyMessagesUntilEndOfStream].
	ackBodyMessagesUntilEndOfStream bool
}

// newRequestState creates a new request state. clientIP carries an identity the
// proxy resolved itself; leaving it invalid defers to the default policy, whose
// final transport fallback is request.RemoteAddr.
func newRequestState(request *http.Request, clientIP netip.Addr, bodyLimit int, framework string, blockingUnavailable, ackBodyMessagesUntilEndOfStream bool, blockMessageFunc func(context.Context, BlockActionOptions) error, options ...tracer.StartSpanOption) (RequestState, bool) {
	if blockingUnavailable {
		request = request.WithContext(waf.ContextWithBlockingUnavailable(request.Context()))
	}

	fakeResponseWriter := newFakeResponseWriter()
	// BeforeHandle can already block on the request headers, which is delivered
	// on the request-headers message being processed right now.
	disarm := fakeResponseWriter.armBlockDelivery(request.Context(), blockMessageFunc)
	wrappedResponseWriter, spanRequest, afterHandle, blocked := httptrace.BeforeHandle(&httptrace.ServeConfig{
		Framework: framework,
		Resource:  resourceName(request),
		SpanOpts:  append(options, tracer.Tag(ext.SpanKind, ext.SpanKindServer)),
		ClientIP:  clientIP,
	}, fakeResponseWriter, request)
	disarm()

	var requestBuffer *bodyBuffer
	if bodyLimit > 0 {
		requestBuffer = newBodyBuffer(bodyLimit)
	}

	var responseBuffer *bodyBuffer
	if bodyLimit > 0 {
		responseBuffer = newBodyBuffer(bodyLimit)
	}

	return RequestState{
		Mu:                              new(sync.Mutex),
		Context:                         spanRequest.Context(),
		afterHandle:                     afterHandle,
		fakeResponseWriter:              fakeResponseWriter,
		wrappedResponseWriter:           wrappedResponseWriter,
		requestBuffer:                   requestBuffer,
		responseBuffer:                  responseBuffer,
		State:                           MessageTypeRequestHeaders,
		ackBodyMessagesUntilEndOfStream: ackBodyMessagesUntilEndOfStream,
	}, blocked
}

// resourceName returns the span resource of a proxied request. Proxies have no matched route, so the
// request path is simplified with the rules of the http.endpoint tag (see [httptrace.HTTPEndpoint]):
// numbers, UUIDs, hexadecimal values and similar identifiers become placeholders instead of creating one
// resource per request. Dot segments are cleaned from the escaped path, so encoded characters such as
// %2F stay inside their segment, as they do in the http.endpoint tag. When resource renaming is disabled,
// the cleaned request path is used as is.
func resourceName(request *http.Request) string {
	endpointRequest := request
	if escapedPath := request.URL.EscapedPath(); escapedPath != "" {
		if cleanPath := cleanEscapedPath(escapedPath); cleanPath != escapedPath {
			if cleanURL, err := url.Parse(cleanPath); err == nil {
				endpointRequest = &http.Request{URL: cleanURL}
			}
		}
	}
	if endpoint, ok := httptrace.HTTPEndpoint("", endpointRequest); ok {
		return request.Method + " " + endpoint
	}
	return request.Method + " " + path.Clean(request.URL.Path)
}

// cleanEscapedPath removes dot segments from an escaped path, including percent-encoded ones such as
// %2E%2E, and keeps the escaping of every other segment.
func cleanEscapedPath(escapedPath string) string {
	if !strings.Contains(escapedPath, "%") {
		return path.Clean(escapedPath)
	}
	segments := strings.Split(escapedPath, "/")
	for i, segment := range segments {
		if !strings.Contains(segment, "%") {
			continue
		}
		if unescaped, err := url.PathUnescape(segment); err == nil && (unescaped == "." || unescaped == "..") {
			segments[i] = unescaped
		}
	}
	return path.Clean(strings.Join(segments, "/"))
}

// PropagationHeaders creates header mutations for trace propagation
func (rs *RequestState) PropagationHeaders() (http.Header, error) {
	span, ok := tracer.SpanFromContext(rs.Context)
	if !ok {
		return nil, errors.New("no span found in context")
	}

	newHeaders := make(http.Header)
	if err := tracer.Inject(span.Context(), tracer.HTTPHeadersCarrier(newHeaders)); err != nil {
		return nil, err
	}

	return newHeaders, nil
}

// armBlockDelivery allows AppSec to deliver a block response on the gateway
// message currently being processed, and returns the matching disarm function.
// Callers must hold rs.Mu, because integrations resolve the target message from
// rs.Context, which is swapped for the duration of each message.
func (rs *RequestState) armBlockDelivery(send func(context.Context, BlockActionOptions) error) func() {
	if rs.fakeResponseWriter == nil {
		return func() {}
	}
	return rs.fakeResponseWriter.armBlockDelivery(rs.Context, send)
}

// BlockAction marks the request as blocked and completes it.
func (rs *RequestState) BlockAction() BlockActionOptions {
	rs.Mu.Lock()
	defer rs.Mu.Unlock()
	return rs.blockActionLocked()
}

func (rs *RequestState) blockActionLocked() BlockActionOptions {
	_ = rs.closeLocked()
	if rs.fakeResponseWriter.status == 0 {
		panic("cannot block request without a status code")
	}

	return BlockActionOptions{
		StatusCode: rs.fakeResponseWriter.status,
		Headers:    rs.fakeResponseWriter.headers,
		Body:       rs.fakeResponseWriter.body,
	}
}

func (rs *RequestState) CloseBeforeResponse() {
	// Allows us to be called multiple times without deadlocking
	if rs.Mu.TryLock() {
		defer rs.Mu.Unlock()
	}

	// We are closing the request context without having seen the response yet, make sure to finalize the span in a way that don't create the response span tags
	// but that still add appsec data if any
	op, ok := dyngo.FindOperation[httpsec.HandlerOperation](rs.Context)
	if ok {
		// There is no in-flight message left to carry a block response, so any
		// action Finish produces here is reported as a failed block.
		op.Finish(httpsec.HandlerOperationRes{})
	}

	// We have to manually finish the span to workaround the default behaviour of gather data from the http.ResponseWriter which would make span inaccurate in this case
	span, ok := rs.Span()
	if ok {
		span.Finish()
	}

	// CloseBeforeResponse deliberately skips deferred response analysis. Mark
	// it finalized so a later Close cannot run afterHandle after metric submission.
	rs.responseFinalized = true
	if rs.State.Ongoing() {
		rs.State = MessageTypeFinished
	}
}

// Close finalizes the request processing.
func (rs *RequestState) Close() error {
	rs.Mu.Lock()
	defer rs.Mu.Unlock()
	return rs.closeLocked()
}

func (rs *RequestState) closeLocked() error {
	rs.finalizeResponse()

	if rs.State.Ongoing() {
		rs.State = MessageTypeFinished
	}

	return nil
}

// finalizeResponse runs deferred response analysis exactly once. The caller must hold rs.Mu.
func (rs *RequestState) finalizeResponse() {
	if rs.responseFinalized {
		return
	}
	rs.afterHandle()
	rs.responseFinalized = true
}

func (rs *RequestState) Span() (*tracer.Span, bool) {
	return tracer.SpanFromContext(rs.Context)
}
