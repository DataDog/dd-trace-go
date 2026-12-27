// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package kratos

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/transport"
	kratoshttp "github.com/go-kratos/kratos/v3/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/httptrace"
)

func TestHTTPClientQueryPrivacyAndNilHeader(t *testing.T) {
	for _, otel := range []bool{false, true} {
		t.Run(strconv.FormatBool(otel), func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			req := httptest.NewRequest(http.MethodGet, "http://example.com/items?token=secret", nil)
			req.Header = nil
			tr := &testTransport{kind: transport.KindHTTP, operation: "/items?token=secret", pathTemplate: "/items?token=secret", header: testHeader(nil), request: req}
			cfg := new(config)
			clientDefaults(cfg)
			cfg.otelEnabled = otel
			cfg.queryString = false
			tags := startSpanTags(cfg, tr, ext.SpanKindClient)
			for key, value := range tags {
				assert.NotContains(t, fmt.Sprint(value), "secret", key)
			}
			handler := Client()(func(context.Context, any) (any, error) { return nil, nil })
			for range 2 {
				_, err := handler(transport.NewClientContext(context.Background(), tr), nil)
				require.NoError(t, err)
				assert.NotEmpty(t, req.Header)
			}
		})
	}
}

type readerOnly struct{ io.Reader }

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

type dataAndErrorReader struct{}

func (dataAndErrorReader) Read(p []byte) (int, error) {
	return copy(p, "too long"), http.ErrContentLength
}

type bufferedWriter struct {
	*httptest.ResponseRecorder
	source io.Reader
}

func (*bufferedWriter) Flush() {}

func (w *bufferedWriter) ReadFrom(r io.Reader) (int64, error) {
	w.source = r
	return io.Copy(w.ResponseRecorder, r)
}

func TestHTTPResponseFilterPreservesReader(t *testing.T) {
	for _, committed := range []bool{false, true} {
		w := &bufferedWriter{ResponseRecorder: httptest.NewRecorder()}
		src := io.LimitReader(strings.NewReader("file"), 4)
		HTTPServerFilter(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set("Content-Length", "4")
			if committed {
				rw.WriteHeader(http.StatusOK)
			}
			_, err := io.Copy(rw, src)
			assert.NoError(t, err)
		})).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		require.Same(t, src, w.source)
	}
}

func TestHTTPResponseFilterFileReader(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "file")
	require.NoError(t, err)
	defer f.Close()
	_, err = f.WriteString("file")
	require.NoError(t, err)
	_, err = f.Seek(0, io.SeekStart)
	require.NoError(t, err)
	w := &bufferedWriter{ResponseRecorder: httptest.NewRecorder()}
	HTTPServerFilter(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Length", "4")
		_, err := io.Copy(rw, f)
		assert.NoError(t, err)
	})).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	require.Implements(t, (*syscall.Conn)(nil), w.source)
	assert.Equal(t, "file", w.Body.String())
}

func TestHTTPResponseFilterMonitoredFlush(t *testing.T) {
	t.Setenv("DD_APPSEC_ENABLED", "false")
	for _, buffered := range []bool{false, true} {
		t.Run(strconv.FormatBool(buffered), func(t *testing.T) {
			rec := httptest.NewRecorder()
			var w http.ResponseWriter = rec
			if buffered {
				w = &bufferedWriter{ResponseRecorder: rec}
			}
			w, req, after, handled := httptrace.BeforeHandle(nil, w, httptest.NewRequest(http.MethodGet, "/", nil))
			require.False(t, handled)
			defer after()
			var got int
			HTTPServerFilter(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				r.Context().Value(httpResponseKey{}).(*httpResponseState).register(func(code int) { got = code })
				rw.(http.Flusher).Flush()
				rw.WriteHeader(http.StatusInternalServerError)
			})).ServeHTTP(w, req)
			assert.Equal(t, rec.Code, got)
		})
	}
}

func TestHTTPResponseFilterMonitoredEarlyHints(t *testing.T) {
	t.Setenv("DD_APPSEC_ENABLED", "false")
	observed := make(chan int, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w, r, after, handled := httptrace.BeforeHandle(nil, w, r)
		if handled {
			observed <- 0
			return
		}
		defer after()
		HTTPServerFilter(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
			req.Context().Value(httpResponseKey{}).(*httpResponseState).register(func(code int) { observed <- code })
			rw.WriteHeader(http.StatusEarlyHints)
			rw.(http.Flusher).Flush()
			rw.WriteHeader(http.StatusInternalServerError)
		})).ServeHTTP(w, r)
	}))
	defer srv.Close()
	resp, err := srv.Client().Get(srv.URL)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, resp.StatusCode, <-observed)
}

func TestHTTPResponseFilterBufferedFlush(t *testing.T) {
	w := &bufferedWriter{ResponseRecorder: httptest.NewRecorder()}
	var got int
	HTTPServerFilter(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		r.Context().Value(httpResponseKey{}).(*httpResponseState).register(func(code int) { got = code })
		rw.(http.Flusher).Flush()
		rw.WriteHeader(http.StatusInternalServerError)
	})).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	require.Equal(t, http.StatusInternalServerError, w.Code)
	require.Equal(t, w.Code, got)
}

func TestOTelNoDebugStackRealTracer(t *testing.T) {
	tracer.Start(tracer.WithAgentAddr("127.0.0.1:0"))
	defer tracer.Stop()
	for _, inferred := range []bool{false, true} {
		for _, noStack := range []bool{false, true} {
			span := tracer.StartSpan("stack-regression")
			cfg := new(config)
			serverDefaults(cfg)
			cfg.otelEnabled, cfg.noDebugStack = true, noStack
			if inferred {
				finishInferredHTTPSpan(span, errors.New("failed"), cfg, 500)
			} else {
				finishSpan(span, &testTransport{kind: transport.KindHTTP}, errors.New("failed"), ext.SpanKindServer, cfg, 500, nil)
			}
			tags := span.AsMap()
			if noStack {
				assert.Empty(t, tags["error.stack"])
				assert.Empty(t, tags["error.handling_stack"])
			} else {
				assert.NotEmpty(t, tags["error.handling_stack"])
			}
		}
	}
}

func TestHTTPResponseFilterEmptyReadFrom(t *testing.T) {
	for _, source := range []struct {
		name   string
		reader io.Reader
	}{
		{"empty", strings.NewReader("")},
		{"source_content_length_error", failingReader{http.ErrContentLength}},
	} {
		t.Run(source.name, func(t *testing.T) {
			observed := make(chan int, 1)
			srv := httptest.NewServer(HTTPServerFilter(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r.Context().Value(httpResponseKey{}).(*httpResponseState).register(func(code int) { observed <- code })
				_, _ = io.Copy(w, readerOnly{source.reader})
				w.WriteHeader(http.StatusInternalServerError)
			})))
			defer srv.Close()
			resp, err := http.Get(srv.URL)
			require.NoError(t, err)
			_, err = io.Copy(io.Discard, resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
			assert.Equal(t, resp.StatusCode, <-observed)
		})
	}
}

func TestHTTPResponseFilterReadFromContentLengthError(t *testing.T) {
	for _, src := range []io.Reader{readerOnly{strings.NewReader("too long")}, dataAndErrorReader{}, io.LimitReader(dataAndErrorReader{}, 8)} {
		t.Run(fmt.Sprintf("%T", src), func(t *testing.T) {
			observed := make(chan int, 1)
			writeErrors := make(chan error, 1)
			srv := httptest.NewServer(HTTPServerFilter(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r.Context().Value(httpResponseKey{}).(*httpResponseState).register(func(code int) { observed <- code })
				w.Header().Set("Content-Length", "0")
				_, err := io.Copy(w, src)
				writeErrors <- err
				w.WriteHeader(http.StatusInternalServerError)
			})))
			defer srv.Close()
			resp, err := http.Get(srv.URL)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.ErrorIs(t, <-writeErrors, http.ErrContentLength)
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, resp.StatusCode, <-observed)
		})
	}
}

func TestHTTPFinalResponseStatus(t *testing.T) {
	for _, otel := range []bool{false, true} {
		t.Run("otel="+strconv.FormatBool(otel), func(t *testing.T) {
			t.Cleanup(func() { tracer.Start(tracer.WithAgentAddr("127.0.0.1:0")); tracer.Stop() })
			t.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", strconv.FormatBool(otel))
			tracer.Start(tracer.WithAgentAddr("127.0.0.1:0"))
			defer tracer.Stop()
			for _, code := range []int{200, 201, 204, 500} {
				for _, filtered := range []bool{false, true} {
					t.Run(strconv.Itoa(code)+"/filter="+strconv.FormatBool(filtered), func(t *testing.T) {
						mt := mocktracer.Start()
						defer mt.Stop()
						opts := []kratoshttp.ServerOption{kratoshttp.Middleware(Server())}
						if filtered {
							opts = append(opts, kratoshttp.Filter(HTTPServerFilter))
						}
						srv := kratoshttp.NewServer(opts...)
						srv.Route("/").GET("/status", func(ctx kratoshttp.Context) error {
							_, err := ctx.Middleware(func(context.Context, any) (any, error) { return nil, nil })(ctx, nil)
							if err != nil {
								return err
							}
							if filtered {
								assert.Empty(t, mt.FinishedSpans(), "response has not been written yet")
							}
							return ctx.String(code, "")
						})
						rw := httptest.NewRecorder()
						srv.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, "/status", nil))
						require.Equal(t, code, rw.Code)
						span := findSpan(t, mt, "kratos.server.request", ext.SpanKindServer)
						tag := ext.HTTPCode
						if otel {
							tag = ext.HTTPResponseStatusCode
						}
						if filtered {
							assert.Equal(t, strconv.Itoa(code), span.Tag(tag))
							if code == 500 {
								assert.NotNil(t, span.Tag(ext.ErrorMsg))
							}
						} else {
							assert.Nil(t, span.Tag(tag), "unknown status must not be guessed")
						}
					})
				}
			}
		})
	}
}

func TestHTTPResponseFilterWriter(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(http.ResponseWriter)
		want  int
	}{
		{name: "implicit", write: func(http.ResponseWriter) {}, want: 200},
		{name: "body", write: func(w http.ResponseWriter) { _, _ = w.Write([]byte("ok")) }, want: 200},
		{name: "informational", write: func(w http.ResponseWriter) { w.WriteHeader(103); w.WriteHeader(201) }, want: 201},
		{name: "first_final_wins", write: func(w http.ResponseWriter) { w.WriteHeader(204); w.WriteHeader(500) }, want: 204},
		{name: "flush", write: func(w http.ResponseWriter) { w.(http.Flusher).Flush(); w.WriteHeader(204) }, want: 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got int
			var flusher, hijacker bool
			h := HTTPServerFilter(HTTPServerFilter(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, flusher = w.(http.Flusher)
				_, hijacker = w.(http.Hijacker)
				r.Context().Value(httpResponseKey{}).(*httpResponseState).register(func(code int) { got = code })
				tc.write(w)
			})))
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
			require.True(t, flusher)
			require.False(t, hijacker)
			assert.Equal(t, tc.want, got)
		})
	}
}

func panicInKratosHandler(v any) { panic(v) }

func TestHTTPServerPanic(t *testing.T) {
	for _, tc := range []struct {
		name            string
		filter, noStack bool
		value           any
	}{
		{"filtered", true, false, errors.New("private handler error")},
		{"unfiltered", false, false, "private handler string"},
		{"no stack", true, true, "private handler string"},
		{"abort", true, false, http.ErrAbortHandler},
		{"legacy nil", true, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.value == nil {
				t.Setenv("GODEBUG", "panicnil=1")
			}
			mt := mocktracer.Start()
			defer mt.Stop()
			var opts []Option
			if tc.noStack {
				opts = append(opts, NoDebugStack())
			}
			srvOpts := []kratoshttp.ServerOption{kratoshttp.Middleware(Server(opts...))}
			if tc.filter {
				srvOpts = append(srvOpts, kratoshttp.Filter(HTTPServerFilter))
			}
			srv := kratoshttp.NewServer(srvOpts...)
			srv.Route("/").GET("/panic", func(ctx kratoshttp.Context) error {
				_, err := ctx.Middleware(func(ctx context.Context, _ any) (any, error) {
					if tc.noStack {
						span, ok := tracer.SpanFromContext(ctx)
						require.True(t, ok)
						span.SetTag(ext.ErrorStack, "previous error")
						span.SetTag(ext.ErrorHandlingStack, "previous handler")
					}
					panicInKratosHandler(tc.value)
					return nil, nil
				})(ctx, nil)
				return err
			})
			require.PanicsWithValue(t, tc.value, func() {
				srv.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/panic", nil))
			})
			require.Len(t, mt.FinishedSpans(), 1)
			span := findSpan(t, mt, "kratos.server.request", ext.SpanKindServer)
			assert.Nil(t, span.Tag(ext.HTTPCode))
			if tc.value == http.ErrAbortHandler {
				assert.Nil(t, span.Tag(ext.ErrorMsg))
				return
			}
			if tc.value == nil {
				assert.Equal(t, "*runtime.PanicNilError", span.Tag(ext.ErrorType))
				assert.Contains(t, span.Tag(ext.ErrorStack), "panicInKratosHandler")
				assert.Contains(t, span.Tag(ext.ErrorHandlingStack), "panicInKratosHandler")
				return
			}
			assert.Equal(t, "handler panicked", span.Tag(ext.ErrorMsg))
			assert.Equal(t, fmt.Sprintf("%T", tc.value), span.Tag(ext.ErrorType))
			if tc.noStack {
				assert.Empty(t, span.Tag(ext.ErrorStack))
				assert.Empty(t, span.Tag(ext.ErrorHandlingStack))
			} else {
				assert.Contains(t, span.Tag(ext.ErrorStack), "panicInKratosHandler")
			}
		})
	}
}

func TestHTTPServerPanicTracerRestart(t *testing.T) {
	for _, tc := range []struct {
		name                              string
		proxyStack, requestStack, noStack bool
	}{
		{"disable after proxy", true, false, false},
		{"enable after proxy", false, true, false},
		{"middleware override", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := func(enabled bool) {
				t.Helper()
				require.NoError(t, tracer.Start(tracer.WithAgentAddr("127.0.0.1:0"), tracer.WithDebugStack(enabled)))
			}
			start(tc.proxyStack)
			defer tracer.Stop()
			proxy := tracer.StartSpan("proxy")
			defer proxy.Finish()
			start(tc.requestStack)
			request := tracer.StartSpan("request", tracer.ChildOf(proxy.Context()))
			defer request.Finish()

			cfg := config{noDebugStack: tc.noStack}
			var record func(*tracer.Span)
			func() {
				defer func() { record = cfg.captureHTTPPanic(recover(), request, proxy) }()
				panicInKratosHandler("boom")
			}()
			require.NotNil(t, record)
			check := func(span *tracer.Span, wantStack bool) {
				t.Helper()
				record(span)
				tags := span.AsMap()
				assert.Equal(t, "handler panicked", tags[ext.ErrorMsg])
				for _, key := range []string{ext.ErrorStack, ext.ErrorHandlingStack} {
					if wantStack {
						assert.Contains(t, tags[key], "panicInKratosHandler")
					} else {
						assert.NotContains(t, tags, key)
					}
				}
			}
			check(proxy, tc.proxyStack && !tc.noStack)
			check(request, tc.requestStack && !tc.noStack)
		})
	}
}

func TestHTTPServerPanicStatus(t *testing.T) {
	t.Cleanup(httptrace.ResetCfg)
	t.Setenv("DD_TRACE_INFERRED_PROXY_SERVICES_ENABLED", "true")
	httptrace.ResetCfg()
	for _, committed := range []bool{false, true} {
		t.Run("committed="+strconv.FormatBool(committed), func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			h := HTTPServerFilter(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer func() {
					assert.Equal(t, "boom", recover())
					if !committed {
						w.WriteHeader(http.StatusInternalServerError)
					}
				}()
				tr := &testTransport{kind: transport.KindHTTP, header: testHeader{}, request: r}
				ctx := transport.NewServerContext(r.Context(), tr)
				_, _ = Server()(func(context.Context, any) (any, error) {
					if committed {
						w.WriteHeader(http.StatusServiceUnavailable)
					}
					panicInKratosHandler("boom")
					return nil, nil
				})(ctx, nil)
			}))
			req := httptest.NewRequest(http.MethodGet, "/panic", nil)
			req.Header.Set(httptrace.ProxyHeaderSystem, "aws-apigateway")
			req.Header.Set(httptrace.ProxyHeaderStartTimeMs, strconv.FormatInt(time.Now().Add(-time.Second).UnixMilli(), 10))
			req.Header.Set(httptrace.ProxyHeaderPath, "/panic")
			req.Header.Set(httptrace.ProxyHeaderHTTPMethod, http.MethodGet)
			req.Header.Set(httptrace.ProxyHeaderDomain, "api.example.com")
			req.Header.Set(httptrace.ProxyHeaderStage, "prod")
			rw := httptest.NewRecorder()
			h.ServeHTTP(rw, req)
			if committed {
				require.Equal(t, http.StatusServiceUnavailable, rw.Code)
			} else {
				require.Equal(t, http.StatusInternalServerError, rw.Code)
			}
			require.Len(t, mt.FinishedSpans(), 2)
			for _, span := range mt.FinishedSpans() {
				assert.Equal(t, strconv.Itoa(rw.Code), span.Tag(ext.HTTPCode))
				assert.Equal(t, "handler panicked", span.Tag(ext.ErrorMsg))
				assert.Equal(t, "string", span.Tag(ext.ErrorType))
				assert.Contains(t, span.Tag(ext.ErrorStack), "panicInKratosHandler")
			}
		})
	}
}

func TestHTTPServerGoexit(t *testing.T) {
	t.Setenv("GODEBUG", "panicnil=1")
	mt := mocktracer.Start()
	defer mt.Stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		ctx := transport.NewServerContext(context.Background(), &testTransport{kind: transport.KindHTTP, header: testHeader{}})
		_, _ = Server()(func(context.Context, any) (any, error) {
			runtime.Goexit()
			return nil, nil
		})(ctx, nil)
	}()
	<-done
	require.Len(t, mt.FinishedSpans(), 1)
	assert.Nil(t, mt.FinishedSpans()[0].Tag(ext.ErrorMsg))
}

func TestHTTPResponseFilterPanic(t *testing.T) {
	got := -1
	h := HTTPServerFilter(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		r.Context().Value(httpResponseKey{}).(*httpResponseState).register(func(code int) { got = code })
		panic("handler panic")
	}))
	require.Panics(t, func() { h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil)) })
	assert.Zero(t, got, "finish pending spans without fabricating a successful status")
}
