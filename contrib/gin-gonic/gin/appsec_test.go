// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023 Datadog, Inc.

package gin

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/appsec"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"
)

func TestAppSec(t *testing.T) {
	testutils.StartAppSec(t)

	r := gin.New()
	r.Use(Middleware("appsec"))
	r.Any("/lfi/*allPaths", func(c *gin.Context) {
		c.String(200, "Hello World!\n")
	})
	r.Any("/path0.0/:myPathParam0/path0.1/:myPathParam1/path0.2/:myPathParam2/path0.3/*param3", func(c *gin.Context) {
		c.String(200, "Hello Params!\n")
	})
	r.Any("/body", func(c *gin.Context) {
		appsec.MonitorParsedHTTPBody(c.Request.Context(), "$globals")
		c.String(200, "Hello Body!\n")
	})
	r.Any("/response-body", func(c *gin.Context) {
		body := map[string]string{"hello": "world"}
		appsec.MonitorHTTPResponseBody(c.Request.Context(), body)
		c.JSON(200, body)
	})

	srv := httptest.NewServer(r)
	defer srv.Close()

	t.Run("request-uri", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		// Send an LFI attack (according to appsec rule id crs-930-110)
		req, err := http.NewRequest("POST", srv.URL+"/lfi/../../../secret.txt", nil)
		if err != nil {
			panic(err)
		}
		res, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		// Check that the server behaved as intended
		require.Equal(t, http.StatusOK, res.StatusCode)
		b, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.Equal(t, "Hello World!\n", string(b))
		// The span should contain the security event
		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)

		// The first 301 redirection should contain the attack via the request uri
		event := finished[0].Tag("_dd.appsec.json").(string)
		require.NotNil(t, event)
		require.True(t, strings.Contains(event, "server.request.uri.raw"))
		require.True(t, strings.Contains(event, "crs-930-110"))
	})

	// Test a security scanner attack via path parameters
	t.Run("path-params", func(t *testing.T) {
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
		require.Equal(t, "Hello Params!\n", string(b))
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

	t.Run("status-code", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		req, err := http.NewRequest("POST", srv.URL+"/etc/", nil)
		if err != nil {
			panic(err)
		}
		res, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		require.Equal(t, 404, res.StatusCode)

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)
		event := finished[0].Tag("_dd.appsec.json").(string)
		require.NotNil(t, event)
		require.True(t, strings.Contains(event, "server.response.status"))
		require.True(t, strings.Contains(event, "nfd-000-001"))

	})

	t.Run("SDK", func(t *testing.T) {
		// Test a PHP injection attack via request parsed body
		t.Run("parsed-body", func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			req, err := http.NewRequest("POST", srv.URL+"/body", nil)
			require.NoError(t, err)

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

		t.Run("response-body", func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			req, err := http.NewRequest("GET", srv.URL+"/response-body", nil)
			require.NoError(t, err)

			res, err := srv.Client().Do(req)
			require.NoError(t, err)
			defer res.Body.Close()

			// Check that the handler was properly called
			b, err := io.ReadAll(res.Body)
			require.NoError(t, err)
			require.Equal(t, `{"hello":"world"}`, string(b))

			// Verify the WAF has indeed been able to see the response body, which means it produced the
			// response body schema derivative.
			finished := mt.FinishedSpans()
			require.Len(t, finished, 1)
			require.Equal(t, `[{"hello":[8]}]`, finished[0].Tag("_dd.appsec.s.res.body"))
		})
	})
}

func TestControlFlow(t *testing.T) {
	testutils.StartAppSec(t)
	middlewareResponseBody := "Hello Middleware"
	middlewareResponseStatus := 433
	handlerResponseBody := "Hello Handler"
	handlerResponseStatus := 533

	for _, tc := range []struct {
		name        string
		middlewares []gin.HandlerFunc
		handler     func(*gin.Context)
		test        func(t *testing.T, rec *httptest.ResponseRecorder, mt mocktracer.Tracer)
	}{
		{
			name: "middleware-first/middleware-aborts-before-handler",
			middlewares: []gin.HandlerFunc{
				Middleware("appsec"),
				func(c *gin.Context) {
					c.String(middlewareResponseStatus, middlewareResponseBody)
					c.Abort()
				},
			},
			handler: func(*gin.Context) {
				panic("unexpected control flow")
			},
			test: func(t *testing.T, rec *httptest.ResponseRecorder, mt mocktracer.Tracer) {
				require.Equal(t, middlewareResponseStatus, rec.Code)
				require.Equal(t, middlewareResponseBody, rec.Body.String())
				spans := mt.FinishedSpans()
				require.Len(t, spans, 1)
				status := spans[0].Tag(ext.HTTPCode).(string)
				require.Equal(t, status, fmt.Sprint(rec.Code))
			},
		},
		{
			name: "middleware-first/handler-aborts",
			middlewares: []gin.HandlerFunc{
				Middleware("appsec"),
				func(c *gin.Context) {
					c.Next()
					if !c.IsAborted() {
						panic("unexpected flow")
					}
				},
			},
			handler: func(c *gin.Context) {
				c.String(handlerResponseStatus, handlerResponseBody)
				c.Abort()
			},
			test: func(t *testing.T, rec *httptest.ResponseRecorder, mt mocktracer.Tracer) {
				require.Equal(t, handlerResponseStatus, rec.Code)
				require.Equal(t, handlerResponseBody, rec.Body.String())
				spans := mt.FinishedSpans()
				require.Len(t, spans, 1)
				status := spans[0].Tag(ext.HTTPCode).(string)
				require.Equal(t, status, fmt.Sprint(rec.Code))
			},
		},
		{
			name: "middleware-first/no-aborts",
			middlewares: []gin.HandlerFunc{
				Middleware("appsec"),
				func(c *gin.Context) {
					c.String(middlewareResponseStatus, middlewareResponseBody)
					c.Next()
					c.String(middlewareResponseStatus, middlewareResponseBody)
				},
			},
			handler: func(c *gin.Context) {
				c.String(handlerResponseStatus, handlerResponseBody)
			},
			test: func(t *testing.T, rec *httptest.ResponseRecorder, mt mocktracer.Tracer) {
				require.Equal(t, middlewareResponseStatus, rec.Code)
				require.Equal(t, middlewareResponseBody+handlerResponseBody+middlewareResponseBody, rec.Body.String())
				spans := mt.FinishedSpans()
				require.Len(t, spans, 1)
				status := spans[0].Tag(ext.HTTPCode).(string)
				require.Equal(t, status, fmt.Sprint(rec.Code))
			},
		},
		{
			name: "middleware-first/middleware-aborts-after-handler",
			middlewares: []gin.HandlerFunc{
				Middleware("appsec"),
				func(c *gin.Context) {
					c.Next()
					c.String(middlewareResponseStatus, middlewareResponseBody)
					c.Abort()
				},
			},
			handler: func(_ *gin.Context) {
				// Do nothing so that the calling middleware can handle the response.
			},
			test: func(t *testing.T, rec *httptest.ResponseRecorder, mt mocktracer.Tracer) {
				require.Equal(t, middlewareResponseStatus, rec.Code)
				require.Equal(t, middlewareResponseBody, rec.Body.String())
				spans := mt.FinishedSpans()
				require.Len(t, spans, 1)
				status := spans[0].Tag(ext.HTTPCode).(string)
				require.Equal(t, status, fmt.Sprint(rec.Code))
			},
		},
		{
			name: "middleware-after/middleware-aborts-before-next-handler",
			middlewares: []gin.HandlerFunc{
				func(c *gin.Context) {
					c.String(middlewareResponseStatus, middlewareResponseBody)
					c.Abort()
				},
				func(*gin.Context) {
					// Make sure gin doesn't call the next middleware when the previous
					// one aborts.
					panic("unexpected control flow")
				},
				Middleware("appsec"),
			},
			handler: func(*gin.Context) {
				panic("unexpected control flow")
			},
			test: func(t *testing.T, rec *httptest.ResponseRecorder, mt mocktracer.Tracer) {
				require.Equal(t, middlewareResponseStatus, rec.Code)
				require.Equal(t, middlewareResponseBody, rec.Body.String())
				spans := mt.FinishedSpans()
				require.Empty(t, spans)
			},
		},
		{
			name: "middleware-after/no-aborts",
			middlewares: []gin.HandlerFunc{
				func(c *gin.Context) {
					c.String(middlewareResponseStatus, middlewareResponseBody)
					c.Next()
				},
				Middleware("appsec"),
			},
			handler: func(c *gin.Context) {
				c.String(handlerResponseStatus, handlerResponseBody)
			},
			test: func(t *testing.T, rec *httptest.ResponseRecorder, mt mocktracer.Tracer) {
				require.Equal(t, middlewareResponseStatus, rec.Code)
				require.Equal(t, middlewareResponseBody+handlerResponseBody, rec.Body.String())
				spans := mt.FinishedSpans()
				require.Len(t, spans, 1)
				status := spans[0].Tag(ext.HTTPCode).(string)
				require.Equal(t, fmt.Sprint(middlewareResponseStatus), status)
			},
		},
		{
			name: "middleware-after/handler-aborts",
			middlewares: []gin.HandlerFunc{
				func(c *gin.Context) {
					c.Next()
					if !c.IsAborted() {
						panic("unexpected control flow")
					}
				},
				Middleware("appsec"),
			},
			handler: func(c *gin.Context) {
				c.String(handlerResponseStatus, handlerResponseBody)
				c.Abort()
			},
			test: func(t *testing.T, rec *httptest.ResponseRecorder, mt mocktracer.Tracer) {
				require.Equal(t, handlerResponseStatus, rec.Code)
				require.Equal(t, handlerResponseBody, rec.Body.String())
				spans := mt.FinishedSpans()
				require.Len(t, spans, 1)
				status := spans[0].Tag(ext.HTTPCode).(string)
				require.Equal(t, status, fmt.Sprint(rec.Code))
			},
		},
		{
			name: "middleware-after/middleware-aborts-after-next-handler",
			middlewares: []gin.HandlerFunc{
				func(c *gin.Context) {
					c.Next()
					if !c.IsAborted() {
						panic("unexpected control flow")
					}
				},
				func(c *gin.Context) {
					c.Next()
					c.String(middlewareResponseStatus, middlewareResponseBody)
					c.Abort()
				},
				Middleware("appsec"),
			},
			handler: func(*gin.Context) {
				// Do nothing so that the calling middleware can handle the response.
			},
			test: func(t *testing.T, rec *httptest.ResponseRecorder, mt mocktracer.Tracer) {
				require.Equal(t, middlewareResponseStatus, rec.Code)
				require.Equal(t, middlewareResponseBody, rec.Body.String())
				spans := mt.FinishedSpans()
				require.Len(t, spans, 1)
				// Status code is set after AppSec middleware meaning we can't assert anything else
			},
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			// Create a Gin router
			router := gin.New()
			// Setup the middleware
			router.Use(tc.middlewares...)
			// Add the endpoint
			router.GET("/", tc.handler)

			// Perform the request and record the output
			rec := httptest.NewRecorder()
			req, _ := http.NewRequest("GET", "/", nil)
			router.ServeHTTP(rec, req)

			// Check the request was performed as expected
			tc.test(t, rec, mt)
		})
	}
}

// Test that IP blocking works by using custom rules/rules data
func TestBlocking(t *testing.T) {
	t.Setenv("DD_APPSEC_RULES", "../../../internal/appsec/testdata/blocking.json")

	testutils.StartAppSec(t)

	r := gin.New()
	r.Use(Middleware("appsec"))
	r.Any("/test", func(c *gin.Context) {
		c.String(200, "Hello World!\n")
	})
	r.Any("/body", func(c *gin.Context) {
		var body struct {
			Name string `json:"name"`
		}
		if err := c.Bind(&body); err != nil {
			c.AbortWithError(400, err) // Should be ignored
			return
		}
		c.String(200, "Hello %s!\n", body.Name)
	})
	srv := httptest.NewServer(r)
	defer srv.Close()

	t.Run("block", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		req, err := http.NewRequest("POST", srv.URL+"/test", nil)
		if err != nil {
			panic(err)
		}
		// Hardcoded IP header holding an IP that is blocked
		req.Header.Set("x-forwarded-for", "1.2.3.4")
		res, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer res.Body.Close()

		// Check that the request was blocked
		b, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.NotContains(t, string(b), "Hello World!\n")
		require.Equal(t, 403, res.StatusCode)
	})

	t.Run("body-block", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		req, err := http.NewRequest("POST", srv.URL+"/body", strings.NewReader(`{"name":"$globals"}`))
		if err != nil {
			panic(err)
		}
		req.Header.Set("Content-Type", "application/json")
		// Hardcoded IP header holding an IP that is blocked
		res, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer res.Body.Close()

		// Check that the request was blocked
		b, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.NotContains(t, string(b), "Hello")
		require.Equal(t, 403, res.StatusCode)
	})

	t.Run("no-block", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		req1, err := http.NewRequest("POST", srv.URL+"/test", nil)
		if err != nil {
			panic(err)
		}
		req2, err := http.NewRequest("POST", srv.URL+"/test", nil)
		if err != nil {
			panic(err)
		}
		req2.Header.Set("x-forwarded-for", "1.2.3.5")
		req3, err := http.NewRequest("POST", srv.URL+"/body", strings.NewReader(`{"name":"toto"}`))
		if err != nil {
			panic(err)
		}
		req3.Header.Set("Content-Type", "application/json")

		for _, r := range []*http.Request{req1, req2, req3} {
			res, err := srv.Client().Do(r)
			require.NoError(t, err)
			defer res.Body.Close()
			// Check that the request was not blocked
			b, err := io.ReadAll(res.Body)
			require.NoError(t, err)
			require.Contains(t, string(b), "Hello")
		}
	})
}

func TestAppSecPanic(t *testing.T) {
	testutils.StartAppSec(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	// With AppSec on the handler chain runs inside useAppSec, so a panic there
	// must still be seen by the middleware and reported as a 500.
	router := gin.New()
	router.Use(gin.Recovery())
	router.Use(Middleware("appsec"))
	router.GET("/boom", func(*gin.Context) {
		panic("boom")
	})

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/boom", nil))
	require.Equal(t, http.StatusInternalServerError, w.Code)

	spans := mt.FinishedSpans()
	require.Len(t, spans, 1)
	require.Equal(t, "500", spans[0].Tag(ext.HTTPCode))
	require.Equal(t, "handler panicked", spans[0].Tag(ext.ErrorMsg))
}

// TestHidesEscapedColon checks that a route that gin reports with more ":name"
// than gin bound name, as gin (v1.11+) reports an escaped "\:", is not reported.
func TestHidesEscapedColon(t *testing.T) {
	for _, tc := range []struct {
		route  string
		params gin.Params
		want   bool
	}{
		{"/build:id/:id", gin.Params{{Key: "id", Value: "sample"}}, true},
		{"/d/:id/:id", gin.Params{{Key: "id", Value: "1"}, {Key: "id", Value: "2"}}, false},
		{"/actions/build:start", nil, false},
		{"/users/:id", gin.Params{{Key: "id", Value: "1"}}, false},
		{"/a:b/:id", gin.Params{{Key: "id", Value: "1"}}, false},
		{"/build:id/:id/*rest", gin.Params{{Key: "id", Value: "x"}, {Key: "rest", Value: "/y"}}, true},
		{"/build:id/*id", gin.Params{{Key: "id", Value: "/y"}}, true},
		{"/files/:dir/*path", gin.Params{{Key: "dir", Value: "a"}, {Key: "path", Value: "/b"}}, false},
		{"/d/:id/:id/*rest", gin.Params{{Key: "id", Value: "1"}, {Key: "id", Value: "2"}, {Key: "rest", Value: "/z"}}, false},
	} {
		require.Equal(t, tc.want, hidesEscapedColon(tc.route, tc.params), tc.route)
	}
}
