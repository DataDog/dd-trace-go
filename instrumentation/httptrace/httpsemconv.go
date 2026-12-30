// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package httptrace

import (
	"io"
	"net/http"
	"sync/atomic"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/internal/httpsemconv"
)

// countingResponseWriter counts the bytes of a response. It sits below the
// monitored writer, so that requests do not pay for it when nothing is counted.
type countingResponseWriter struct {
	http.ResponseWriter
	written     atomic.Int64
	hijacked    atomic.Bool
	observation serverObservation
}

func (w *countingResponseWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.written.Add(int64(n))
	return n, err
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

// serverObservation holds what the OTel HTTP metrics still in development need
// about one server request.
type serverObservation struct {
	recorder      httpsemconv.Recorder
	attrs         httpsemconv.ServerAttrs
	contentLength int64
	requestBody   *countingBody // set when contentLength is unknown
}

// observeServerRequest counts r as active and starts counting its body sizes.
// It modifies r and w, which must not be shared with the caller yet. The
// observation is kept in w, so that the caller does not have to hold it.
func observeServerRequest(recorder httpsemconv.Recorder, w *responseWriter, r *http.Request) {
	method, _, _ := NormalizeHTTPMethod(r.Method)
	response := &countingResponseWriter{ResponseWriter: w.ResponseWriter}
	o := &response.observation
	o.recorder = recorder
	o.attrs = httpsemconv.ServerAttrs{Method: method, Scheme: serverScheme(r)}
	o.contentLength = r.ContentLength
	w.ResponseWriter = response
	if r.ContentLength < 0 && r.Body != nil {
		o.requestBody = &countingBody{ReadCloser: r.Body}
		r.Body = o.requestBody
	}
	recorder.AddServerActiveRequests(o.attrs, 1)
}

// finishObservation counts the request of w as done, if it is observed, and
// sets its body sizes on span.
func finishObservation(w *responseWriter, span *tracer.Span) {
	response, ok := w.ResponseWriter.(*countingResponseWriter)
	if !ok {
		return
	}
	o := &response.observation
	o.recorder.AddServerActiveRequests(o.attrs, -1)
	switch {
	case o.contentLength >= 0:
		span.SetTag(ext.HTTPRequestBodySize, o.contentLength)
	case o.requestBody != nil:
		span.SetTag(ext.HTTPRequestBodySize, o.requestBody.read.Load())
	}
	if !response.hijacked.Load() {
		span.SetTag(ext.HTTPResponseBodySize, response.written.Load())
	}
}
