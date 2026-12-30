// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package wrap

import (
	"io"
	"net/http"
	"strconv"
	"sync/atomic"

	"github.com/DataDog/dd-trace-go/contrib/net/http/v2/internal/config"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
	instrumentationhttptrace "github.com/DataDog/dd-trace-go/v2/instrumentation/httptrace"
)

// semconvRecorder is replaced in tests.
var semconvRecorder = config.Instrumentation.HTTPSemconvRecorder

// clientObservation holds what the OTel HTTP metrics still in development need
// about one client request.
type clientObservation struct {
	recorder      instrumentation.HTTPSemconvRecorder
	method        string
	attrs         instrumentation.HTTPClientAttrs
	contentLength int64
	requestBody   *countingBody // set when contentLength is unknown
}

// observeClientRequest counts req as active and starts counting its body size.
// It modifies req, which must not be shared with the caller.
func observeClientRequest(recorder instrumentation.HTTPSemconvRecorder, req *http.Request) *clientObservation {
	method, _, _ := config.NormalizeClientRequestMethod(req)
	address, port := instrumentationhttptrace.ServerAddressPortFromClientRequest(req)
	o := &clientObservation{
		recorder:      recorder,
		method:        method,
		attrs:         instrumentation.HTTPClientAttrs{Address: address, Port: max(port, 0)},
		contentLength: req.ContentLength,
	}
	// A client request with a body and a zero ContentLength has an unknown size.
	if req.Body != nil && req.Body != http.NoBody && req.ContentLength <= 0 {
		o.contentLength = -1
		o.requestBody = &countingBody{ReadCloser: req.Body}
		req.Body = o.requestBody
	}
	recorder.AddClientActiveRequests(o.attrs, 1)
	return o
}

// finish counts the request as done and sets its body size on span.
func (o *clientObservation) finish(span *tracer.Span) {
	o.recorder.AddClientActiveRequests(o.attrs, -1)
	switch {
	case o.requestBody != nil:
		span.SetTag(ext.HTTPRequestBodySize, o.requestBody.read.Load())
	case o.contentLength >= 0:
		span.SetTag(ext.HTTPRequestBodySize, o.contentLength)
	}
}

// observeResponse records the size of the body of resp once it is consumed.
func (o *clientObservation) observeResponse(resp *http.Response, isStatusError func(int) bool) {
	// A writable body is an upgraded connection, not a response payload.
	if _, upgraded := resp.Body.(io.Writer); upgraded || resp.Body == nil {
		return
	}
	attrs := instrumentation.HTTPClientRequestAttrs{
		Method:     o.method,
		Address:    o.attrs.Address,
		Port:       o.attrs.Port,
		StatusCode: resp.StatusCode,
	}
	if isStatusError(resp.StatusCode) {
		attrs.ErrorType = strconv.Itoa(resp.StatusCode)
	}
	if resp.Body == http.NoBody {
		o.recorder.RecordClientResponseBodySize(attrs, 0)
		return
	}
	resp.Body = &responseBody{countingBody: countingBody{ReadCloser: resp.Body}, recorder: o.recorder, attrs: attrs}
}

type countingBody struct {
	io.ReadCloser
	read atomic.Int64
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.read.Add(int64(n))
	return n, err
}

// responseBody records its size at EOF or on the first Close.
type responseBody struct {
	countingBody
	recorder instrumentation.HTTPSemconvRecorder
	attrs    instrumentation.HTTPClientRequestAttrs
	recorded atomic.Bool
}

func (b *responseBody) Read(p []byte) (int, error) {
	n, err := b.countingBody.Read(p)
	if err == io.EOF {
		b.record()
	}
	return n, err
}

func (b *responseBody) Close() error {
	err := b.countingBody.Close()
	b.record()
	return err
}

func (b *responseBody) record() {
	if b.recorded.CompareAndSwap(false, true) {
		b.recorder.RecordClientResponseBodySize(b.attrs, b.read.Load())
	}
}
