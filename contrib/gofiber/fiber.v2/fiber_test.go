// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package fiber

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"

	"github.com/gofiber/fiber/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChildSpan(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	router := fiber.New()
	router.Use(Middleware(WithService("foobar")))
	router.Get("/user/:id", func(c *fiber.Ctx) error {
		return c.SendString(c.Params("id"))
	})

	r := httptest.NewRequest("GET", "/user/123", nil)
	resp, err := router.Test(r)
	assert.Equal(nil, err)
	defer resp.Body.Close()

	finishedSpans := mt.FinishedSpans()

	assert.Equal(1, len(finishedSpans))
	assert.Equal(resp.StatusCode, 200)
}

func TestTrace200(t *testing.T) {
	assertDoRequest := func(assert *assert.Assertions, mt mocktracer.Tracer, router *fiber.App) {
		r := httptest.NewRequest("GET", "/user/123", nil)

		// do and verify the request
		resp, err := router.Test(r)
		assert.Equal(nil, err)
		defer resp.Body.Close()
		assert.Equal(resp.StatusCode, 200)

		// verify traces look good
		spans := mt.FinishedSpans()
		assert.Len(spans, 1)
		if len(spans) < 1 {
			t.Fatalf("no spans")
		}
		span := spans[0]
		assert.Equal("http.request", span.OperationName())
		assert.Equal(ext.SpanTypeWeb, span.Tag(ext.SpanType))
		assert.Equal("foobar", span.Tag(ext.ServiceName))
		assert.Equal("GET /user/:id", span.Tag(ext.ResourceName))
		assert.Equal("200", span.Tag(ext.HTTPCode))
		assert.Equal("GET", span.Tag(ext.HTTPMethod))
		assert.Equal("/user/123", span.Tag(ext.HTTPURL))
		assert.Equal(ext.SpanKindServer, span.Tag(ext.SpanKind))
		assert.Equal("gofiber/fiber.v2", span.Tag(ext.Component))
		assert.Equal(componentName, span.Integration())
		assert.Equal("/user/:id", span.Tag(ext.HTTPRoute))
	}

	t.Run("response", func(t *testing.T) {
		assert := assert.New(t)
		mt := mocktracer.Start()
		defer mt.Stop()

		router := fiber.New()
		router.Use(Middleware(WithService("foobar")))
		router.Get("/user/:id", func(c *fiber.Ctx) error {
			return c.SendString(c.Params("id"))
		})

		assertDoRequest(assert, mt, router)
	})

	t.Run("no-response", func(t *testing.T) {
		assert := assert.New(t)
		mt := mocktracer.Start()
		defer mt.Stop()

		router := fiber.New()
		router.Use(Middleware(WithService("foobar")))
		router.Get("/user/:id", func(c *fiber.Ctx) error {
			return c.SendString(c.Params("id"))
		})
		assertDoRequest(assert, mt, router)
	})
}

func TestStatusError(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	// setup
	router := fiber.New()
	router.Use(Middleware(WithService("foobar")))
	code := 500
	wantErr := fmt.Sprintf("%d: %s", code, http.StatusText(code))

	// a handler with an error and make the requests
	router.Get("/err", func(c *fiber.Ctx) error {
		return c.Status(code).SendString(fmt.Sprintf("%d!", code))
	})
	r := httptest.NewRequest("GET", "/err", nil)

	response, err := router.Test(r)
	assert.Equal(nil, err)
	defer response.Body.Close()
	assert.Equal(response.StatusCode, 500)

	// verify the errors and status are correct
	spans := mt.FinishedSpans()
	assert.Len(spans, 1)
	if len(spans) < 1 {
		t.Fatalf("no spans")
	}
	span := spans[0]
	assert.Equal("http.request", span.OperationName())
	assert.Equal("foobar", span.Tag(ext.ServiceName))
	assert.Equal("500", span.Tag(ext.HTTPCode))
	assert.Equal("/err", span.Tag(ext.HTTPRoute))
	assert.Equal(wantErr, span.Tag(ext.ErrorMsg))
}

func TestCustomError(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	router := fiber.New()
	router.Use(Middleware(WithService("foobar")))

	router.Get("/err", func(c *fiber.Ctx) error {
		c.SendStatus(400)
		return fiber.ErrBadRequest
	})
	r := httptest.NewRequest("GET", "/err", nil)

	response, err := router.Test(r)
	assert.Equal(nil, err)
	defer response.Body.Close()
	assert.Equal(response.StatusCode, 400)

	spans := mt.FinishedSpans()
	assert.Len(spans, 1)
	if len(spans) < 1 {
		t.Fatalf("no spans")
	}
	span := spans[0]
	assert.Equal("http.request", span.OperationName())
	assert.Equal("foobar", span.Tag(ext.ServiceName))
	assert.Equal("400", span.Tag(ext.HTTPCode))
	assert.Equal(fiber.ErrBadRequest.Error(), span.Tag(ext.ErrorMsg))
	assert.Equal(ext.SpanKindServer, span.Tag(ext.SpanKind))
	assert.Equal("gofiber/fiber.v2", span.Tag(ext.Component))
	assert.Equal(componentName, span.Integration())
	assert.Equal("/err", span.Tag(ext.HTTPRoute))
}

func TestReturnedErrorStatus(t *testing.T) {
	for name, tc := range map[string]struct {
		err        error
		wantStatus int
	}{
		"fiber error":           {err: fiber.NewError(http.StatusNotFound, "nope"), wantStatus: 404},
		"plain error":           {err: errors.New("boom"), wantStatus: 500},
		"wrapped fiber error":   {err: fmt.Errorf("lookup: %w", fiber.ErrForbidden), wantStatus: 403},
		"typed nil fiber error": {err: (*fiber.Error)(nil), wantStatus: 500},
	} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			mt := mocktracer.Start()
			defer mt.Stop()

			// Fiber's default error handler dereferences a typed nil
			// *fiber.Error itself, so render the error without reading it.
			router := fiber.New(fiber.Config{
				ErrorHandler: func(c *fiber.Ctx, err error) error {
					if fe, ok := err.(*fiber.Error); ok && fe == nil {
						return c.SendStatus(http.StatusInternalServerError)
					}
					return fiber.DefaultErrorHandler(c, err)
				},
			})
			router.Use(Middleware())
			router.Get("/err", func(c *fiber.Ctx) error { return tc.err })

			response, err := router.Test(httptest.NewRequest("GET", "/err", nil))
			assert.NoError(err)
			defer response.Body.Close()
			assert.Equal(tc.wantStatus, response.StatusCode)

			spans := mt.FinishedSpans()
			if !assert.Len(spans, 1) {
				return
			}
			assert.Equal(strconv.Itoa(tc.wantStatus), spans[0].Tag(ext.HTTPCode))
			if fe, ok := tc.err.(*fiber.Error); ok && fe == nil {
				// a typed nil error has no message to read
				return
			}
			assert.Equal(tc.err.Error(), spans[0].Tag(ext.ErrorMsg))
		})
	}
}

func TestUserContext(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	// setup
	router := fiber.New()

	// define a custom context key
	type contextKey string
	const fooKey contextKey = "foo"

	// add a middleware that adds a value to the context
	router.Use(func(c *fiber.Ctx) error {
		ctx := context.WithValue(c.UserContext(), fooKey, "bar")
		c.SetUserContext(ctx)
		return c.Next()
	})

	// add the middleware
	router.Use(Middleware(WithService("foobar")))

	router.Get("/", func(c *fiber.Ctx) error {
		// check if not default empty context
		assert.NotEmpty(c.UserContext())

		// checks that the user context still has the information provided before using the middleware
		foo, ok := c.UserContext().Value(fooKey).(string)
		assert.True(ok)
		assert.Equal(foo, "bar")

		span, _ := tracer.StartSpanFromContext(c.UserContext(), "http.request")
		defer span.Finish()
		return c.SendString("test")
	})
	r := httptest.NewRequest("GET", "/", nil)

	resp, err := router.Test(r)
	assert.Nil(err)
	defer resp.Body.Close()

	// verify both middleware span and router span finished
	spans := mt.FinishedSpans()
	assert.Len(spans, 2)
	assert.Equal(spans[1].SpanID(), spans[0].ParentID())
}

func TestGetSpanNotInstrumented(t *testing.T) {
	assert := assert.New(t)
	router := fiber.New()
	router.Get("/ping", func(c *fiber.Ctx) error {
		return c.SendString("ok")
	})
	r := httptest.NewRequest("GET", "/ping", nil)

	response, err := router.Test(r)
	assert.Equal(nil, err)
	defer response.Body.Close()
	assert.Equal(response.StatusCode, 200)
}

func TestPropagation(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	requestWithSpan := httptest.NewRequest("GET", "/span/exists/true", nil)
	pspan := tracer.StartSpan("test")
	tracer.Inject(pspan.Context(), tracer.HTTPHeadersCarrier(requestWithSpan.Header))

	requestWithoutSpan := httptest.NewRequest("GET", "/span/exists/false", nil)

	router := fiber.New()
	router.Use(Middleware(WithService("foobar")))
	router.Get("/span/exists/true", func(c *fiber.Ctx) error {
		s, _ := tracer.SpanFromContext(c.UserContext())
		assert.Equal(s.Context().TraceID() == pspan.Context().TraceID(), true)
		return c.SendString(c.Params("span exists"))
	})
	router.Get("/span/exists/false", func(c *fiber.Ctx) error {
		s, _ := tracer.SpanFromContext(c.UserContext())
		assert.Equal(s.Context().TraceID() == pspan.Context().TraceID(), false)
		return c.SendString(c.Params("span does not exist"))
	})

	resp, withoutErr := router.Test(requestWithoutSpan)
	assert.Equal(nil, withoutErr)
	defer resp.Body.Close()

	resp, withErr := router.Test(requestWithSpan)
	assert.Equal(nil, withErr)
	defer resp.Body.Close()
}

func TestAnalyticsSettings(t *testing.T) {
	assertRate := func(t *testing.T, mt mocktracer.Tracer, rate any, opts ...Option) {
		router := fiber.New()
		router.Use(Middleware(opts...))
		router.Get("/user/:id", func(c *fiber.Ctx) error {
			return c.SendString(c.Params("id"))
		})

		r := httptest.NewRequest("GET", "/user/123", nil)
		resp, err := router.Test(r)
		assert.Nil(t, err)
		defer resp.Body.Close()

		spans := mt.FinishedSpans()
		assert.Len(t, spans, 1)
		s := spans[0]
		assert.Equal(t, rate, s.Tag(ext.EventSampleRate))
	}

	t.Run("defaults", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		assertRate(t, mt, nil)
	})

	t.Run("global", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		testutils.SetGlobalAnalyticsRate(t, 0.4)

		assertRate(t, mt, 0.4)
	})

	t.Run("enabled", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		assertRate(t, mt, 1.0, WithAnalytics(true))
	})

	t.Run("disabled", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		assertRate(t, mt, nil, WithAnalytics(false))
	})

	t.Run("override", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		testutils.SetGlobalAnalyticsRate(t, 0.4)

		assertRate(t, mt, 0.23, WithAnalyticsRate(0.23))
	})
}

func TestIgnoreRequest(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	router := fiber.New()
	router.Use(
		Middleware(
			WithIgnoreRequest(func(ctx *fiber.Ctx) bool {
				return ctx.Method() == "GET" && ctx.Path() == "/ignore"
			}),
		),
	)
	router.Get("/ignore", func(c *fiber.Ctx) error {
		return c.SendString("IAMALIVE")
	})

	r := httptest.NewRequest("GET", "/ignore", nil)

	// do and verify the request
	resp, err := router.Test(r)
	assert.Equal(nil, err)
	defer resp.Body.Close()
	assert.Equal(resp.StatusCode, 200)

	spans := mt.FinishedSpans()

	assert.Len(spans, 0)
}

func TestSecurityTestingHeaders(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	router := fiber.New()
	router.Use(Middleware(WithService("foobar")))
	router.Get("/test", func(c *fiber.Ctx) error {
		return c.SendString("ok")
	})

	r := httptest.NewRequest("GET", "/test", nil)
	r.Header.Set("x-datadog-endpoint-scan", "true")
	r.Header.Set("x-datadog-security-test", "test-value")

	resp, err := router.Test(r)
	assert.Equal(nil, err)
	defer resp.Body.Close()
	assert.Equal(resp.StatusCode, 200)

	spans := mt.FinishedSpans()
	require.Len(t, spans, 1)

	span := spans[0]
	assert.Equal("true", span.Tag(ext.HTTPRequestHeaders+".x-datadog-endpoint-scan"))
	assert.Equal("test-value", span.Tag(ext.HTTPRequestHeaders+".x-datadog-security-test"))
}

// TestFinishedSpanTagsChangeWhenFasthttpReusesConnectionBuffer reproduces
// https://github.com/DataDog/dd-trace-go/issues/4968.
//
// Fiber's Ctx.Method() and Ctx.GetReqHeaders() return zero-copy strings that
// alias fasthttp's per-connection read buffer. The middleware stores those
// strings directly as span tags instead of copying them, so once fasthttp
// reuses the buffer to parse a later keep-alive request on the same
// connection, an already-finished span's tags can silently change. Same
// root cause as https://github.com/gofiber/fiber/issues/4464, referenced
// from #4968.
//
// Each subtest drives a real fasthttp.Server over a real connection with two
// sequential requests, rather than manually overwriting fasthttp's buffer,
// so the reuse is the same one fasthttp performs in production.
func TestFinishedSpanTagsChangeWhenFasthttpReusesConnectionBuffer(t *testing.T) {
	t.Run("http-method", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		router := fiber.New()
		router.Use(Middleware(WithService("foobar")))
		router.Use(func(c *fiber.Ctx) error {
			return c.SendString("ok")
		})

		conn := serveOnPipe(t, router)

		sendRequest(t, conn, "GET", "/first")
		sendRequest(t, conn, "DELETE", "/second")

		spans := mt.FinishedSpans()
		require.Len(t, spans, 2)
		assert.Equal(t, "GET", spans[0].Tag(ext.HTTPMethod),
			"first request's http.method tag changed after being served: it aliases fasthttp's reused connection buffer instead of holding a copy")
	})

	t.Run("security-testing-header", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		router := fiber.New()
		router.Use(Middleware(WithService("foobar")))
		router.Use(func(c *fiber.Ctx) error {
			return c.SendString("ok")
		})

		conn := serveOnPipe(t, router)

		sendRequest(t, conn, "GET", "/first", "X-Datadog-Security-Test: test-value")
		sendRequest(t, conn, "GET", "/second", "X-Datadog-Security-Test: corrupted!")

		spans := mt.FinishedSpans()
		require.Len(t, spans, 2)
		tagName := ext.HTTPRequestHeaders + ".x-datadog-security-test"
		assert.Equal(t, "test-value", spans[0].Tag(tagName),
			"first request's security-testing header tag changed after being served: it aliases fasthttp's reused connection buffer instead of holding a copy")
	})

	t.Run("propagated-values", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		router := fiber.New()
		router.Use(Middleware(WithService("foobar")))
		router.Use(func(c *fiber.Ctx) error {
			return c.SendString("ok")
		})

		conn := serveOnPipe(t, router)

		// The second request has the same header layout with different values of
		// the same length, so it overwrites the first request's bytes in place.
		sendRequest(t, conn, "GET", "/first",
			"X-Datadog-Trace-Id: 1111", "X-Datadog-Parent-Id: 2222",
			"X-Datadog-Origin: synthetics", "X-Datadog-Tags: _dd.p.usr=aaaa",
			"Baggage: key1=val1")
		sendRequest(t, conn, "PUT", "/secnd",
			"X-Datadog-Trace-Id: 3333", "X-Datadog-Parent-Id: 4444",
			"X-Datadog-Origin: zzzzzzzzzz", "X-Datadog-Tags: _dd.p.zzz=zzzz",
			"Baggage: zzzz=zzzz")

		spans := mt.FinishedSpans()
		require.Len(t, spans, 2)
		for i, want := range []struct{ method, origin, tagKey, tagValue, baggageKey, baggageValue string }{
			{"GET", "synthetics", "_dd.p.usr", "aaaa", "key1", "val1"},
			{"PUT", "zzzzzzzzzz", "_dd.p.zzz", "zzzz", "zzzz", "zzzz"},
		} {
			span := spans[i]
			assert.Equal(t, want.method, span.Tag(ext.HTTPMethod), "span %d", i)
			assert.Equal(t, want.origin, span.Tag("_dd.origin"), "span %d", i)
			assert.Equal(t, want.tagValue, span.Tag(want.tagKey), "span %d", i)
			baggage := map[string]string{}
			span.Context().ForeachBaggageItem(func(k, v string) bool {
				baggage[k] = v
				return true
			})
			assert.Equal(t, map[string]string{want.baggageKey: want.baggageValue}, baggage, "span %d", i)
		}
	})

	t.Run("custom-resource-namer", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		router := fiber.New()
		// OriginalURL is a zero-copy view of fasthttp's per-connection header
		// buffer, so it is reused even when the race detector drops pooled
		// fiber.Ctx values (which back c.Path()).
		router.Use(Middleware(WithResourceNamer(func(c *fiber.Ctx) string { return c.OriginalURL() })))
		router.Use(func(c *fiber.Ctx) error {
			return c.SendString("ok")
		})

		conn := serveOnPipe(t, router)

		sendRequest(t, conn, "GET", "/first")
		sendRequest(t, conn, "GET", "/secnd")

		spans := mt.FinishedSpans()
		require.Len(t, spans, 2)
		assert.Equal(t, "/first", spans[0].Tag(ext.ResourceName))
		assert.Equal(t, "/secnd", spans[1].Tag(ext.ResourceName))
	})

	t.Run("error-message", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		router := fiber.New()
		router.Use(Middleware())
		router.Use(func(c *fiber.Ctx) error {
			return fiber.NewError(http.StatusNotFound, c.OriginalURL())
		})

		conn := serveOnPipe(t, router)

		sendRequest(t, conn, "GET", "/first")
		sendRequest(t, conn, "GET", "/secnd")

		spans := mt.FinishedSpans()
		require.Len(t, spans, 2)
		assert.Equal(t, "/first", spans[0].Tag(ext.ErrorMsg))
		assert.Equal(t, "/secnd", spans[1].Tag(ext.ErrorMsg))
	})
}

// pipedConn is a real, single keep-alive connection to router's underlying
// fasthttp.Server, backed by a net.Pipe.
type pipedConn struct {
	net.Conn
	r *bufio.Reader
}

// serveOnPipe starts router's underlying fasthttp.Server serving a single,
// real keep-alive connection over a net.Pipe, and returns the client side.
func serveOnPipe(t *testing.T, router *fiber.App) *pipedConn {
	t.Helper()

	// Build the route tree before serving.
	router.Handler()

	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { clientConn.Close() })
	go func() {
		_ = router.Server().ServeConn(serverConn)
	}()

	return &pipedConn{Conn: clientConn, r: bufio.NewReader(clientConn)}
}

// sendRequest writes a raw HTTP/1.1 request for method/path (with optional
// extra "Key: value" header lines) onto conn, and reads+discards the
// response so the connection is ready for the next keep-alive request.
func sendRequest(t *testing.T, conn *pipedConn, method, path string, extraHeaders ...string) {
	t.Helper()

	var req strings.Builder
	fmt.Fprintf(&req, "%s %s HTTP/1.1\r\nHost: example.com\r\n", method, path)
	for _, h := range extraHeaders {
		req.WriteString(h + "\r\n")
	}
	req.WriteString("\r\n")

	_, err := conn.Write([]byte(req.String()))
	require.NoError(t, err)

	resp, err := http.ReadResponse(conn.r, nil)
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
}
