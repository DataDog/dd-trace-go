// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package echo

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChildSpan(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()
	var called, traced bool

	router := echo.New()
	router.Use(Middleware(WithService("foobar")))
	router.GET("/user/:id", func(c *echo.Context) error {
		called = true
		_, traced = tracer.SpanFromContext(c.Request().Context())
		return c.NoContent(200)
	})

	r := httptest.NewRequest("GET", "/user/123", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)

	// verify traces look good
	assert.True(called)
	assert.True(traced)
}

func TestWithHeaderTags(t *testing.T) {
	setupReq := func(opts ...Option) *http.Request {
		router := echo.New()
		router.Use(Middleware(opts...))

		router.GET("/test", func(c *echo.Context) error {
			return c.String(http.StatusOK, "test")
		})
		r := httptest.NewRequest("GET", "/test", nil)
		r.Header.Set("h!e@a-d.e*r", "val")
		r.Header.Add("h!e@a-d.e*r", "val2")
		r.Header.Set("2header", "2val")
		r.Header.Set("3header", "3val")
		r.Header.Set("x-datadog-header", "value")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return r
	}
	t.Run("default-off", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		htArgs := []string{"h!e@a-d.e*r", "2header", "3header", "x-datadog-header"}
		setupReq()
		spans := mt.FinishedSpans()
		assert := assert.New(t)
		assert.Equal(len(spans), 1)
		s := spans[0]
		instrumentation.NewHeaderTags(htArgs).Iter(func(_ string, tag string) {
			assert.NotContains(s.Tags(), tag)
		})
	})
	t.Run("integration", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		htArgs := []string{"h!e@a-d.e*r", "2header:tag"}
		_ = setupReq(WithHeaderTags(htArgs))
		spans := mt.FinishedSpans()
		assert := assert.New(t)
		assert.Equal(len(spans), 1)
		s := spans[0]

		assert.Equal("val,val2", s.Tags()["http.request.headers.h_e_a-d_e_r"])
		assert.Equal("2val", s.Tags()["tag"])
		assert.NotContains(s.Tags(), "http.headers.x-datadog-header")
	})

	t.Run("global", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		testutils.SetGlobalHeaderTags(t, "3header")

		_ = setupReq()
		spans := mt.FinishedSpans()
		assert := assert.New(t)
		assert.Equal(len(spans), 1)
		s := spans[0]

		assert.Equal("3val", s.Tags()["http.request.headers.3header"])
		assert.NotContains(s.Tags(), "http.request.headers.other")
		assert.NotContains(s.Tags(), "http.headers.x-datadog-header")
	})

	t.Run("override", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		testutils.SetGlobalHeaderTags(t, "3header")

		htArgs := []string{"h!e@a-d.e*r", "2header:tag"}
		_ = setupReq(WithHeaderTags(htArgs))
		spans := mt.FinishedSpans()
		assert := assert.New(t)
		assert.Equal(len(spans), 1)
		s := spans[0]

		assert.Equal("val,val2", s.Tags()["http.request.headers.h_e_a-d_e_r"])
		assert.Equal("2val", s.Tags()["tag"])
		assert.NotContains(s.Tags(), "http.headers.x-datadog-header")
		assert.NotContains(s.Tags(), "http.request.headers.3header")
	})
}

func TestTrace200(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()
	var called, traced bool

	router := echo.New()
	router.Use(Middleware(WithService("foobar"), WithCustomTag(ext.ServiceName, "custom-service")))
	router.GET("/user/:id", func(c *echo.Context) error {
		called = true
		var span *tracer.Span
		span, traced = tracer.SpanFromContext(c.Request().Context())
		ms := mocktracer.MockSpan(span)

		// we patch the span on the request context.
		span.SetTag("test.echo", "echony")
		assert.Equal("custom-service", ms.Tag(ext.ServiceName))
		return c.NoContent(200)
	})

	root := tracer.StartSpan("root")
	r := httptest.NewRequest("GET", "/user/123", nil)
	err := tracer.Inject(root.Context(), tracer.HTTPHeadersCarrier(r.Header))
	assert.Nil(err)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)

	// verify traces look good
	assert.True(called)
	assert.True(traced)

	spans := mt.FinishedSpans()
	assert.Len(spans, 1)

	span := spans[0]
	assert.Equal("http.request", span.OperationName())
	assert.Equal(ext.SpanTypeWeb, span.Tag(ext.SpanType))
	assert.Equal("custom-service", span.Tag(ext.ServiceName))
	assert.Equal("echony", span.Tag("test.echo"))
	assert.Contains(span.Tag(ext.ResourceName), "/user/:id")
	assert.Equal("200", span.Tag(ext.HTTPCode))
	assert.Equal("GET", span.Tag(ext.HTTPMethod))
	assert.Equal(root.Context().SpanID(), span.ParentID())
	assert.Equal("labstack/echo.v5", span.Tag(ext.Component))
	assert.Equal(string(instrumentation.PackageLabstackEchoV5), span.Integration())
	assert.Equal(ext.SpanKindServer, span.Tag(ext.SpanKind))

	assert.Equal("http://example.com/user/123", span.Tag(ext.HTTPURL))
}

func TestError(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()
	var called, traced bool

	// setup
	router := echo.New()
	router.Use(Middleware(WithService("foobar")))
	errWant := errors.New("oh no")

	// a handler with an error and make the requests
	router.GET("/err", func(c *echo.Context) error {
		_, traced = tracer.SpanFromContext(c.Request().Context())
		called = true
		return errWant
	})
	r := httptest.NewRequest("GET", "/err", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)

	// verify the errors and status are correct
	assert.True(called)
	assert.True(traced)

	spans := mt.FinishedSpans()
	assert.Len(spans, 1)

	span := spans[0]
	assert.Equal("http.request", span.OperationName())
	assert.Equal("foobar", span.Tag(ext.ServiceName))
	assert.Equal("500", span.Tag(ext.HTTPCode))
	require.NotNil(t, span.Tag(ext.ErrorMsg))
	assert.Equal(errWant.Error(), span.Tag(ext.ErrorMsg))
	assert.Equal("labstack/echo.v5", span.Tag(ext.Component))
	assert.Equal(string(instrumentation.PackageLabstackEchoV5), span.Integration())
	assert.Equal(ext.SpanKindServer, span.Tag(ext.SpanKind))
}

func TestErrorHandling(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()
	var called, traced bool

	// setup
	router := echo.New()
	router.HTTPErrorHandler = func(c *echo.Context, _ error) {
		c.Response().WriteHeader(http.StatusInternalServerError)
	}
	router.Use(Middleware(WithService("foobar")))
	errWant := errors.New("oh no")

	// a handler with an error and make the requests
	router.GET("/err", func(c *echo.Context) error {
		_, traced = tracer.SpanFromContext(c.Request().Context())
		called = true
		return errWant
	})
	r := httptest.NewRequest("GET", "/err", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)

	// verify the errors and status are correct
	assert.True(called)
	assert.True(traced)

	spans := mt.FinishedSpans()
	assert.Len(spans, 1)

	span := spans[0]
	assert.Equal("http.request", span.OperationName())
	assert.Equal("foobar", span.Tag(ext.ServiceName))
	assert.Equal("500", span.Tag(ext.HTTPCode))
	require.NotNil(t, span.Tag(ext.ErrorMsg))
	assert.Equal(errWant.Error(), span.Tag(ext.ErrorMsg))
	assert.Equal("labstack/echo.v5", span.Tag(ext.Component))
	assert.Equal(string(instrumentation.PackageLabstackEchoV5), span.Integration())
	assert.Equal(ext.SpanKindServer, span.Tag(ext.SpanKind))
}

func TestStatusError(t *testing.T) {
	for _, tt := range []struct {
		isStatusError             func(statusCode int) bool
		err                       error
		code                      string
		handler                   func(_ *echo.Context) error
		envServerErrorStatusesVal string
	}{
		{
			err:  errors.New("oh no"),
			code: "500",
			handler: func(_ *echo.Context) error {
				return errors.New("oh no")
			},
		},
		{
			err:  echo.NewHTTPError(http.StatusInternalServerError, "my error message"),
			code: "500",
			handler: func(_ *echo.Context) error {
				return echo.NewHTTPError(http.StatusInternalServerError, "my error message")
			},
		},
		{
			err:  nil,
			code: "400",
			handler: func(_ *echo.Context) error {
				return echo.NewHTTPError(http.StatusBadRequest, "my error message")
			},
		},
		{
			isStatusError: func(statusCode int) bool { return statusCode >= 400 && statusCode < 500 },
			err:           nil,
			code:          "500",
			handler: func(_ *echo.Context) error {
				return errors.New("oh no")
			},
		},
		{
			isStatusError: func(statusCode int) bool { return statusCode >= 400 && statusCode < 500 },
			err:           nil,
			code:          "500",
			handler: func(_ *echo.Context) error {
				return echo.NewHTTPError(http.StatusInternalServerError, "my error message")
			},
		},
		{
			isStatusError: func(statusCode int) bool { return statusCode >= 400 },
			err:           echo.NewHTTPError(http.StatusBadRequest, "my error message"),
			code:          "400",
			handler: func(_ *echo.Context) error {
				return echo.NewHTTPError(http.StatusBadRequest, "my error message")
			},
		},
		{
			isStatusError: func(statusCode int) bool { return statusCode >= 200 },
			err:           fmt.Errorf("201: Created"),
			code:          "201",
			handler: func(c *echo.Context) error {
				c.JSON(201, map[string]string{"status": "ok", "type": "test"})
				return nil
			},
		},
		{
			isStatusError: func(statusCode int) bool { return statusCode >= 200 },
			err:           fmt.Errorf("200: OK"),
			code:          "200",
			handler: func(c *echo.Context) error {
				// Simulate an unset (0) status by resetting it via the underlying echo.Response
				if r, err := echo.UnwrapResponse(c.Response()); err == nil {
					r.Status = 0
				}
				return nil
			},
		},
		{
			isStatusError: nil,
			err:           echo.NewHTTPError(http.StatusInternalServerError, "my error message"),
			code:          "500",
			handler: func(_ *echo.Context) error {
				return echo.NewHTTPError(http.StatusInternalServerError, "my error message")
			},
			envServerErrorStatusesVal: "500",
		},
		// integration-level config applies regardless of envvar
		{
			isStatusError: func(statusCode int) bool { return statusCode == 400 },
			err:           echo.NewHTTPError(http.StatusBadRequest, "my error message"),
			code:          "400",
			handler: func(_ *echo.Context) error {
				return echo.NewHTTPError(http.StatusBadRequest, "my error message")
			},
			envServerErrorStatusesVal: "500",
		},
		// envvar impact is discarded if integration-level config has been applied
		{
			isStatusError: func(statusCode int) bool { return statusCode == 400 },
			err:           nil,
			code:          "500",
			handler: func(_ *echo.Context) error {
				return echo.NewHTTPError(http.StatusInternalServerError, "my error message")
			},
		},
	} {
		t.Run("", func(t *testing.T) {
			assert := assert.New(t)
			mt := mocktracer.Start()
			defer mt.Stop()

			if tt.envServerErrorStatusesVal != "" {
				t.Setenv(envServerErrorStatuses, tt.envServerErrorStatusesVal)
			}

			router := echo.New()
			opts := []Option{WithService("foobar")}
			if tt.isStatusError != nil {
				opts = append(opts, WithStatusCheck(tt.isStatusError))
			}
			router.Use(Middleware(opts...))
			router.GET("/err", tt.handler)
			r := httptest.NewRequest("GET", "/err", nil)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)

			spans := mt.FinishedSpans()
			assert.Len(spans, 1)
			span := spans[0]
			assert.Equal("http.request", span.OperationName())
			assert.Equal(ext.SpanTypeWeb, span.Tag(ext.SpanType))
			assert.Equal("foobar", span.Tag(ext.ServiceName))
			assert.Contains(span.Tag(ext.ResourceName), "/err")
			assert.Equal(tt.code, span.Tag(ext.HTTPCode))
			assert.Equal("GET", span.Tag(ext.HTTPMethod))
			err := span.Tag(ext.ErrorMsg)
			if tt.err != nil {
				assert.NotNil(err)
				assert.Equal(tt.err.Error(), err)
			} else {
				assert.Nil(err)
			}
		})
	}
}

// TestSentinelStatusError covers echo v5's unexported status-carrying errors
// (echo.ErrNotFound, echo.ErrUnauthorized, ...). Unlike v4, where those
// sentinels are *echo.HTTPError values, in v5 they only satisfy
// echo.HTTPStatusCoder, so they must not be flattened to a 500.
func TestSentinelStatusError(t *testing.T) {
	for _, tt := range []struct {
		name     string
		err      error
		wantCode string
		wantErr  bool
	}{
		{
			name:     "unrouted-request",
			err:      nil, // no handler registered: echo's router returns echo.ErrNotFound
			wantCode: "404",
		},
		{
			name:     "sentinel-404",
			err:      echo.ErrNotFound,
			wantCode: "404",
		},
		{
			name:     "sentinel-401",
			err:      echo.ErrUnauthorized,
			wantCode: "401",
		},
		{
			name:     "sentinel-500",
			err:      echo.ErrInternalServerError,
			wantCode: "500",
			wantErr:  true,
		},
		{
			name:     "sentinel-wrapped-503",
			err:      fmt.Errorf("upstream down: %w", echo.ErrServiceUnavailable),
			wantCode: "503",
			wantErr:  true,
		},
		{
			// echo.httpError.Wrap promotes the sentinel to an *echo.HTTPError
			// keeping its status code.
			name:     "sentinel-promoted-to-httperror",
			err:      echo.ErrForbidden.Wrap(errors.New("nope")),
			wantCode: "403",
		},
		{
			// Errors without a status of their own still fall back to 500.
			name:     "no-status",
			err:      errors.New("oh no"),
			wantCode: "500",
			wantErr:  true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			router := echo.New()
			router.Use(Middleware(WithService("foobar")))
			if tt.err != nil {
				router.GET("/err", func(_ *echo.Context) error { return tt.err })
			}

			r := httptest.NewRequest(http.MethodGet, "/err", nil)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			span := spans[0]
			assert.Equal(t, tt.wantCode, span.Tag(ext.HTTPCode))
			assert.Equal(t, tt.wantCode, strconv.Itoa(w.Code), "response status should match the tagged status")
			if tt.wantErr {
				assert.NotNil(t, span.Tag(ext.ErrorMsg))
			} else {
				assert.NotContains(t, span.Tags(), ext.ErrorMsg)
			}
		})
	}
}

func TestGetSpanNotInstrumented(t *testing.T) {
	assert := assert.New(t)
	router := echo.New()
	var called, traced bool

	router.GET("/ping", func(c *echo.Context) error {
		// Assert we don't have a span on the context.
		called = true
		_, traced = tracer.SpanFromContext(c.Request().Context())
		return c.NoContent(200)
	})

	r := httptest.NewRequest("GET", "/ping", nil)
	w := httptest.NewRecorder()

	router.ServeHTTP(w, r)
	assert.True(called)
	assert.False(traced)
}

func TestNoDebugStack(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()
	var called, traced bool

	// setup
	router := echo.New()
	router.Use(Middleware(NoDebugStack()))
	errWant := errors.New("oh no")

	// a handler with an error and make the requests
	router.GET("/err", func(c *echo.Context) error {
		_, traced = tracer.SpanFromContext(c.Request().Context())
		called = true
		return errWant
	})
	r := httptest.NewRequest("GET", "/err", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)

	// verify the error is correct and the stacktrace is disabled
	assert.True(called)
	assert.True(traced)

	spans := mt.FinishedSpans()
	assert.Len(spans, 1)

	span := spans[0]
	require.NotNil(t, span.Tag(ext.ErrorMsg))
	assert.Equal(errWant.Error(), span.Tag(ext.ErrorMsg))
	assert.Empty(span.Tags()[ext.ErrorStack])
	assert.Equal("labstack/echo.v5", span.Tag(ext.Component))
	assert.Equal(string(instrumentation.PackageLabstackEchoV5), span.Integration())
	assert.Equal(ext.SpanKindServer, span.Tag(ext.SpanKind))
}

func TestIgnoreRequestFunc(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()
	var called, traced bool

	// setup
	ignoreRequestFunc := func(_ *echo.Context) bool {
		return true
	}
	router := echo.New()
	router.Use(Middleware(WithIgnoreRequest(ignoreRequestFunc)))

	// a handler with an error and make the requests
	router.GET("/err", func(c *echo.Context) error {
		_, traced = tracer.SpanFromContext(c.Request().Context())
		called = true
		return nil
	})
	r := httptest.NewRequest("GET", "/err", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)

	// verify the error is correct and the stacktrace is disabled
	assert.True(called)
	assert.False(traced)

	spans := mt.FinishedSpans()
	assert.Len(spans, 0)
}

type testCustomError struct {
	TestCode int
}

// Error satisfies the apierror interface
func (e *testCustomError) Error() string {
	return "test"
}

func TestWithErrorTranslator(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()
	var called, traced bool

	// setup
	translateError := func(e error) (*echo.HTTPError, bool) {
		return &echo.HTTPError{
			Message: e.(*testCustomError).Error(),
			Code:    e.(*testCustomError).TestCode,
		}, true
	}
	router := echo.New()
	router.Use(Middleware(WithErrorTranslator(translateError)))

	// a handler with an error and make the requests
	router.GET("/err", func(c *echo.Context) error {
		_, traced = tracer.SpanFromContext(c.Request().Context())
		called = true
		return &testCustomError{
			TestCode: 401,
		}
	})
	r := httptest.NewRequest("GET", "/err", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)

	// verify the error is correct and the stacktrace is disabled
	assert.True(called)
	assert.True(traced)

	spans := mt.FinishedSpans()
	require.Len(t, spans, 1)
	span := spans[0]
	assert.Equal("http.request", span.OperationName())
	assert.Equal(ext.SpanTypeWeb, span.Tag(ext.SpanType))
	assert.Contains(span.Tag(ext.ResourceName), "/err")
	assert.Equal("401", span.Tag(ext.HTTPCode))
	assert.Equal("GET", span.Tag(ext.HTTPMethod))
}

// TestWithErrorTranslatorFallback asserts that a translator which only knows
// about the application's own error types does not force every other error to
// a 500: errors echo can resolve a status for keep it.
func TestWithErrorTranslatorFallback(t *testing.T) {
	appTranslator := func(err error) (*echo.HTTPError, bool) {
		if custom, ok := errors.AsType[*testCustomError](err); ok {
			return echo.NewHTTPError(custom.TestCode, custom.Error()), true
		}
		return nil, false
	}
	zeroTranslator := func(error) (*echo.HTTPError, bool) {
		return &echo.HTTPError{Code: 0, Message: "unset"}, true
	}

	for _, tt := range []struct {
		name      string
		err       error
		translate func(error) (*echo.HTTPError, bool)
		wantCode  string
	}{
		{name: "translated", err: &testCustomError{TestCode: 401}, translate: appTranslator, wantCode: "401"},
		{name: "sentinel", err: echo.ErrTooManyRequests, translate: appTranslator, wantCode: "429"},
		{name: "http-error", err: echo.NewHTTPError(http.StatusBadRequest, "bad"), translate: appTranslator, wantCode: "400"},
		{name: "unknown", err: errors.New("oh no"), translate: appTranslator, wantCode: "500"},
		{name: "zero-code-sentinel", err: echo.ErrTooManyRequests, translate: zeroTranslator, wantCode: "429"},
		{name: "zero-code-unknown", err: errors.New("oh no"), translate: zeroTranslator, wantCode: "500"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			router := echo.New()
			router.Use(Middleware(WithErrorTranslator(tt.translate)))
			router.GET("/err", func(_ *echo.Context) error { return tt.err })

			r := httptest.NewRequest(http.MethodGet, "/err", nil)
			router.ServeHTTP(httptest.NewRecorder(), r)

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, tt.wantCode, spans[0].Tag(ext.HTTPCode))
		})
	}
}

// TestCommittedResponseWinsOverError asserts that a handler which writes a
// response and then returns an error is tagged with the committed status, not
// the error's status. echo.ResolveResponseStatus gives the committed response
// precedence, matching the wire status.
func TestCommittedResponseWinsOverError(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	router := echo.New()
	router.Use(Middleware())
	router.GET("/err", func(c *echo.Context) error {
		if err := c.JSON(http.StatusCreated, map[string]string{"ok": "true"}); err != nil {
			return err
		}
		return errors.New("after commit")
	})

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/err", nil))

	require.Equal(t, http.StatusCreated, w.Code)
	spans := mt.FinishedSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, "201", spans[0].Tag(ext.HTTPCode))
	assert.NotContains(t, spans[0].Tags(), ext.ErrorMsg)
}

func TestWithErrorCheck(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		opts    []Option
		wantErr error
	}{
		{
			name: "ignore-4xx-404-error",
			err:  echo.NewHTTPError(http.StatusNotFound, "not found"),
			opts: []Option{
				WithErrorCheck(func(err error) bool {
					var he *echo.HTTPError
					if errors.As(err, &he) {
						// do not tag 4xx errors
						return !(he.Code < 500 && he.Code >= 400)
					}
					return true
				}),
			},
			wantErr: nil, // 404 is returned, hence not tagged
		},
		{
			name: "ignore-4xx-500-error",
			err:  echo.NewHTTPError(http.StatusInternalServerError, "internal error"),
			opts: []Option{
				WithErrorCheck(func(err error) bool {
					var he *echo.HTTPError
					if errors.As(err, &he) {
						// do not tag 4xx errors
						return !(he.Code < 500 && he.Code >= 400)
					}
					return true
				}),
			},
			wantErr: echo.NewHTTPError(http.StatusInternalServerError, "internal error"),
		},
		{
			name: "ignore-none",
			err:  errors.New("any error"),
			opts: []Option{
				WithErrorCheck(func(_ error) bool {
					return true
				}),
			},
			wantErr: errors.New("any error"),
		},
		{
			name: "ignore-all",
			err:  errors.New("any error"),
			opts: []Option{
				WithErrorCheck(func(_ error) bool {
					return false
				}),
			},
			wantErr: nil,
		},
		{
			// echo.StatusCode is the way to reach the status of a sentinel
			// error, whose type is unexported.
			name: "ignore-4xx-sentinel-error",
			err:  echo.ErrNotFound,
			opts: []Option{
				WithErrorCheck(func(err error) bool {
					code := echo.StatusCode(err)
					return !(code >= 400 && code < 500)
				}),
			},
			wantErr: nil,
		},
		{
			// withErrorCheck also runs for the errors created from the WithStatusCheck option.
			name: "ignore-errors-from-status-check",
			err:  echo.NewHTTPError(http.StatusNotFound, "internal error"),
			opts: []Option{
				WithStatusCheck(func(statusCode int) bool {
					return statusCode == http.StatusNotFound
				}),
				WithErrorCheck(func(_ error) bool {
					return false
				}),
			},
			wantErr: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			router := echo.New()
			router.Use(Middleware(tt.opts...))
			var called, traced bool

			// always return the specified error
			router.GET("/err", func(c *echo.Context) error {
				_, traced = tracer.SpanFromContext(c.Request().Context())
				called = true
				return tt.err
			})
			r := httptest.NewRequest(http.MethodGet, "/err", nil)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)

			assert.True(t, called)
			assert.True(t, traced)
			spans := mt.FinishedSpans()
			require.Len(t, spans, 1) // fail at once if there is no span

			span := spans[0]
			if tt.wantErr == nil {
				assert.NotContains(t, span.Tags(), ext.ErrorMsg)
				return
			}
			assert.Equal(t, tt.wantErr.Error(), span.Tag(ext.ErrorMsg))
		})
	}
}

// countingBinder is a test-only echo.Binder that records how many times
// Bind was called on it. Used to assert that the lazy AppSec Binder wrap
// preserves a user-configured Binder as the inner delegate.
type countingBinder struct {
	inner echo.Binder
	count int
}

func (b *countingBinder) Bind(c *echo.Context, target any) error {
	b.count++
	return b.inner.Bind(c, target)
}

// TestWrapPreservesUserBinder verifies that assigning a custom Binder after
// Wrap() does not silently disable it: the first request lazily wraps the
// user's Binder as the inner delegate of the AppSec Binder wrap.
func TestWrapPreservesUserBinder(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	e := echo.New()
	custom := &countingBinder{inner: e.Binder}
	Wrap(e)
	e.Binder = custom // assigned AFTER Wrap — must still be reachable

	type body struct {
		Name string `json:"name"`
	}
	e.POST("/echo", func(c *echo.Context) error {
		var b body
		if err := c.Bind(&b); err != nil {
			return err
		}
		return c.String(http.StatusOK, b.Name)
	})

	r := httptest.NewRequest("POST", "/echo", nil)
	r.Body = http.NoBody
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.ServeHTTP(w, r)

	require.Equal(t, 1, custom.count, "user-set Binder should still run after Wrap+reassignment")

	// Sanity: e.Binder is now the AppSec wrap, and its inner is the user's binder.
	wrapped, ok := e.Binder.(*appsecBinder)
	require.True(t, ok, "expected e.Binder to be the AppSec wrap after first request")
	require.Same(t, custom, wrapped.inner, "AppSec wrap must capture the user-set Binder")
}

// TestWrapWiresOnAddRoute asserts that Wrap sets [echo.Echo.OnAddRoute] to
// our route-registration callback. Regression coverage for the wiring itself —
// the callback's behavior is exercised by TestOnAddRoute in appsec_test.go.
func TestWrapWiresOnAddRoute(t *testing.T) {
	e := echo.New()
	require.Nil(t, e.OnAddRoute, "fresh echo.New() should not have an OnAddRoute hook")
	Wrap(e)
	require.NotNil(t, e.OnAddRoute, "Wrap must set e.OnAddRoute")
}

// TestWrapChainsOnAddRoute asserts that a user-set OnAddRoute callback is
// preserved by Wrap and runs before ours on every route registration.
func TestWrapChainsOnAddRoute(t *testing.T) {
	var userCalls int
	e := echo.New()
	e.OnAddRoute = func(_ echo.Route) error {
		userCalls++
		return nil
	}
	Wrap(e)
	e.GET("/a", func(c *echo.Context) error { return c.NoContent(200) })
	e.GET("/b", func(c *echo.Context) error { return c.NoContent(200) })
	require.Equal(t, 2, userCalls, "user-set OnAddRoute must still run for every registered route")
}

// TestWrapOnAddRouteChainShortCircuitsOnUserError asserts that when the
// user-set OnAddRoute returns an error, our callback is not invoked and the
// error propagates to the route registration.
func TestWrapOnAddRouteChainShortCircuitsOnUserError(t *testing.T) {
	telemetry := testutils.StartTelemetryRecorder(t)

	wantErr := errors.New("user rejected route")
	e := echo.New()
	e.OnAddRoute = func(_ echo.Route) error {
		return wantErr
	}
	Wrap(e)
	// Echo panics on AddRoute failure; assert the error message contains ours.
	defer func() {
		r := recover()
		require.NotNil(t, r)
		require.Contains(t, fmt.Sprint(r), wantErr.Error())
	}()
	e.GET("/should-fail", func(c *echo.Context) error { return c.NoContent(200) })
	// If we get here, registration unexpectedly succeeded. The defer above
	// won't observe a panic, so the test fails via require.NotNil(t, r=nil).
	require.Nil(t, telemetry.AppEndpoints, "our OnAddRoute should not have recorded the route")
}

func BenchmarkEchoWithTracing(b *testing.B) {
	tracer.Start(tracer.WithLogger(testutils.DiscardLogger()))
	defer tracer.Stop()

	mux := echo.New()
	mux.Use(Middleware())
	mux.GET("/200", func(c *echo.Context) error {
		return c.NoContent(200)
	})
	r := httptest.NewRequest("GET", "/200", nil)
	w := httptest.NewRecorder()

	b.ResetTimer()
	for b.Loop() {
		mux.ServeHTTP(w, r)
	}
}

// TestIgnoredErrorKeepsStatus checks that excluding an error with WithErrorCheck
// hides the error from the span but not the status code the error produces.
func TestIgnoredErrorKeepsStatus(t *testing.T) {
	ignoreAll := WithErrorCheck(func(error) bool { return false })
	for name, tt := range map[string]struct {
		err    error
		code   int
		status string
	}{
		"http error":  {err: echo.NewHTTPError(http.StatusNotFound, "not found"), code: 404, status: "404"},
		"plain error": {err: errors.New("boom"), code: 500, status: "500"},
	} {
		t.Run(name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			router := echo.New()
			router.Use(Middleware(ignoreAll))
			router.GET("/err", func(c *echo.Context) error { return tt.err })
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/err", nil))
			assert.Equal(t, tt.code, w.Code)

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, tt.status, spans[0].Tag(ext.HTTPCode))
			assert.NotContains(t, spans[0].Tags(), ext.ErrorMsg)
			assert.NotContains(t, spans[0].Tags(), ext.ErrorNoStackTrace)
		})
	}
}

func TestPanic(t *testing.T) {
	for _, tc := range []struct {
		name   string
		opts   []Option
		value  any
		status string
		errMsg string
	}{
		{name: "panic", value: "boom", status: "500", errMsg: "handler panicked"},
		{name: "no debug stack", opts: []Option{NoDebugStack()}, value: "boom", status: "500", errMsg: "handler panicked"},
		{name: "abort handler", value: http.ErrAbortHandler, status: "200"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			var recovered any
			router := echo.New()
			// The recoverer sits outside the tracing middleware.
			router.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
				return func(c *echo.Context) error {
					defer func() { recovered = recover() }()
					return next(c)
				}
			})
			router.Use(Middleware(tc.opts...))
			router.GET("/panic", func(*echo.Context) error { panic(tc.value) })
			router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/panic", nil))

			assert.Equal(t, tc.value, recovered)
			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, tc.status, spans[0].Tag(ext.HTTPCode))
			if tc.errMsg == "" {
				assert.Nil(t, spans[0].Tag(ext.ErrorMsg))
				return
			}
			assert.Equal(t, tc.errMsg, spans[0].Tag(ext.ErrorMsg))
			if len(tc.opts) > 0 {
				assert.Empty(t, spans[0].Tag(ext.ErrorStack))
				return
			}
			assert.NotEmpty(t, spans[0].Tag(ext.ErrorStack))
		})
	}
}
