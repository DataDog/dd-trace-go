// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023 Datadog, Inc.

package echo

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	pappsec "github.com/DataDog/dd-trace-go/v2/appsec"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAppSec(t *testing.T) {
	testutils.StartAppSec(t)

	// Start and trace an HTTP server
	e := Wrap(echo.New())

	// Add some testing routes
	e.POST("/path0.0/:myPathParam0/path0.1/:myPathParam1/path0.2/:myPathParam2/path0.3/*myPathParam3", func(c *echo.Context) error {
		return c.String(200, "Hello World!\n")
	})
	e.POST("/", func(c *echo.Context) error {
		return c.String(200, "Hello World!\n")
	})
	e.POST("/body", func(c *echo.Context) error {
		pappsec.MonitorParsedHTTPBody(c.Request().Context(), "$globals")
		return c.String(200, "Hello Body!\n")
	})

	e.Any("/error", func(_ *echo.Context) error {
		return errors.New("what status code will I yield")
	})
	e.Any("/nil", func(_ *echo.Context) error {
		return nil
	})

	srv := httptest.NewServer(e)
	defer srv.Close()

	// Test an LFI attack via path parameters
	t.Run("request-uri", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		// Send an LFI attack (according to appsec rule id crs-930-110)
		req, err := http.NewRequest("POST", srv.URL+"/../../../secret.txt", nil)
		if err != nil {
			panic(err)
		}
		res, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		// Check that the server behaved as intended (no 301 but 404 directly)
		require.Equal(t, http.StatusNotFound, res.StatusCode)
		// The span should contain the security event
		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)
		event := finished[0].Tag("_dd.appsec.json").(string)
		require.NotNil(t, event)
		require.True(t, strings.Contains(event, "crs-930-110"))
		require.True(t, strings.Contains(event, "server.request.uri.raw"))
	})

	// Test a security scanner attack via path parameters
	t.Run("path-params", func(t *testing.T) {
		t.Run("regular", func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			// Send a security scanner attack (according to appsec rule id crs-913-120)
			req, err := http.NewRequest("POST", srv.URL+"/path0.0/param0/path0.1/param1/path0.2/appscan_fingerprint/path0.3/param3", nil)
			if err != nil {
				panic(err)
			}
			res, err := srv.Client().Do(req)
			require.NoError(t, err)
			defer res.Body.Close()
			// Check that the handler was properly called
			b, err := io.ReadAll(res.Body)
			require.NoError(t, err)
			require.Equal(t, "Hello World!\n", string(b))
			require.Equal(t, http.StatusOK, res.StatusCode)
			// The span should contain the security event
			finished := mt.FinishedSpans()
			require.Len(t, finished, 1)
			event := finished[0].Tag("_dd.appsec.json").(string)
			require.NotNil(t, event)
			require.True(t, strings.Contains(event, "crs-913-120"))
			require.True(t, strings.Contains(event, "myPathParam2"))
			require.True(t, strings.Contains(event, "server.request.path_params"))
		})

		t.Run("wildcard", func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			// Send a security scanner attack (according to appsec rule id crs-913-120)
			req, err := http.NewRequest("POST", srv.URL+"/path0.0/param0/path0.1/param1/path0.2/param2/path0.3/appscan_fingerprint", nil)
			if err != nil {
				panic(err)
			}
			res, err := srv.Client().Do(req)
			require.NoError(t, err)
			defer res.Body.Close()
			// Check that the handler was properly called
			b, err := io.ReadAll(res.Body)
			require.NoError(t, err)
			require.Equal(t, "Hello World!\n", string(b))
			require.Equal(t, http.StatusOK, res.StatusCode)
			// The span should contain the security event
			finished := mt.FinishedSpans()
			require.Len(t, finished, 1)
			event, ok := finished[0].Tag("_dd.appsec.json").(string)
			require.True(t, ok, "expected string, found %T", finished[0].Tag("_dd.appsec.json"))
			require.True(t, strings.Contains(event, "crs-913-120"))
			require.True(t, strings.Contains(event, "server.request.path_params"))
		})
	})

	t.Run("response-status", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		req, err := http.NewRequest("POST", srv.URL+"/etc/passwd", nil)
		if err != nil {
			panic(err)
		}
		res, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		require.Equal(t, 404, res.StatusCode)

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)
		event, ok := finished[0].Tag("_dd.appsec.json").(string)
		require.True(t, ok, "expected string, found %T", finished[0].Tag("_dd.appsec.json"))
		require.True(t, strings.Contains(event, "server.response.status"))
		require.True(t, strings.Contains(event, "nfd-000-001"))
	})

	// Test a PHP injection attack via request parsed body
	t.Run("SDK-body", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		req, err := http.NewRequest("POST", srv.URL+"/body", nil)
		if err != nil {
			panic(err)
		}
		res, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		// Check that the handler was properly called
		b, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.Equal(t, "Hello Body!\n", string(b))

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)
		event := finished[0].Tag("_dd.appsec.json")
		require.NotNil(t, event)
		require.True(t, strings.Contains(event.(string), "crs-933-130"))
	})

	for _, tc := range []struct {
		name     string
		endpoint string
		status   int
		headers  map[string]string
	}{
		{
			name:     "nil",
			endpoint: "/nil",
			status:   http.StatusOK,
		},
		{
			name:     "nil-with-attack",
			endpoint: "/nil",
			headers:  map[string]string{"user-agent": "arachni/v1"},
			status:   http.StatusOK,
		},
		{
			name:     "custom-error",
			endpoint: "/error",
			status:   http.StatusInternalServerError,
		},
		{
			name:     "custom-error-with-attack",
			endpoint: "/error",
			headers:  map[string]string{"user-agent": "arachni/v1"},
			status:   http.StatusInternalServerError,
		},
	} {
		t.Run("error-handler/"+tc.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			req, err := http.NewRequest("POST", srv.URL+tc.endpoint, nil)
			require.NoError(t, err)
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			res, err := srv.Client().Do(req)
			require.NoError(t, err)
			defer res.Body.Close()
			require.Equal(t, tc.status, res.StatusCode)

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			require.Equal(t, spans[0].Tag("http.status_code"), fmt.Sprintf("%d", tc.status))
			// Just make sure an attack was detected in case we meant for one to happen. We don't care what the attack
			// is, just that the status code reporting behaviour is accurate
			if tc.headers != nil {
				require.Contains(t, spans[0].Tags(), "_dd.appsec.json")
			}
		})
	}
}

// TestControlFlow ensures that the AppSec middleware behaves correctly in various execution flows and wrapping
// scenarios.
func TestControlFlow(t *testing.T) {
	testutils.StartAppSec(t)

	middlewareResponseBody := "Hello Middleware"
	middlewareResponseStatus := 433
	handlerResponseBody := "Hello Handler"
	handlerResponseStatus := 533

	for _, tc := range []struct {
		name        string
		middlewares []echo.MiddlewareFunc
		handler     func(*echo.Context) error
		test        func(t *testing.T, rec *httptest.ResponseRecorder, mt mocktracer.Tracer, err error)
	}{
		{
			// In this case the middleware we wrap aborts before the handler gets called.
			// We must check that the status code we retrieve is the one set by the middleware when erroring out.
			name: "middleware-first/middleware-aborts-before-handler",
			middlewares: []echo.MiddlewareFunc{
				Middleware(),
				func(_ echo.HandlerFunc) echo.HandlerFunc {
					return func(c *echo.Context) error {
						c.String(middlewareResponseStatus, middlewareResponseBody)
						return echo.NewHTTPError(middlewareResponseStatus, "middleware abort")
					}
				},
			},
			handler: func(*echo.Context) error {
				panic("unexpected control flow")
			},
			test: func(t *testing.T, rec *httptest.ResponseRecorder, mt mocktracer.Tracer, err error) {
				require.Error(t, err)
				e := err.(*echo.HTTPError)
				require.Equal(t, "middleware abort", e.Message)
				require.Equal(t, middlewareResponseStatus, e.Code)
				require.Equal(t, middlewareResponseStatus, rec.Code)
				require.Equal(t, middlewareResponseBody, rec.Body.String())

				spans := mt.FinishedSpans()
				require.Equal(t, 1, len(spans))
				status := spans[0].Tag(ext.HTTPCode).(string)
				require.Equal(t, status, fmt.Sprint(rec.Code))
			},
		},
		{
			// In this case the handler errors out.
			// We check that the status code read is the one set by said handler.
			name: "middleware-first/handler-aborts",
			middlewares: []echo.MiddlewareFunc{
				Middleware(),
				func(next echo.HandlerFunc) echo.HandlerFunc {
					return func(c *echo.Context) error {
						err := next(c)
						require.Error(t, err)
						return err
					}
				},
			},
			handler: func(c *echo.Context) error {
				c.String(handlerResponseStatus, handlerResponseBody)
				return echo.NewHTTPError(handlerResponseStatus, "handler abort")
			},
			test: func(t *testing.T, rec *httptest.ResponseRecorder, mt mocktracer.Tracer, err error) {
				require.Error(t, err)
				e := err.(*echo.HTTPError)
				require.Equal(t, "handler abort", e.Message)
				require.Equal(t, handlerResponseStatus, e.Code)
				require.Equal(t, handlerResponseStatus, rec.Code)
				require.Equal(t, handlerResponseBody, rec.Body.String())

				spans := mt.FinishedSpans()
				require.Equal(t, 1, len(spans))
				status := spans[0].Tag("http.status_code").(string)
				require.Equal(t, status, fmt.Sprint(rec.Code))
			},
		},
		{
			// In this case no errors occur, and we check that the retrieved status code is correct.
			name: "middleware-first/no-aborts",
			middlewares: []echo.MiddlewareFunc{
				Middleware(),
				func(next echo.HandlerFunc) echo.HandlerFunc {
					return func(c *echo.Context) error {
						err := c.String(middlewareResponseStatus, middlewareResponseBody)
						require.NoError(t, err)
						err = next(c)
						require.NoError(t, err)
						err = c.String(middlewareResponseStatus, middlewareResponseBody)
						require.NoError(t, err)
						return err
					}
				},
			},
			handler: func(c *echo.Context) error {
				return c.String(handlerResponseStatus, handlerResponseBody)
			},
			test: func(t *testing.T, rec *httptest.ResponseRecorder, mt mocktracer.Tracer, err error) {
				require.NoError(t, err)
				require.Equal(t, middlewareResponseStatus, rec.Code)
				require.Equal(t, middlewareResponseBody+handlerResponseBody+middlewareResponseBody, rec.Body.String())

				spans := mt.FinishedSpans()
				require.Equal(t, 1, len(spans))
				status := spans[0].Tag(ext.HTTPCode).(string)
				require.Equal(t, status, fmt.Sprint(rec.Code))
			},
		},
		{
			// In this case the middleware we wrap errors out after calling the handler.
			// We check that the status code we read is the one set by the middleware when erroring out.
			name: "middleware-first/middleware-aborts-after-handler",
			middlewares: []echo.MiddlewareFunc{
				Middleware(),
				func(next echo.HandlerFunc) echo.HandlerFunc {
					return func(c *echo.Context) error {
						err := next(c)
						require.NoError(t, err)
						err = c.String(middlewareResponseStatus, middlewareResponseBody)
						require.NoError(t, err)
						return echo.NewHTTPError(middlewareResponseStatus, "middleware abort")
					}
				},
			},
			handler: func(_ *echo.Context) error {
				return nil
			},
			test: func(t *testing.T, rec *httptest.ResponseRecorder, mt mocktracer.Tracer, err error) {
				require.Error(t, err)
				e := err.(*echo.HTTPError)
				require.Equal(t, "middleware abort", e.Message)
				require.Equal(t, middlewareResponseStatus, e.Code)
				require.Equal(t, middlewareResponseStatus, rec.Code)
				require.Equal(t, middlewareResponseBody, rec.Body.String())

				spans := mt.FinishedSpans()
				require.Equal(t, 1, len(spans))
				status := spans[0].Tag(ext.HTTPCode).(string)
				require.Equal(t, status, fmt.Sprint(rec.Code))
			},
		},
		{
			// This is the corner case where another middleware wraps ours meaning we can't control the status code
			// because it can be overwritten after our middleware.
			name: "middleware-after/middleware-aborts-after-next-handler",
			middlewares: []echo.MiddlewareFunc{
				func(next echo.HandlerFunc) echo.HandlerFunc {
					return func(c *echo.Context) error {
						err := next(c)
						require.NoError(t, err)
						err = c.String(middlewareResponseStatus, middlewareResponseBody)
						require.NoError(t, err)
						return echo.NewHTTPError(middlewareResponseStatus, "middleware abort")
					}
				},
				Middleware(),
			},
			handler: func(_ *echo.Context) error {
				// Do nothing so that the calling middleware can handle the response.
				return nil
			},
			test: func(t *testing.T, rec *httptest.ResponseRecorder, mt mocktracer.Tracer, err error) {
				require.Error(t, err)
				e := err.(*echo.HTTPError)
				require.Equal(t, "middleware abort", e.Message)
				require.Equal(t, middlewareResponseStatus, e.Code)
				require.Equal(t, middlewareResponseStatus, rec.Code)
				require.Equal(t, middlewareResponseBody, rec.Body.String())

				spans := mt.FinishedSpans()
				require.Equal(t, 1, len(spans))
			},
		},
		{
			// In this case the middleware that wraps ours errors out before calling it.
			// Check that no span is generated.
			name: "middleware-after/middleware-aborts-before-next-handler",
			middlewares: []echo.MiddlewareFunc{
				func(echo.HandlerFunc) echo.HandlerFunc {
					return func(c *echo.Context) error {
						err := c.String(middlewareResponseStatus, middlewareResponseBody)
						require.NoError(t, err)
						return echo.NewHTTPError(middlewareResponseStatus, "middleware abort")
					}
				},
				func(echo.HandlerFunc) echo.HandlerFunc {
					return func(_ *echo.Context) error {
						// Make sure echo doesn't call the next middleware when the
						// previous one returns an error.
						panic("unexpected control flow")
					}
				},
				Middleware(),
			},
			handler: func(*echo.Context) error {
				// Make sure echo doesn't call the handler when one of the
				// previous middlewares return an error.
				panic("unexpected control flow")
			},
			test: func(t *testing.T, rec *httptest.ResponseRecorder, mt mocktracer.Tracer, err error) {
				require.Error(t, err)
				e := err.(*echo.HTTPError)
				require.Equal(t, "middleware abort", e.Message)
				require.Equal(t, middlewareResponseStatus, e.Code)
				require.Equal(t, middlewareResponseStatus, rec.Code)
				require.Equal(t, middlewareResponseBody, rec.Body.String())

				// The middleware doesn't get executed, no span expected
				spans := mt.FinishedSpans()
				require.Equal(t, 0, len(spans))
			},
		},
		{
			// This is a special case where our middleware is wrapped but the error happens in the
			// handler and the status code doesn't change past our execution.
			name: "middleware-after/handler-aborts",
			middlewares: []echo.MiddlewareFunc{
				func(next echo.HandlerFunc) echo.HandlerFunc {
					return func(c *echo.Context) error {
						err := next(c)
						require.Error(t, err)
						return err
					}
				},
				Middleware(),
			},
			handler: func(c *echo.Context) error {
				err := c.String(handlerResponseStatus, handlerResponseBody)
				require.NoError(t, err)
				return echo.NewHTTPError(handlerResponseStatus, "handler abort")
			},
			test: func(t *testing.T, rec *httptest.ResponseRecorder, mt mocktracer.Tracer, err error) {
				require.Error(t, err)
				e := err.(*echo.HTTPError)
				require.Equal(t, "handler abort", e.Message)
				require.Equal(t, handlerResponseStatus, e.Code)
				require.Equal(t, handlerResponseStatus, rec.Code)
				require.Equal(t, handlerResponseBody, rec.Body.String())

				spans := mt.FinishedSpans()
				require.Equal(t, 1, len(spans))
				status := spans[0].Tag(ext.HTTPCode).(string)
				require.Equal(t, status, fmt.Sprint(rec.Code))
			},
		},
		{
			// This is a special case where our middleware is wrapped but no error occurs
			// and the status code doesn't change past our execution.
			name: "middleware-after/no-aborts",
			middlewares: []echo.MiddlewareFunc{
				func(next echo.HandlerFunc) echo.HandlerFunc {
					return func(c *echo.Context) error {
						err := c.String(middlewareResponseStatus, middlewareResponseBody)
						require.NoError(t, err)
						err = next(c)
						require.NoError(t, err)
						err = c.String(middlewareResponseStatus, middlewareResponseBody)
						require.NoError(t, err)
						return nil
					}
				},
				Middleware(),
			},
			handler: func(c *echo.Context) error {
				err := c.String(handlerResponseStatus, handlerResponseBody)
				require.NoError(t, err)
				return nil
			},
			test: func(t *testing.T, rec *httptest.ResponseRecorder, mt mocktracer.Tracer, err error) {
				require.NoError(t, err)
				require.Equal(t, middlewareResponseStatus, rec.Code)
				require.Equal(t, middlewareResponseBody+handlerResponseBody+middlewareResponseBody, rec.Body.String())

				spans := mt.FinishedSpans()
				require.Equal(t, 1, len(spans))
				status := spans[0].Tag(ext.HTTPCode).(string)
				require.Equal(t, status, fmt.Sprint(rec.Code))
			},
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			// Create a echo router
			router := echo.New()
			// Setup the middleware
			router.Use(tc.middlewares...)
			// Add the endpoint
			router.GET("/", tc.handler)

			// Perform the request and record the output
			rec := httptest.NewRecorder()
			req, _ := http.NewRequest("GET", "/", nil)
			var err error
			router.HTTPErrorHandler = func(_ *echo.Context, e error) {
				err = e
			}
			router.ServeHTTP(rec, req)
			// Check the request was performed as expected
			tc.test(t, rec, mt, err)
		})
	}
}

// Test that IP blocking works by using custom rules/rules data
func TestBlocking(t *testing.T) {
	t.Setenv("DD_APPSEC_RULES", "../../../internal/appsec/testdata/blocking.json")

	testutils.StartAppSec(t)

	// Start and trace an HTTP server
	e := Wrap(echo.New())
	e.Any("/ip", func(c *echo.Context) error {
		return c.String(http.StatusOK, "Hello World!\n")
	})
	e.Any("/user", func(c *echo.Context) error {
		userID := c.Request().Header.Get("user-id")
		if err := pappsec.SetUser(c.Request().Context(), userID); err != nil {
			return err
		}
		return c.String(http.StatusOK, "Hello, "+userID)
	})
	e.Any("/body", func(c *echo.Context) error {
		type body struct {
			Name string `json:"name"`
		}
		var b body
		if err := c.Bind(&b); err != nil {
			return err
		}
		return c.String(http.StatusOK, "Hello, "+b.Name)
	})
	srv := httptest.NewServer(e)
	defer srv.Close()

	for _, tc := range []struct {
		name        string
		endpoint    string
		headers     map[string]string
		body        string
		shouldBlock bool
	}{
		{
			name:        "ip/block",
			endpoint:    "/ip",
			headers:     map[string]string{"x-forwarded-for": "1.2.3.4"},
			shouldBlock: true,
		},
		{
			name:     "ip/no-block",
			endpoint: "/ip",
			headers:  map[string]string{"x-forwarded-for": "1.2.3.5"},
		},
		{
			name:        "user/block",
			endpoint:    "/user",
			headers:     map[string]string{"user-id": "blocked-user-1"},
			shouldBlock: true,
		},
		{
			name:     "user/no-block",
			endpoint: "/user",
			headers:  map[string]string{"user-id": "legit-user-1"},
		},
		{
			name:     "body/block",
			endpoint: "/body",
			body:     `{"name":"$globals"}`,
			headers: map[string]string{
				"Content-Type": "application/json",
			},
			shouldBlock: true,
		},
		{
			name:     "body/no-block",
			endpoint: "/body",
			body:     `{"name":"legit"}`,
			headers: map[string]string{
				"Content-Type": "application/json",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			var bodyReader io.Reader
			if tc.body != "" {
				bodyReader = strings.NewReader(tc.body)
			}

			req, err := http.NewRequest("POST", srv.URL+tc.endpoint, bodyReader)
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			require.NoError(t, err)
			res, err := srv.Client().Do(req)
			require.NoError(t, err)
			defer res.Body.Close()
			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)

			if tc.shouldBlock {
				require.Equal(t, http.StatusForbidden, res.StatusCode)
				require.Equal(t, spans[0].Tag("appsec.blocked"), "true")
			} else {
				require.Equal(t, http.StatusOK, res.StatusCode)
				require.NotContains(t, spans[0].Tags(), "appsec.blocked")
			}
			require.Equal(t, spans[0].Tag("http.status_code"), fmt.Sprintf("%d", res.StatusCode))

		})
	}
}

func TestOnAddRoute(t *testing.T) {
	t.Run("DD_API_SECURITY_ENDPOINT_COLLECTION_ENABLED=false", func(t *testing.T) {
		t.Setenv("DD_API_SECURITY_ENDPOINT_COLLECTION_ENABLED", "false")

		e := Wrap(echo.New())

		telemetry := testutils.StartTelemetryRecorder(t)

		e.Any("/ping", func(c *echo.Context) error { return errors.ErrUnsupported })
		e.Group("/test").GET("/:id", func(c *echo.Context) error { return errors.ErrUnsupported })

		assert.Nil(t, telemetry.AppEndpoints)
	})

	t.Run("DD_API_SECURITY_ENDPOINT_COLLECTION_ENABLED=true", func(t *testing.T) {
		t.Setenv("DD_API_SECURITY_ENDPOINT_COLLECTION_ENABLED", "true") // Default value

		e := Wrap(echo.New())

		telemetry := testutils.StartTelemetryRecorder(t)

		e.Any("/ping", func(c *echo.Context) error { return errors.ErrUnsupported })
		e.Group("/test").GET("/:id", func(c *echo.Context) error { return errors.ErrUnsupported })

		// In echo v5, Any() registers a single route with the special method "echo_route_any"
		// instead of individual routes per HTTP method like in v4.
		expectedRoutes := make(map[string][]instrumentation.AppEndpointAttributes, 2)
		expectedRoutes[echo.RouteAny+" /ping"] = []instrumentation.AppEndpointAttributes{{
			Kind:     "REST",
			Method:   echo.RouteAny,
			Path:     "/ping",
			Metadata: map[string]any{"component": instrumentation.PackageLabstackEchoV5},
		}}
		expectedRoutes["GET /test/:id"] = []instrumentation.AppEndpointAttributes{{
			Kind:     "REST",
			Method:   "GET",
			Path:     "/test/:id",
			Metadata: map[string]any{"component": instrumentation.PackageLabstackEchoV5},
		}}
		assert.Equal(t, map[string]map[string][]instrumentation.AppEndpointAttributes{"http.request": expectedRoutes}, telemetry.AppEndpoints)
	})
}

// TestAppSecDispatchesCustomHTTPErrorHandler verifies that, when a handler
// returns a non-blocking error under AppSec, the user-configured
// echo.Echo.HTTPErrorHandler is invoked from the AppSec middleware so custom
// error renderers are honored (regression coverage for the dispatch path
// introduced when c.Error() was removed in echo v5).
func TestAppSecDispatchesCustomHTTPErrorHandler(t *testing.T) {
	testutils.StartAppSec(t)

	const wantBody = "custom-error-renderer\n"
	var called int

	e := Wrap(echo.New())
	e.HTTPErrorHandler = func(c *echo.Context, _ error) {
		called++
		// Mirror the convention used by echo.DefaultHTTPErrorHandler: do not
		// write again if the response is already committed (echo may invoke
		// HTTPErrorHandler a second time after we return the wrapped error
		// from the middleware chain).
		if r, err := echo.UnwrapResponse(c.Response()); err == nil && r.Committed {
			return
		}
		_ = c.String(http.StatusInternalServerError, wantBody)
	}
	e.GET("/err", func(_ *echo.Context) error {
		return errors.New("boom")
	})

	srv := httptest.NewServer(e)
	defer srv.Close()

	res, err := srv.Client().Get(srv.URL + "/err")
	require.NoError(t, err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)

	require.Equal(t, http.StatusInternalServerError, res.StatusCode)
	require.Equal(t, wantBody, string(body), "response must be rendered by the user's HTTPErrorHandler")
	require.GreaterOrEqual(t, called, 1, "custom HTTPErrorHandler must be invoked at least once")
}

// TestAppSecRequestLocalHandler checks that the AppSec wrapper the middleware
// adds to the handler stays local to each request. echo builds the middleware chain once, so all requests share the handler it returns. Adding it to the
// shared handler makes concurrent requests race on it, which -race reports.
func TestAppSecRequestLocalHandler(t *testing.T) {
	testutils.StartAppSec(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	e := Wrap(echo.New())
	e.GET("/:param", func(c *echo.Context) error {
		return c.String(http.StatusOK, "ok")
	})
	srv := httptest.NewServer(e)
	defer srv.Close()

	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			res, err := srv.Client().Get(srv.URL + "/hello")
			if !assert.NoError(t, err) {
				return
			}
			defer res.Body.Close()
			assert.Equal(t, http.StatusOK, res.StatusCode)
		})
	}
	wg.Wait()
	assert.Len(t, mt.FinishedSpans(), 50)
}

// TestAppSecNormalizedRouteRouterMiss checks that the 405 and the OPTIONS answer
// of the echo router, for a path whose route has another method, get the route
// of that path, unless the routes of the path name their parameters differently.
// A path without a route gets no normalized route. A repeated parameter name
// keeps its name.
func TestAppSecNormalizedRouteRouterMiss(t *testing.T) {
	t.Setenv("DD_API_SECURITY_ENABLED", "true")
	testutils.StartAppSec(t)

	e := Wrap(echo.New())
	ok := func(c *echo.Context) error { return c.String(http.StatusOK, "ok") }
	e.GET("/jobs/:id", ok)
	e.GET("/tasks/:id", ok)
	e.PUT("/tasks/:taskID", ok)
	// echo adds the "/" that the route lacks, but lists the route as written.
	e.GET("relative/:old", ok)
	e.PUT("/relative/:id", ok)
	// echo reads "\f" as part of the parameter name.
	e.GET("/names/:old\\field", ok)
	e.PUT("/names/:id", ok)
	e.GET("/a/:id/b/:id", ok)
	// An escaped ":" is static text, and a static route can match the text of a
	// parameter route.
	e.GET("/jobs\\:queue/:id", ok)
	e.GET("/sib/:id", ok)
	e.GET("/sib/\\:id", ok)
	e.GET("/actions/build\\:start", ok)
	e.GET("/t/:a\\:b:c", ok)
	e.PUT("/t/:x\\:y:z", ok)
	for _, tc := range []struct {
		method, target string
		status         int
		want           string // empty: no tag
	}{
		{http.MethodGet, "/jobs/7", http.StatusOK, "/jobs/{id}"},
		{http.MethodPost, "/jobs/7", http.StatusMethodNotAllowed, "/jobs/{id}"},
		{http.MethodOptions, "/jobs/7", http.StatusNoContent, "/jobs/{id}"},
		{http.MethodGet, "/nope/7", http.StatusNotFound, ""},
		{http.MethodPost, "/tasks/7", http.StatusMethodNotAllowed, ""},
		{http.MethodPut, "/tasks/7", http.StatusOK, "/tasks/{taskID}"},
		{http.MethodPost, "/relative/7", http.StatusMethodNotAllowed, ""},
		{http.MethodOptions, "/relative/7", http.StatusNoContent, ""},
		{http.MethodPost, "/names/7", http.StatusMethodNotAllowed, ""},
		{http.MethodOptions, "/names/7", http.StatusNoContent, ""},
		{http.MethodGet, "/a/one/b/two", http.StatusOK, "/a/{id}/b/{id}"},
		{http.MethodPost, "/jobs:queue/7", http.StatusMethodNotAllowed, "/jobs%3Aqueue/{id}"},
		{http.MethodOptions, "/jobs:queue/7", http.StatusNoContent, "/jobs%3Aqueue/{id}"},
		{http.MethodPost, "/sib/7", http.StatusMethodNotAllowed, "/sib/{id}"},
		{http.MethodPost, "/actions/build:start", http.StatusMethodNotAllowed, "/actions/build%3Astart"},
		{http.MethodPost, "/t/value", http.StatusMethodNotAllowed, ""},
	} {
		mt := mocktracer.Start()
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.target, nil))
		spans := mt.FinishedSpans()
		mt.Stop()
		require.Equal(t, tc.status, rec.Code, tc.method+" "+tc.target)
		require.Len(t, spans, 1, tc.method+" "+tc.target)
		if tc.want == "" {
			assert.Nil(t, spans[0].Tag("_dd.appsec.normalized_route"), tc.method+" "+tc.target)
		} else {
			assert.Equal(t, tc.want, spans[0].Tag("_dd.appsec.normalized_route"), tc.method+" "+tc.target)
		}
	}

	// A route removed after the router answered the request: its method no longer
	// finds the path, which cannot be confirmed.
	removed := echo.New()
	removed.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			if c.Request().Method == http.MethodPost {
				require.NoError(t, removed.Router().Remove(http.MethodGet, "/race/:id"))
			}
			return next(c)
		}
	}, Middleware())
	removed.GET("/race/:id", ok)
	removed.PUT("/race/:raceID", ok)
	mt := mocktracer.Start()
	rec := httptest.NewRecorder()
	removed.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/race/7", nil))
	spans := mt.FinishedSpans()
	mt.Stop()
	require.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	require.Len(t, spans, 1)
	assert.Nil(t, spans[0].Tag("_dd.appsec.normalized_route"))

	// A middleware changes the path of the request after routing: the router
	// checks the path of the route.
	stripped := echo.New()
	stripped.Use(echo.WrapMiddleware(func(next http.Handler) http.Handler { return http.StripPrefix("/api", next) }), Middleware())
	stripped.GET("/api/jobs/:id", func(c *echo.Context) error { return c.String(http.StatusOK, "ok") })
	stripped.GET("/api/q\\:x/:id", func(c *echo.Context) error { return c.String(http.StatusOK, "ok") })
	for _, tc := range []struct {
		method, target string
		status         int
		want           string
	}{
		{http.MethodGet, "/api/jobs/7", http.StatusOK, "/api/jobs/{id}"},
		{http.MethodPost, "/api/jobs/7", http.StatusMethodNotAllowed, "/api/jobs/{id}"},
		{http.MethodOptions, "/api/jobs/7", http.StatusNoContent, "/api/jobs/{id}"},
		{http.MethodPost, "/api/q:x/7", http.StatusMethodNotAllowed, "/api/q%3Ax/{id}"},
	} {
		mt := mocktracer.Start()
		rec := httptest.NewRecorder()
		stripped.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.target, nil))
		spans := mt.FinishedSpans()
		mt.Stop()
		require.Equal(t, tc.status, rec.Code, tc.method+" "+tc.target)
		require.Len(t, spans, 1, tc.method+" "+tc.target)
		assert.Equal(t, tc.want, spans[0].Tag("_dd.appsec.normalized_route"), tc.method+" "+tc.target)
	}
}
