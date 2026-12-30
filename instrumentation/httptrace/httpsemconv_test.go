// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package httptrace

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/internal/httpsemconv"
)

type activeRequest struct {
	attrs httpsemconv.ServerAttrs
	delta int64
}

type fakeRecorder struct {
	httpsemconv.Recorder
	mu     sync.Mutex
	active []activeRequest
}

func (f *fakeRecorder) AddServerActiveRequests(a httpsemconv.ServerAttrs, delta int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.active = append(f.active, activeRequest{a, delta})
}

func (f *fakeRecorder) requests() []activeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.active
}

func handleObserved(handler http.HandlerFunc, w http.ResponseWriter, r *http.Request) {
	rw, rt, afterHandle, handled := BeforeHandle(&ServeConfig{}, w, r)
	defer afterHandle()
	if !handled {
		handler(rw, rt)
	}
}

// serveObserved serves one request with handler behind BeforeHandle and returns
// the finished span.
func serveObserved(t *testing.T, handler http.HandlerFunc, send func(url string)) *mocktracer.Span {
	t.Helper()
	mt := mocktracer.Start()
	defer mt.Stop()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleObserved(handler, w, r)
	}))
	send(srv.URL)
	srv.Close()
	spans := mt.FinishedSpans()
	require.Len(t, spans, 1)
	return spans[0]
}

func post(t *testing.T, url string, body io.Reader) {
	t.Helper()
	res, err := http.Post(url, "text/plain", body)
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, res.Body)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
}

func TestHTTPSemconvServerMetrics(t *testing.T) {
	echoTwice := func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_, _ = w.Write(b)
		_, _ = w.Write(b)
	}

	t.Run("active requests", func(t *testing.T) {
		recorder := &fakeRecorder{}
		defer httpsemconv.Register(recorder)()
		attrs := httpsemconv.ServerAttrs{Method: "POST", Scheme: "http"}

		serveObserved(t, func(http.ResponseWriter, *http.Request) {
			assert.Equal(t, []activeRequest{{attrs, 1}}, recorder.requests())
		}, func(url string) { post(t, url, nil) })

		assert.Equal(t, []activeRequest{{attrs, 1}, {attrs, -1}}, recorder.requests())
	})

	t.Run("active requests with a panic", func(t *testing.T) {
		recorder := &fakeRecorder{}
		defer httpsemconv.Register(recorder)()
		mt := mocktracer.Start()
		defer mt.Stop()

		assert.Panics(t, func() {
			handleObserved(func(http.ResponseWriter, *http.Request) { panic("boom") },
				httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
		})

		attrs := httpsemconv.ServerAttrs{Method: "GET", Scheme: "http"}
		assert.Equal(t, []activeRequest{{attrs, 1}, {attrs, -1}}, recorder.requests())
	})

	for _, tt := range []struct {
		name string
		body func() io.Reader
	}{
		{"content length", func() io.Reader { return strings.NewReader("hello") }},
		// Hiding the Len method makes the client send the body chunked.
		{"chunked", func() io.Reader { return struct{ io.Reader }{strings.NewReader("hello")} }},
	} {
		t.Run("body sizes with "+tt.name, func(t *testing.T) {
			defer httpsemconv.Register(&fakeRecorder{})()
			span := serveObserved(t, echoTwice, func(url string) { post(t, url, tt.body()) })
			assert.Equal(t, float64(5), span.Tag(ext.HTTPRequestBodySize))
			assert.Equal(t, float64(10), span.Tag(ext.HTTPResponseBodySize))
		})
	}

	t.Run("hijacked response has no size", func(t *testing.T) {
		defer httpsemconv.Register(&fakeRecorder{})()
		span := serveObserved(t, func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if !assert.NoError(t, err) {
				return
			}
			_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
			_ = conn.Close()
		}, func(url string) { post(t, url, nil) })
		assert.Nil(t, span.Tag(ext.HTTPResponseBodySize))
	})

	t.Run("disabled", func(t *testing.T) {
		span := serveObserved(t, echoTwice, func(url string) { post(t, url, strings.NewReader("hello")) })
		assert.Nil(t, span.Tag(ext.HTTPRequestBodySize))
		assert.Nil(t, span.Tag(ext.HTTPResponseBodySize))
	})
}
