// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build runtimebench

package httpbench

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DataDog/go-libddwaf/v5"
	"github.com/DataDog/orchestrion/runtime/built"
	"github.com/gin-gonic/gin"
	chi "github.com/go-chi/chi/v5"
	"github.com/gorilla/mux"
	"github.com/julienschmidt/httprouter"
	echo "github.com/labstack/echo/v4"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"

	muxtrace "github.com/DataDog/dd-trace-go/contrib/gorilla/mux/v2"
	httptrace "github.com/DataDog/dd-trace-go/contrib/julienschmidt/httprouter/v2"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"
	"github.com/DataDog/dd-trace-go/v2/internal/otelc"
)

type errListener struct{ net.Listener }

func (errListener) Accept() (net.Conn, error) { return nil, net.ErrClosed }
func (errListener) Close() error              { return nil }

type discardRW struct {
	hdr http.Header
}

func newDiscardRW() *discardRW {
	return &discardRW{hdr: make(http.Header, 4)}
}

func (w *discardRW) Header() http.Header         { return w.hdr }
func (w *discardRW) Write(p []byte) (int, error) { return len(p), nil }
func (w *discardRW) WriteHeader(int)             {}
func (w *discardRW) reset() {
	clear(w.hdr)
}

func startBenchTracer(b *testing.B) {
	b.Helper()
	b.Setenv("DD_INSTRUMENTATION_TELEMETRY_ENABLED", "false")
	b.Setenv("DD_RUNTIME_METRICS_V2_ENABLED", "false")
	if err := tracer.Start(
		tracer.WithTestDefaults(nil),
		tracer.WithLogger(testutils.DiscardLogger()),
		tracer.WithLogStartup(false),
		tracer.WithAppSecEnabled(false),
	); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(tracer.Stop)
}

func newGetRequest(rawURL string) *http.Request {
	u, err := url.Parse(rawURL)
	if err != nil {
		panic(err)
	}
	return &http.Request{
		Method:     http.MethodGet,
		URL:        u,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     make(http.Header),
		Host:       u.Host,
		RemoteAddr: "127.0.0.1:12345",
		RequestURI: u.RequestURI(),
	}
}

func startRawHTTPServer(tb testing.TB) (string, func()) {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	resp := []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: keep-alive\r\n\r\nok")
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				defer conn.Close()
				br := bufio.NewReader(conn)
				for {
					for {
						line, err := br.ReadSlice('\n')
						if err != nil {
							return
						}
						if len(line) <= 2 {
							break
						}
					}
					if _, err := conn.Write(resp); err != nil {
						return
					}
				}
			})
		}
	})
	return "http://" + ln.Addr().String() + "/items/123", func() {
		_ = ln.Close()
		wg.Wait()
	}
}

func setupNetHTTPServer(tb testing.TB) *http.Server {
	tb.Helper()
	m := http.NewServeMux()
	m.HandleFunc("GET /items/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	srv := &http.Server{Handler: m}
	_ = srv.Serve(errListener{})
	return srv
}

func setupFastHTTPServer(tb testing.TB) *fasthttp.Server {
	tb.Helper()
	ln := fasthttputil.NewInmemoryListener()
	srv := &fasthttp.Server{
		Handler: func(ctx *fasthttp.RequestCtx) {
			ctx.SetStatusCode(fasthttp.StatusOK)
			ctx.SetBodyString("ok")
		},
	}
	go func() { _ = srv.Serve(ln) }()
	tb.Cleanup(func() {
		_ = srv.Shutdown()
		_ = ln.Close()
	})
	c, err := ln.Dial()
	if err != nil {
		tb.Fatal(err)
	}
	_, _ = c.Write([]byte("GET /items/123 HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n"))
	_, _ = io.ReadAll(c)
	_ = c.Close()
	return srv
}

func TestVerifyInstrumented(t *testing.T) {
	expectSpans := built.WithOrchestrion || otelc.Enabled() || os.Getenv("TEST_EXPECT_SPANS") == "1"
	mt := mocktracer.Start()
	defer mt.Stop()

	check := func(name string, fn func(t *testing.T)) {
		t.Run(name, func(t *testing.T) {
			mt.Reset()
			fn(t)
			spans := mt.FinishedSpans()
			ops := make([]string, len(spans))
			for i, s := range spans {
				ops[i] = s.OperationName()
			}
			t.Logf("%s: %d spans %v", name, len(spans), ops)
			if expectSpans && len(spans) == 0 {
				t.Fatalf("%s: expected >=1 span, got 0", name)
			}
		})
	}

	check("GorillaMux", func(*testing.T) {
		r := mux.NewRouter()
		r.HandleFunc("/items/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
		r.ServeHTTP(newDiscardRW(), newGetRequest("http://example.com/items/123"))
	})
	check("HTTPRouter", func(*testing.T) {
		r := httprouter.New()
		r.GET("/items/:id", func(w http.ResponseWriter, _ *http.Request, _ httprouter.Params) { w.WriteHeader(200) })
		r.ServeHTTP(newDiscardRW(), newGetRequest("http://example.com/items/123"))
	})
	check("Gin", func(*testing.T) {
		gin.SetMode(gin.ReleaseMode)
		r := gin.New()
		r.GET("/items/:id", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
		r.ServeHTTP(newDiscardRW(), newGetRequest("http://example.com/items/123"))
	})
	check("NetHTTPServer", func(t *testing.T) {
		srv := setupNetHTTPServer(t)
		mt.Reset()
		srv.Handler.ServeHTTP(newDiscardRW(), newGetRequest("http://example.com/items/123"))
	})
	check("NetHTTPClient", func(t *testing.T) {
		u, cleanup := startRawHTTPServer(t)
		defer cleanup()
		cl := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1}}
		defer cl.CloseIdleConnections()
		resp, err := cl.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	})
	check("FastHTTP", func(t *testing.T) {
		srv := setupFastHTTPServer(t)
		mt.Reset()
		var req fasthttp.Request
		req.SetRequestURI("http://example.com/items/123")
		req.Header.SetMethod(fasthttp.MethodGet)
		var ctx fasthttp.RequestCtx
		ctx.Init(&req, nil, nil)
		srv.Handler(&ctx)
	})
	check("FastHTTPServeConn", func(t *testing.T) {
		srv := setupFastHTTPServer(t)
		mt.Reset()
		c := &memConn{}
		c.reset("GET /items/123 HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")
		if err := srv.ServeConn(c); err != nil {
			t.Fatal(err)
		}
	})
	check("ChiV5", func(*testing.T) {
		r := chi.NewRouter()
		r.Get("/items/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
		r.ServeHTTP(newDiscardRW(), newGetRequest("http://example.com/items/123"))
	})
	check("EchoV4", func(*testing.T) {
		e := echo.New()
		e.GET("/items/:id", func(c echo.Context) error { return c.String(200, "ok") })
		e.ServeHTTP(newDiscardRW(), newGetRequest("http://example.com/items/123"))
	})
	check("HTTPRouterExplicitWrap", func(*testing.T) {
		r := httptrace.New()
		r.GET("/items/:id", func(w http.ResponseWriter, _ *http.Request, _ httprouter.Params) { w.WriteHeader(200) })
		r.ServeHTTP(newDiscardRW(), newGetRequest("http://example.com/items/123"))
	})
	check("GorillaMuxExplicitWrap", func(*testing.T) {
		r := muxtrace.NewRouter()
		r.HandleFunc("/items/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
		r.ServeHTTP(newDiscardRW(), newGetRequest("http://example.com/items/123"))
	})
	check("GinBindJSON", func(t *testing.T) {
		gin.SetMode(gin.ReleaseMode)
		r := gin.New()
		type body struct {
			Name string `json:"name"`
		}
		r.POST("/items", func(c *gin.Context) {
			var in body
			if err := c.ShouldBindJSON(&in); err != nil {
				t.Errorf("ShouldBindJSON: %v", err)
			}
			c.Status(http.StatusOK)
		})
		raw := []byte(`{"name":"widget"}`)
		u, _ := url.Parse("http://example.com/items")
		req := &http.Request{
			Method:        http.MethodPost,
			URL:           u,
			Proto:         "HTTP/1.1",
			ProtoMajor:    1,
			ProtoMinor:    1,
			Header:        http.Header{"Content-Type": []string{"application/json"}},
			Host:          u.Host,
			RemoteAddr:    "127.0.0.1:12345",
			ContentLength: int64(len(raw)),
			Body:          io.NopCloser(bytes.NewReader(raw)),
		}
		r.ServeHTTP(newDiscardRW(), req)
	})
	t.Run("AppSecOn", func(t *testing.T) {
		testutils.StartAppSec(t)
		checkAppSec := func(name string, fn func(t *testing.T)) {
			t.Run(name, func(t *testing.T) {
				mt.Reset()
				fn(t)
				spans := mt.FinishedSpans()
				ops := make([]string, len(spans))
				hasAppSec := false
				for i, s := range spans {
					ops[i] = s.OperationName()
					if s.Tag("_dd.appsec.enabled") != nil {
						hasAppSec = true
					}
				}
				t.Logf("%s: %d spans %v appsec=%v", name, len(spans), ops, hasAppSec)
				if expectSpans && len(spans) == 0 {
					t.Fatalf("%s: expected >=1 span, got 0", name)
				}
				if expectSpans && !hasAppSec {
					t.Fatalf("%s: expected _dd.appsec.enabled tag on span", name)
				}
			})
		}
		checkAppSec("GinBindJSONAppSecOn", func(t *testing.T) {
			gin.SetMode(gin.ReleaseMode)
			r := gin.New()
			type body struct {
				Name string `json:"name"`
			}
			r.POST("/items", func(c *gin.Context) {
				var in body
				if err := c.ShouldBindJSON(&in); err != nil {
					t.Errorf("ShouldBindJSON: %v", err)
				}
				c.Status(http.StatusOK)
			})
			raw := []byte(`{"name":"widget"}`)
			u, _ := url.Parse("http://example.com/items")
			req := &http.Request{
				Method:        http.MethodPost,
				URL:           u,
				Proto:         "HTTP/1.1",
				ProtoMajor:    1,
				ProtoMinor:    1,
				Header:        http.Header{"Content-Type": []string{"application/json"}},
				Host:          u.Host,
				RemoteAddr:    "127.0.0.1:12345",
				ContentLength: int64(len(raw)),
				Body:          io.NopCloser(bytes.NewReader(raw)),
			}
			r.ServeHTTP(newDiscardRW(), req)
		})
		checkAppSec("NetHTTPClientAppSecOn", func(t *testing.T) {
			u, cleanup := startRawHTTPServer(t)
			defer cleanup()
			cl := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1}}
			defer cl.CloseIdleConnections()
			m := http.NewServeMux()
			m.HandleFunc("/call", func(w http.ResponseWriter, r *http.Request) {
				req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, u, nil)
				if err != nil {
					t.Errorf("NewRequestWithContext: %v", err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				resp, err := cl.Do(req)
				if err != nil {
					t.Errorf("cl.Do: %v", err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				w.WriteHeader(http.StatusOK)
			})
			srv := &http.Server{Handler: m}
			_ = srv.Serve(errListener{})
			mt.Reset()
			srv.Handler.ServeHTTP(newDiscardRW(), newGetRequest("http://example.com/call"))
		})
	})
}

func BenchmarkGorillaMux(b *testing.B) {
	startBenchTracer(b)
	r := mux.NewRouter()
	r.HandleFunc("/items/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	rw := newDiscardRW()
	req := newGetRequest("http://example.com/items/123")
	r.ServeHTTP(rw, req)
	b.ReportAllocs()
	for b.Loop() {
		rw.reset()
		r.ServeHTTP(rw, req)
	}
}

func BenchmarkHTTPRouter(b *testing.B) {
	startBenchTracer(b)
	r := httprouter.New()
	r.GET("/items/:id", func(w http.ResponseWriter, _ *http.Request, _ httprouter.Params) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	rw := newDiscardRW()
	req := newGetRequest("http://example.com/items/123")
	r.ServeHTTP(rw, req)
	b.ReportAllocs()
	for b.Loop() {
		rw.reset()
		r.ServeHTTP(rw, req)
	}
}

func BenchmarkGinString(b *testing.B) {
	startBenchTracer(b)
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.GET("/items/:id", func(c *gin.Context) {
		c.String(http.StatusOK, "ok")
	})
	rw := newDiscardRW()
	req := newGetRequest("http://example.com/items/123")
	r.ServeHTTP(rw, req)
	b.ReportAllocs()
	for b.Loop() {
		rw.reset()
		r.ServeHTTP(rw, req)
	}
}

func BenchmarkGinJSON(b *testing.B) {
	startBenchTracer(b)
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	type payload struct {
		ID string `json:"id"`
	}
	p := payload{ID: "123"}
	r.GET("/items/:id", func(c *gin.Context) {
		c.JSON(http.StatusOK, p)
	})
	rw := newDiscardRW()
	req := newGetRequest("http://example.com/items/123")
	r.ServeHTTP(rw, req)
	b.ReportAllocs()
	for b.Loop() {
		rw.reset()
		r.ServeHTTP(rw, req)
	}
}

func BenchmarkGinBindJSON(b *testing.B) {
	startBenchTracer(b)
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	type body struct {
		Name string `json:"name"`
	}
	r.POST("/items", func(c *gin.Context) {
		var in body
		if err := c.ShouldBindJSON(&in); err != nil {
			b.Fatal(err)
		}
		c.Status(http.StatusOK)
	})
	rw := newDiscardRW()
	raw := []byte(`{"name":"widget"}`)
	var reader bytes.Reader
	u, _ := url.Parse("http://example.com/items")
	req := &http.Request{
		Method:        http.MethodPost,
		URL:           u,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		Host:          u.Host,
		RemoteAddr:    "127.0.0.1:12345",
		ContentLength: int64(len(raw)),
		Body:          io.NopCloser(&reader),
	}
	reader.Reset(raw)
	r.ServeHTTP(rw, req)
	b.ReportAllocs()
	for b.Loop() {
		rw.reset()
		reader.Reset(raw)
		r.ServeHTTP(rw, req)
	}
}

func BenchmarkNetHTTPServer(b *testing.B) {
	startBenchTracer(b)
	srv := setupNetHTTPServer(b)
	rw := newDiscardRW()
	req := newGetRequest("http://example.com/items/123")
	srv.Handler.ServeHTTP(rw, req)
	b.ReportAllocs()
	for b.Loop() {
		rw.reset()
		srv.Handler.ServeHTTP(rw, req)
	}
}

func BenchmarkNetHTTPClient(b *testing.B) {
	startBenchTracer(b)
	u, cleanup := startRawHTTPServer(b)
	defer cleanup()
	tr := &http.Transport{MaxIdleConnsPerHost: 1}
	cl := &http.Client{Transport: tr}
	defer cl.CloseIdleConnections()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, u, nil)
	if err != nil {
		b.Fatal(err)
	}
	resp, err := cl.Do(req)
	if err != nil {
		b.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	b.ReportAllocs()
	for b.Loop() {
		resp, err := cl.Do(req)
		if err != nil {
			b.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
}

func BenchmarkFastHTTPHandler(b *testing.B) {
	startBenchTracer(b)
	srv := setupFastHTTPServer(b)
	var req fasthttp.Request
	req.SetRequestURI("http://example.com/items/123")
	req.Header.SetMethod(fasthttp.MethodGet)
	var ctx fasthttp.RequestCtx
	ctx.Init(&req, nil, nil)
	srv.Handler(&ctx)
	b.ReportAllocs()
	for b.Loop() {
		ctx.ResetUserValues()
		ctx.Response.Reset()
		srv.Handler(&ctx)
	}
}

func BenchmarkFastHTTPServeConn(b *testing.B) {
	startBenchTracer(b)
	srv := setupFastHTTPServer(b)
	rawReq := "GET /items/123 HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n"
	c := &memConn{}
	c.reset(rawReq)
	if err := srv.ServeConn(c); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		c.reset(rawReq)
		if err := srv.ServeConn(c); err != nil {
			b.Fatal(err)
		}
	}
}

var (
	memLocalAddr  = &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 80}
	memRemoteAddr = &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}
)

type memConn struct {
	r strings.Reader
}

func (c *memConn) reset(s string)                  { c.r.Reset(s) }
func (c *memConn) Read(p []byte) (int, error)      { return c.r.Read(p) }
func (c *memConn) Write(p []byte) (int, error)     { return len(p), nil }
func (c *memConn) Close() error                    { return nil }
func (c *memConn) LocalAddr() net.Addr             { return memLocalAddr }
func (c *memConn) RemoteAddr() net.Addr            { return memRemoteAddr }
func (c *memConn) SetDeadline(time.Time) error     { return nil }
func (c *memConn) SetReadDeadline(time.Time) error { return nil }
func (c *memConn) SetWriteDeadline(time.Time) error {
	return nil
}

func BenchmarkChiV5Control(b *testing.B) {
	startBenchTracer(b)
	r := chi.NewRouter()
	r.Get("/items/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	rw := newDiscardRW()
	req := newGetRequest("http://example.com/items/123")
	r.ServeHTTP(rw, req)
	b.ReportAllocs()
	for b.Loop() {
		rw.reset()
		r.ServeHTTP(rw, req)
	}
}

func BenchmarkEchoV4Control(b *testing.B) {
	startBenchTracer(b)
	e := echo.New()
	e.GET("/items/:id", func(c echo.Context) error {
		return c.String(http.StatusOK, "ok")
	})
	rw := newDiscardRW()
	req := newGetRequest("http://example.com/items/123")
	e.ServeHTTP(rw, req)
	b.ReportAllocs()
	for b.Loop() {
		rw.reset()
		e.ServeHTTP(rw, req)
	}
}

func BenchmarkHTTPRouterExplicitWrap(b *testing.B) {
	if built.WithOrchestrion {
		b.Skip("orchestrion double-traces contrib-wrapped routers")
	}
	startBenchTracer(b)
	r := httptrace.New()
	r.GET("/items/:id", func(w http.ResponseWriter, _ *http.Request, _ httprouter.Params) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	rw := newDiscardRW()
	req := newGetRequest("http://example.com/items/123")
	r.ServeHTTP(rw, req)
	b.ReportAllocs()
	for b.Loop() {
		rw.reset()
		r.ServeHTTP(rw, req)
	}
}

func BenchmarkGorillaMuxExplicitWrap(b *testing.B) {
	if built.WithOrchestrion {
		b.Skip("orchestrion double-traces contrib-wrapped routers")
	}
	startBenchTracer(b)
	r := muxtrace.NewRouter()
	r.HandleFunc("/items/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	rw := newDiscardRW()
	req := newGetRequest("http://example.com/items/123")
	r.ServeHTTP(rw, req)
	b.ReportAllocs()
	for b.Loop() {
		rw.reset()
		r.ServeHTTP(rw, req)
	}
}

func startAppSecBenchTracer(b *testing.B) {
	b.Helper()
	if ok, err := libddwaf.Usable(); !ok {
		b.Skip("WAF is not available:", err)
	}
	b.Setenv("DD_INSTRUMENTATION_TELEMETRY_ENABLED", "false")
	b.Setenv("DD_RUNTIME_METRICS_V2_ENABLED", "false")
	if err := tracer.Start(
		tracer.WithTestDefaults(nil),
		tracer.WithLogger(testutils.DiscardLogger()),
		tracer.WithLogStartup(false),
		tracer.WithAppSecEnabled(true),
	); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(tracer.Stop)
}

func BenchmarkGinJSONAppSecOn(b *testing.B) {
	startAppSecBenchTracer(b)
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	type payload struct {
		ID string `json:"id"`
	}
	p := payload{ID: "123"}
	r.GET("/items/:id", func(c *gin.Context) {
		c.JSON(http.StatusOK, p)
	})
	rw := newDiscardRW()
	req := newGetRequest("http://example.com/items/123")
	r.ServeHTTP(rw, req)
	b.ReportAllocs()
	for b.Loop() {
		rw.reset()
		r.ServeHTTP(rw, req)
	}
}

func BenchmarkGinBindJSONAppSecOn(b *testing.B) {
	startAppSecBenchTracer(b)
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	type body struct {
		Name string `json:"name"`
	}
	r.POST("/items", func(c *gin.Context) {
		var in body
		if err := c.ShouldBindJSON(&in); err != nil {
			b.Fatal(err)
		}
		c.Status(http.StatusOK)
	})
	rw := newDiscardRW()
	raw := []byte(`{"name":"widget"}`)
	var reader bytes.Reader
	u, _ := url.Parse("http://example.com/items")
	req := &http.Request{
		Method:        http.MethodPost,
		URL:           u,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		Host:          u.Host,
		RemoteAddr:    "127.0.0.1:12345",
		ContentLength: int64(len(raw)),
		Body:          io.NopCloser(&reader),
	}
	reader.Reset(raw)
	r.ServeHTTP(rw, req)
	b.ReportAllocs()
	for b.Loop() {
		rw.reset()
		reader.Reset(raw)
		r.ServeHTTP(rw, req)
	}
}

func BenchmarkNetHTTPClientAppSecOn(b *testing.B) {
	startAppSecBenchTracer(b)
	u, cleanup := startRawHTTPServer(b)
	defer cleanup()
	tr := &http.Transport{MaxIdleConnsPerHost: 1}
	cl := &http.Client{Transport: tr}
	defer cl.CloseIdleConnections()

	baseReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, u, nil)
	if err != nil {
		b.Fatal(err)
	}
	m := http.NewServeMux()
	m.HandleFunc("/call", func(w http.ResponseWriter, r *http.Request) {
		resp, err := cl.Do(baseReq.WithContext(r.Context()))
		if err != nil {
			b.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		w.WriteHeader(http.StatusOK)
	})
	srv := &http.Server{Handler: m}
	_ = srv.Serve(errListener{})

	rw := newDiscardRW()
	serverReq := newGetRequest("http://example.com/call")
	srv.Handler.ServeHTTP(rw, serverReq)

	b.ReportAllocs()
	for b.Loop() {
		rw.reset()
		srv.Handler.ServeHTTP(rw, serverReq)
	}
}
