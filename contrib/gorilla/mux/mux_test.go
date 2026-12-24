// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package mux

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	pappsec "github.com/DataDog/dd-trace-go/v2/appsec"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/httptrace"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"

	gorillamux "github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHttpTracer(t *testing.T) {
	for _, ht := range []struct {
		name         string
		code         int
		method       string
		url          string
		wantResource string
		wantErr      string
		wantRoute    string
	}{
		{
			name:         "200",
			code:         http.StatusOK,
			method:       "GET",
			url:          "/200",
			wantResource: "GET /200",
			wantRoute:    "/200",
		},
		{
			name:         "users/{id}",
			code:         http.StatusOK,
			method:       "GET",
			url:          "/users/123",
			wantResource: "GET /users/{id}",
			wantRoute:    "/users/{id}",
		},
		{
			name:         "404",
			code:         http.StatusNotFound,
			method:       "GET",
			url:          "/not_a_real_route",
			wantResource: "GET unknown",
			wantRoute:    "",
		},
		{
			name:         "405",
			code:         http.StatusMethodNotAllowed,
			method:       "POST",
			url:          "/405",
			wantResource: "POST unknown",
			wantRoute:    "",
		},
		{
			name:         "500",
			code:         http.StatusInternalServerError,
			method:       "GET",
			url:          "/500",
			wantResource: "GET /500",
			wantErr:      "500: Internal Server Error",
			wantRoute:    "/500",
		},
	} {
		t.Run(ht.name, func(t *testing.T) {
			assert := assert.New(t)
			mt := mocktracer.Start()
			defer mt.Stop()
			codeStr := strconv.Itoa(ht.code)

			// Send and verify a request
			r := httptest.NewRequest(ht.method, ht.url, nil)
			w := httptest.NewRecorder()
			router().ServeHTTP(w, r)
			assert.Equal(ht.code, w.Code)
			assert.Equal(codeStr+"!\n", w.Body.String())

			spans := mt.FinishedSpans()
			assert.Equal(1, len(spans))

			s := spans[0]
			assert.Equal("http.request", s.OperationName())
			assert.Equal("my-service", s.Tag(ext.ServiceName))
			assert.Equal(codeStr, s.Tag(ext.HTTPCode))
			assert.Equal(ht.method, s.Tag(ext.HTTPMethod))
			assert.Equal("http://example.com"+ht.url, s.Tag(ext.HTTPURL))
			assert.Equal(ht.wantResource, s.Tag(ext.ResourceName))
			assert.Equal(ext.SpanKindServer, s.Tag(ext.SpanKind))
			assert.Equal("gorilla/mux", s.Tag(ext.Component))
			assert.Equal(string(instrumentation.PackageGorillaMux), s.Integration())
			if ht.wantRoute != "" {
				assert.Equal(ht.wantRoute, s.Tag(ext.HTTPRoute))
			} else {
				assert.NotContains(s.Tags(), ext.HTTPRoute)
			}

			if ht.wantErr != "" {
				assert.Equal(ht.wantErr, s.Tag(ext.ErrorMsg))
			}
		})
	}
}

func TestDomain(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()
	mux := NewRouter(WithService("my-service"))
	mux.Handle("/200", okHandler()).Host("localhost")
	r := httptest.NewRequest("GET", "http://localhost/200", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)

	spans := mt.FinishedSpans()
	assert.Equal(1, len(spans))
	assert.Equal("localhost", spans[0].Tag("mux.host"))
}

func TestWithHeaderTags(t *testing.T) {
	setupReq := func(opts ...RouterOption) *http.Request {
		mux := NewRouter(opts...)
		mux.Handle("/test", okHandler())

		r := httptest.NewRequest("GET", "/test", nil)
		r.Header.Set("h!e@a-d.e*r", "val")
		r.Header.Add("h!e@a-d.e*r", "val2")
		r.Header.Set("2header", "2val")
		r.Header.Set("3header", "3val")
		mux.ServeHTTP(httptest.NewRecorder(), r)
		return r
	}
	t.Run("default-off", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		htArgs := []string{"h!e@a-d.e*r", "2header", "3header"}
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

func TestWithQueryParams(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()
	mux := NewRouter(WithQueryParams())
	mux.Handle("/200", okHandler()).Host("localhost")
	r := httptest.NewRequest("GET", "http://localhost/200?token=value&id=3&name=5", nil)

	mux.ServeHTTP(httptest.NewRecorder(), r)

	assert.Equal("http://localhost/200?<redacted>&id=3&name=5", mt.FinishedSpans()[0].Tags()[ext.HTTPURL])
}

func TestWithStatusCheck(t *testing.T) {
	for _, ht := range []struct {
		name          string
		hasErr        bool
		isStatusError func(statusCode int) bool
	}{
		{
			name:          "without-statuscheck",
			hasErr:        true,
			isStatusError: nil,
		},
		{
			name:          "with-statuscheck",
			hasErr:        false,
			isStatusError: func(_ int) bool { return false },
		},
	} {
		t.Run(ht.name, func(t *testing.T) {
			assert := assert.New(t)
			mt := mocktracer.Start()
			defer mt.Stop()

			r := httptest.NewRequest("GET", "/500", nil)
			w := httptest.NewRecorder()
			mux := NewRouter(WithStatusCheck(ht.isStatusError))
			mux.Handle("/500", errorHandler(http.StatusInternalServerError))
			mux.ServeHTTP(w, r)
			assert.Equal(http.StatusInternalServerError, w.Code)

			spans := mt.FinishedSpans()
			assert.Equal(1, len(spans))

			s := spans[0]
			_, ok := s.Tag(ext.ErrorMsg).(string)
			assert.Equal(ht.hasErr, ok)
		})
	}
}

func TestSpanOptions(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()
	mux := NewRouter(WithSpanOptions(tracer.Tag(ext.ManualKeep, true)))
	mux.Handle("/200", okHandler()).Host("localhost")
	r := httptest.NewRequest("GET", "http://localhost/200", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)

	spans := mt.FinishedSpans()
	assert.Equal(1, len(spans))
	assert.Equal(float64(2), spans[0].Tag("_sampling_priority_v1"))
}

func TestNoDebugStack(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()
	mux := NewRouter(NoDebugStack())
	mux.Handle("/500", errorHandler(http.StatusInternalServerError)).Host("localhost")
	r := httptest.NewRequest("GET", "http://localhost/500", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	assert.Equal(http.StatusInternalServerError, w.Code)
	spans := mt.FinishedSpans()
	assert.Equal(1, len(spans))
	s := spans[0]
	assert.Equal(s.Tags()[ext.ErrorMsg], "500: Internal Server Error")
	assert.Empty(spans[0].Tags()[ext.ErrorStack])
}

// TestImplementingMethods is a regression tests asserting that all the mux.Router methods
// returning the router will return the modified traced version of it and not the original
// router.
func TestImplementingMethods(_ *testing.T) {
	r := NewRouter()
	_ = (*Router)(r.StrictSlash(false))
	_ = (*Router)(r.SkipClean(false))
	_ = (*Router)(r.UseEncodedPath())
}

func TestAnalyticsSettings(t *testing.T) {
	assertRate := func(t *testing.T, mt mocktracer.Tracer, rate interface{}, opts ...RouterOption) {
		mux := NewRouter(opts...)
		mux.Handle("/200", okHandler()).Host("localhost")
		r := httptest.NewRequest("GET", "http://localhost/200", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)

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

func TestIgnoreRequestOption(t *testing.T) {
	tests := []struct {
		url       string
		spanCount int
	}{
		{
			url:       "/skip",
			spanCount: 0,
		},
		{
			url:       "/200",
			spanCount: 1,
		},
	}
	mux := NewRouter(WithIgnoreRequest(func(req *http.Request) bool {
		return req.URL.Path == "/skip"
	}))
	mux.Handle("/skip", okHandler()).Host("localhost")
	mux.Handle("/200", okHandler()).Host("localhost")

	for _, test := range tests {
		t.Run(test.url, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			r := httptest.NewRequest("GET", "http://localhost"+test.url, nil)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)

			spans := mt.FinishedSpans()
			assert.Equal(t, test.spanCount, len(spans))
		})
	}
}

func TestResourceNamer(t *testing.T) {
	staticName := "static resource name"
	staticNamer := func(*Router, *http.Request) string {
		return staticName
	}

	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()
	mux := NewRouter(WithResourceNamer(staticNamer))
	mux.Handle("/200", okHandler()).Host("localhost")
	r := httptest.NewRequest("GET", "http://localhost/200", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)

	spans := mt.FinishedSpans()
	assert.Equal(1, len(spans))
	assert.Equal(staticName, spans[0].Tag(ext.ResourceName))
}

func router() http.Handler {
	mux := NewRouter(WithService("my-service"))
	mux.Handle("/200", okHandler())
	mux.Handle("/500", errorHandler(http.StatusInternalServerError))
	mux.Handle("/405", okHandler()).Methods("GET")
	mux.Handle("/users/{id}", okHandler())
	mux.NotFoundHandler = errorHandler(http.StatusNotFound)
	mux.MethodNotAllowedHandler = errorHandler(http.StatusMethodNotAllowed)
	return mux
}

func errorHandler(code int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, fmt.Sprintf("%d!", code), code)
	})
}

func okHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("200!\n"))
	})
}

func TestAppSec(t *testing.T) {
	testutils.StartAppSec(t)

	// Start and trace an HTTP server with some testing routes
	router := NewRouter()
	router.HandleFunc("/path0.0/{myPathParam0}/path0.1/{myPathParam1}/path0.2/{myPathParam2}/path0.3/{myPathParam3}", func(w http.ResponseWriter, _ *http.Request) {
		_, err := w.Write([]byte("Hello World!\n"))
		require.NoError(t, err)
	})
	router.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		_, err := w.Write([]byte("Hello World!\n"))
		require.NoError(t, err)
	})
	router.HandleFunc("/body", func(w http.ResponseWriter, r *http.Request) {
		pappsec.MonitorParsedHTTPBody(r.Context(), "$globals")
		_, err := w.Write([]byte("Hello Body!\n"))
		require.NoError(t, err)
	})

	srv := httptest.NewServer(router)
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
		// Check that the server behaved as intended (404 after the 301)
		require.Equal(t, http.StatusNotFound, res.StatusCode)
		// The span should contain the security event
		finished := mt.FinishedSpans()
		require.Len(t, finished, 2) // 301 + 404

		// The first 301 redirection should contain the attack via the request uri
		event := finished[0].Tag("_dd.appsec.json").(string)
		require.NotNil(t, event)
		require.True(t, strings.Contains(event, "server.request.uri.raw"))
		require.True(t, strings.Contains(event, "crs-930-110"))
		// The second request should contain the event via the referrer header
		event = finished[1].Tag("_dd.appsec.json").(string)
		require.NotNil(t, event)
		require.True(t, strings.Contains(event, "server.request.headers.no_cookies"))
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

	t.Run("response-status", func(t *testing.T) {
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
}

func TestDatadogSemantics(t *testing.T) {
	for _, tt := range []struct {
		name  string
		value string
	}{
		{name: "unset"},
		{name: "disabled", value: "false"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setMuxHTTPConfig(t, tt.value)

			matched := traceMuxRequest(t, http.MethodGet, "http://example.com/users/123", http.StatusOK)
			assert.Equal(t, "GET /users/{id}", matched.Tag(ext.ResourceName))
			assert.Equal(t, "/users/{id}", matched.Tag(ext.HTTPRoute))
			assert.Equal(t, "GET", matched.Tag(ext.HTTPMethod))
			assert.Equal(t, "http://example.com/users/123", matched.Tag(ext.HTTPURL))
			assert.Equal(t, "200", matched.Tag(ext.HTTPCode))
			assert.Nil(t, matched.Tag(ext.HTTPRequestMethod))
			assert.Nil(t, matched.Tag(ext.URLPath))
			assert.Nil(t, matched.Tag(ext.HTTPResponseStatusCode))

			unmatched := traceMuxRequest(t, http.MethodGet, "http://example.com/missing", http.StatusOK)
			assert.Equal(t, "GET unknown", unmatched.Tag(ext.ResourceName))
			assert.Nil(t, unmatched.Tag(ext.HTTPRoute))
		})
	}
}

func TestDatadogSemanticsPreserveDefaultResourceMatcherLifecycle(t *testing.T) {
	for _, tt := range []struct {
		name  string
		value string
	}{
		{name: "unset"},
		{name: "disabled", value: "false"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setMuxHTTPConfig(t, tt.value)
			mt := mocktracer.Start()
			defer mt.Stop()

			calls := 0
			router := NewRouter()
			router.NewRoute().Path("/users/{id}").MatcherFunc(gorillamux.MatcherFunc(func(*http.Request, *gorillamux.RouteMatch) bool {
				calls++
				return calls%2 == 1
			})).HandlerFunc(func(http.ResponseWriter, *http.Request) {})
			router.PathPrefix("/").HandlerFunc(func(http.ResponseWriter, *http.Request) {})
			router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/users/123", nil))

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, "GET /", spans[0].Tag(ext.ResourceName))
			assert.Equal(t, 3, calls)
		})
	}
}

func TestOTelSemantics(t *testing.T) {
	setMuxHTTPConfig(t, "true")
	t.Setenv("DD_TRACE_CLIENT_IP_ENABLED", "true")
	httptrace.ResetCfg()

	t.Run("route and attributes", func(t *testing.T) {
		span := traceMuxRequest(t, "gEt", "http://example.com/users/123?password=secret&keep=value", http.StatusOK)
		assert.Equal(t, "GET /users/{id}", span.Tag(ext.ResourceName))
		assert.Equal(t, "/users/{id}", span.Tag(ext.HTTPRoute))
		assert.Equal(t, "GET", span.Tag(ext.HTTPRequestMethod))
		assert.Equal(t, "gEt", span.Tag(ext.HTTPRequestMethodOriginal))
		assert.Equal(t, "/users/123", span.Tag(ext.URLPath))
		assert.Equal(t, "http", span.Tag(ext.URLScheme))
		assert.Equal(t, "<redacted>&keep=value", span.Tag(ext.URLQuery))
		assert.Equal(t, "example.com", span.Tag(ext.ServerAddress))
		assert.Equal(t, "semantic-agent", span.Tag(ext.UserAgentOriginal))
		assert.Equal(t, "203.0.113.10", span.Tag(ext.ClientAddress))
		assert.Equal(t, "192.0.2.1", span.Tag(ext.NetworkPeerAddress))
		assert.Equal(t, "200", span.Tag(ext.HTTPResponseStatusCode))
		assert.Equal(t, "example.com", span.Tag("mux.host"))
		assert.Equal(t, "semantic-service", span.Tag(ext.ServiceName))
		assert.Equal(t, ext.SpanKindServer, span.Tag(ext.SpanKind))
		assert.Equal(t, "gorilla/mux", span.Tag(ext.Component))
		assert.Equal(t, string(instrumentation.PackageGorillaMux), span.Integration())
		assert.Equal(t, "http.request", span.OperationName())
		assert.Equal(t, ext.SpanTypeWeb, span.Tag(ext.SpanType))
		assert.Nil(t, span.Tag(ext.HTTPMethod))
		assert.Nil(t, span.Tag(ext.HTTPURL))
		assert.Nil(t, span.Tag(ext.HTTPCode))
		assert.Nil(t, span.Tag(ext.HTTPUserAgent))
		assert.Nil(t, span.Tag(ext.HTTPClientIP))
		assert.Nil(t, span.Tag(ext.NetworkClientIP))
	})

	t.Run("route is invariant across parameters", func(t *testing.T) {
		first := traceMuxRequest(t, http.MethodGet, "http://example.com/users/123", http.StatusOK)
		second := traceMuxRequest(t, http.MethodGet, "http://example.com/users/456", http.StatusOK)
		assert.Equal(t, "GET /users/{id}", first.Tag(ext.ResourceName))
		assert.Equal(t, first.Tag(ext.ResourceName), second.Tag(ext.ResourceName))
	})

	for _, tt := range []struct {
		name         string
		method       string
		target       string
		methods      []string
		wantResource string
		wantMethod   string
		wantOriginal any
		wantPath     string
		wantStatus   string
	}{
		{name: "not found", method: "gEt", target: "http://example.com/actual/path", wantResource: "GET", wantMethod: "GET", wantOriginal: "gEt", wantPath: "/actual/path", wantStatus: "404"},
		{name: "method not allowed", method: http.MethodPost, target: "http://example.com/users/123", methods: []string{http.MethodGet}, wantResource: "POST", wantMethod: "POST", wantPath: "/users/123", wantStatus: "405"},
		{name: "unknown method", method: "PROPFIND", target: "http://example.com/actual/path", wantResource: "HTTP", wantMethod: "_OTHER", wantOriginal: "PROPFIND", wantPath: "/actual/path", wantStatus: "404"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			span := traceMuxRequestWithMethods(t, tt.method, tt.target, http.StatusOK, tt.methods)
			assert.Equal(t, tt.wantResource, span.Tag(ext.ResourceName))
			assert.Nil(t, span.Tag(ext.HTTPRoute))
			assert.Equal(t, tt.wantMethod, span.Tag(ext.HTTPRequestMethod))
			assert.Equal(t, tt.wantOriginal, span.Tag(ext.HTTPRequestMethodOriginal))
			assert.Equal(t, tt.wantPath, span.Tag(ext.URLPath))
			assert.Equal(t, tt.wantStatus, span.Tag(ext.HTTPResponseStatusCode))
		})
	}
}

func TestParentServeMuxRoute(t *testing.T) {
	for _, otelEnabled := range []bool{true, false} {
		t.Run(strconv.FormatBool(otelEnabled), func(t *testing.T) {
			setMuxHTTPConfig(t, strconv.FormatBool(otelEnabled))
			for _, tt := range []struct {
				name     string
				method   string
				path     string
				status   int
				resource string
				route    any
				custom   bool
			}{
				{name: "not found", method: http.MethodGet, path: "/api/missing", status: http.StatusNotFound, resource: "GET"},
				{name: "method not allowed", method: http.MethodPost, path: "/api/users/123", status: http.StatusMethodNotAllowed, resource: "POST"},
				{name: "matched route", method: http.MethodGet, path: "/api/users/123", status: http.StatusOK, resource: "GET /api/users/{id}", route: "/api/users/{id}"},
				{name: "custom resource", method: http.MethodGet, path: "/api/missing", status: http.StatusNotFound, resource: "custom-resource", custom: true},
			} {
				t.Run(tt.name, func(t *testing.T) {
					mt := mocktracer.Start()
					defer mt.Stop()
					var opts []RouterOption
					if tt.custom {
						opts = append(opts, WithResourceNamer(func(*Router, *http.Request) string { return tt.resource }))
					}
					router := NewRouter(opts...)
					router.HandleFunc("/api/users/{id}", func(http.ResponseWriter, *http.Request) {}).Methods(http.MethodGet)
					parent := http.NewServeMux()
					parent.Handle("/api/", router)
					request := httptest.NewRequest(tt.method, tt.path, nil)
					response := httptest.NewRecorder()
					parent.ServeHTTP(response, request)
					require.Equal(t, tt.status, response.Code)
					assert.Equal(t, "/api/", request.Pattern)
					spans := mt.FinishedSpans()
					require.Len(t, spans, 1)
					resource := tt.resource
					if !otelEnabled && tt.route == nil && !tt.custom {
						resource += " unknown"
					}
					assert.Equal(t, resource, spans[0].Tag(ext.ResourceName))
					assert.Equal(t, tt.route, spans[0].Tag(ext.HTTPRoute))
				})
			}
		})
	}
}

func TestSemanticModeCapturedAtRouterCreation(t *testing.T) {
	for _, tt := range []struct {
		name              string
		initialOTel       bool
		wantResource      string
		wantOTelMethod    any
		wantDatadogMethod any
	}{
		{name: "OpenTelemetry", initialOTel: true, wantResource: "GET /users/{id}", wantOTelMethod: "GET"},
		{name: "Datadog", initialOTel: false, wantResource: "gEt /users/{id}", wantDatadogMethod: "gEt"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setMuxHTTPConfig(t, strconv.FormatBool(tt.initialOTel))
			router := NewRouter()
			router.HandleFunc("/users/{id}", func(http.ResponseWriter, *http.Request) {})

			// Reload global tracer configuration after router creation without resetting
			// httptrace's captured mode. Resource naming must retain the router's mode.
			require.NoError(t, os.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", strconv.FormatBool(!tt.initialOTel)))
			require.NoError(t, tracer.Start(tracer.WithTraceEnabled(false)))

			mt := mocktracer.Start()
			defer mt.Stop()
			router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("gEt", "/users/123", nil))

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, tt.wantResource, spans[0].Tag(ext.ResourceName))
			assert.Equal(t, tt.wantOTelMethod, spans[0].Tag(ext.HTTPRequestMethod))
			assert.Equal(t, tt.wantDatadogMethod, spans[0].Tag(ext.HTTPMethod))
		})
	}
}

func TestOTelSemanticsStatus(t *testing.T) {
	setMuxHTTPConfig(t, "true")

	for _, tt := range []struct {
		name          string
		status        int
		isStatusError func(int) bool
		wantErrorType any
	}{
		{name: "success", status: http.StatusOK},
		{name: "client error", status: http.StatusBadRequest},
		{name: "server error", status: http.StatusInternalServerError, wantErrorType: "500"},
		{name: "custom inclusion", status: http.StatusBadRequest, isStatusError: func(status int) bool { return status == http.StatusBadRequest }, wantErrorType: "400"},
		{name: "custom exclusion", status: http.StatusInternalServerError, isStatusError: func(int) bool { return false }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var opts []RouterOption
			if tt.isStatusError != nil {
				opts = append(opts, WithStatusCheck(tt.isStatusError))
			}
			span := traceMuxRequest(t, http.MethodGet, "http://example.com/users/123", tt.status, opts...)
			assert.Equal(t, tt.wantErrorType, span.Tag(ext.ErrorType))
		})
	}
}

func TestOTelSemanticsResourceNamer(t *testing.T) {
	setMuxHTTPConfig(t, "true")

	span := traceMuxRequest(t, http.MethodGet, "http://example.com/users/123", http.StatusOK, WithResourceNamer(func(*Router, *http.Request) string {
		return "custom-resource"
	}))
	assert.Equal(t, "custom-resource", span.Tag(ext.ResourceName))
	assert.Equal(t, "/users/{id}", span.Tag(ext.HTTPRoute))
}

func TestOTelSemanticsContextPropagation(t *testing.T) {
	setMuxHTTPConfig(t, "true")
	mt := mocktracer.Start()
	defer mt.Stop()

	var handlerSpan *tracer.Span
	router := NewRouter()
	router.HandleFunc("/users/{id}", func(_ http.ResponseWriter, req *http.Request) {
		handlerSpan, _ = tracer.SpanFromContext(req.Context())
	})
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/users/123", nil))

	require.NotNil(t, handlerSpan)
	spans := mt.FinishedSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, "GET /users/{id}", spans[0].Tag(ext.ResourceName))
}

func TestOTelSemanticsAppSecRouteParams(t *testing.T) {
	t.Setenv("DD_APPSEC_ENABLED", "true")
	setMuxHTTPConfig(t, "true")
	testutils.StartAppSec(t)
	httptrace.ResetCfg()

	mt := mocktracer.Start()
	defer mt.Stop()
	router := NewRouter()
	router.HandleFunc("/users/{id}", func(w http.ResponseWriter, _ *http.Request) {
		_, err := w.Write([]byte("ok"))
		require.NoError(t, err)
	})
	req := httptest.NewRequest(http.MethodGet, "/users/appscan_fingerprint", nil)
	router.ServeHTTP(httptest.NewRecorder(), req)

	spans := mt.FinishedSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, "GET /users/{id}", spans[0].Tag(ext.ResourceName))
	assert.Equal(t, "/users/{id}", spans[0].Tag(ext.HTTPRoute))
	assert.Equal(t, "/users/{id}", spans[0].Tag(ext.HTTPEndpoint))
	event, ok := spans[0].Tag("_dd.appsec.json").(string)
	require.True(t, ok)
	assert.True(t, strings.Contains(event, "server.request.path_params"))
	assert.True(t, strings.Contains(event, "appscan_fingerprint"))
}

func traceMuxRequest(t *testing.T, method, target string, status int, opts ...RouterOption) *mocktracer.Span {
	t.Helper()
	return traceMuxRequestWithMethods(t, method, target, status, nil, opts...)
}

func traceMuxRequestWithMethods(t *testing.T, method, target string, status int, methods []string, opts ...RouterOption) *mocktracer.Span {
	t.Helper()
	mt := mocktracer.Start()
	defer mt.Stop()

	router := NewRouter(append([]RouterOption{WithService("semantic-service")}, opts...)...)
	route := router.HandleFunc("/users/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
	}).Host("example.com")
	if len(methods) > 0 {
		route.Methods(methods...)
	}

	req := httptest.NewRequest(method, target, nil)
	req.RemoteAddr = "192.0.2.1:1234"
	req.Header.Set("User-Agent", "semantic-agent")
	req.Header.Set("X-Forwarded-For", "203.0.113.10")
	router.ServeHTTP(httptest.NewRecorder(), req)

	spans := mt.FinishedSpans()
	require.Len(t, spans, 1)
	return spans[0]
}

func setMuxHTTPConfig(t *testing.T, otel string) {
	t.Helper()
	oldOTel, hadOTel := os.LookupEnv("DD_TRACE_OTEL_SEMANTICS_ENABLED")
	if otel == "" {
		require.NoError(t, os.Unsetenv("DD_TRACE_OTEL_SEMANTICS_ENABLED"))
	} else {
		require.NoError(t, os.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", otel))
	}
	require.NoError(t, tracer.Start(tracer.WithTraceEnabled(false)))
	httptrace.ResetCfg()
	t.Cleanup(func() {
		if hadOTel {
			require.NoError(t, os.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", oldOTel))
		} else {
			require.NoError(t, os.Unsetenv("DD_TRACE_OTEL_SEMANTICS_ENABLED"))
		}
		require.NoError(t, tracer.Start(tracer.WithTraceEnabled(false)))
		httptrace.ResetCfg()
		tracer.Stop()
	})
}

// TestAppSecNormalizedRoutePathPrefix checks that the normalized route of a
// PathPrefix route has an unnamed catch-all for the rest of the path, and that
// a Path route has none.
func TestAppSecNormalizedRoutePathPrefix(t *testing.T) {
	t.Setenv("DD_API_SECURITY_ENABLED", "true")
	testutils.StartAppSec(t)

	router := NewRouter()
	router.PathPrefix("/static/").Handler(okHandler())
	router.PathPrefix("/api").Handler(okHandler())
	router.Handle("/users/{id}", okHandler())
	router.Handle("/f.{ext:json|jsonl}", okHandler())
	// gorilla's regexp prefers the first alternative: v is "a" in /p/ab.
	router.PathPrefix("/p/{v:a|ab}").Handler(okHandler())
	encoded := NewRouter()
	encoded.UseEncodedPath()
	encoded.Handle("/u/{id}", okHandler())
	encoded.Handle("/a%2Fb", okHandler())
	// Without path cleaning, a prefix that ends with "/" matches a rest that
	// starts with "/".
	unclean := NewRouter()
	unclean.SkipClean(true)
	unclean.PathPrefix("/api/").Handler(okHandler())
	unclean.PathPrefix("/").Handler(okHandler())
	for _, tc := range []struct {
		router       *Router
		target, want string
	}{
		{router, "/static/css/app.css", "/static/{param1}"},
		{router, "/static/", "/static/"},
		{router, "/api/v1/x", "/api/{param1}"},
		{router, "/apix", "/api{param1}"},
		{router, "/api", "/api"},
		{router, "/users/1", "/users/{id}"},
		{router, "/f.jsonl", "/f.{ext}"},
		{router, "/p/ab", "/p/{v}{param1}"},
		{router, "/p/a/x", "/p/{v}/{param1}"},
		{router, "/users/100%25", "/users/{id}"},
		// gorilla matches the unescaped path: its rest is a literal %2F.
		{router, "/static/%252F", "/static/{param1}"},
		// UseEncodedPath cannot be read, but only the escaped path starts with
		// what gorilla matched.
		{encoded, "/u/a%2Fb", "/u/{id}"},
		{encoded, "/a%2Fb", "/a%2Fb"},
		{unclean, "/api//x", "/api/{param1}"},
		{unclean, "//x", "/{param1}"},
	} {
		mt := mocktracer.Start()
		rec := httptest.NewRecorder()
		tc.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.target, nil))
		spans := mt.FinishedSpans()
		mt.Stop()
		require.Equal(t, http.StatusOK, rec.Code, tc.target)
		require.Len(t, spans, 1, tc.target)
		assert.Equal(t, tc.want, spans[0].Tag("_dd.appsec.normalized_route"), tc.target)
	}

	// A subrouter without a route for the request answers with its miss handlers:
	// gorilla matched the prefix route of the subrouter, the route of the request.
	org := NewRouter()
	sub := org.PathPrefix("/org/{org}").Subrouter()
	sub.Handle("/item/{id}", okHandler()).Methods(http.MethodGet)
	sub.NotFoundHandler = http.NotFoundHandler()
	// A subrouter that is also the handler of its route.
	dual := NewRouter()
	dualPrefix := dual.PathPrefix("/dual/{t}")
	dualSub := dualPrefix.Subrouter()
	dualSub.Handle("/item/{id}", okHandler()).Methods(http.MethodGet)
	dualSub.MethodNotAllowedHandler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusMethodNotAllowed)
	})
	dualPrefix.Handler(dualSub)
	// A route without a handler: gorilla matched it, and answers 404.
	bare := NewRouter()
	bare.NewRoute().Path("/bare/{id}")
	sub.MethodNotAllowedHandler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusMethodNotAllowed)
	})
	// A prefix route with a handler: gorilla runs it on a 405 of its subrouter,
	// not on a 404.
	team := NewRouter()
	parent := team.PathPrefix("/team/{t}")
	teamSub := parent.Subrouter()
	teamSub.Handle("/item/{id}", okHandler()).Methods(http.MethodGet)
	teamSub.NotFoundHandler = http.NotFoundHandler()
	teamSub.MethodNotAllowedHandler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusMethodNotAllowed)
	})
	parent.Handler(okHandler())
	// A router that is the handler of a route.
	inner := gorillamux.NewRouter()
	inner.Handle("/inner/{id}", okHandler())
	team.Handle("/inner/{id}", inner)
	child := gorillamux.NewRouter()
	child.PathPrefix("/api").Handler(okHandler())
	team.PathPrefix("/api").Handler(child)
	// A route of a subrouter whose handler is a router, under a prefix route that
	// is also the handler of its subrouter.
	nested := NewRouter()
	nestedPrefix := nested.PathPrefix("/nest/{t}")
	nestedSub := nestedPrefix.Subrouter()
	item := gorillamux.NewRouter()
	item.Handle("/nest/{t}/item/{id}", okHandler())
	nestedSub.Handle("/item/{id}", item)
	nestedPrefix.Handler(nestedSub)
	// A route without a handler whose matcher selects the handler.
	team.Path("/selected/{id}").MatcherFunc(func(_ *http.Request, m *gorillamux.RouteMatch) bool {
		m.Handler = okHandler()
		return true
	})
	// StrictSlash redirects the escaped path to the route with its "/".
	strict := NewRouter()
	strict.UseEncodedPath()
	strict.StrictSlash(true)
	strict.Handle("/z%2Fy/", okHandler())
	for _, tc := range []struct {
		router         *Router
		method, target string
		status         int
		want           string // empty: no tag
	}{
		{org, http.MethodGet, "/org/1/item/3", http.StatusOK, "/org/{org}/item/{id}"},
		{org, http.MethodPost, "/org/1/item/3", http.StatusMethodNotAllowed, "/org/{org}/{param1}"},
		{org, http.MethodGet, "/org/1/missing", http.StatusNotFound, "/org/{org}/{param1}"},
		{org, http.MethodGet, "/nope", http.StatusNotFound, ""},
		{bare, http.MethodGet, "/bare/2", http.StatusNotFound, "/bare/{id}"},
		{dual, http.MethodGet, "/dual/1/item/3", http.StatusOK, "/dual/{t}/item/{id}"},
		{dual, http.MethodPost, "/dual/1/item/3", http.StatusMethodNotAllowed, "/dual/{t}/{param1}"},
		{team, http.MethodGet, "/inner/3", http.StatusOK, "/inner/{id}"},
		{team, http.MethodGet, "/api/x", http.StatusOK, "/api/{param1}"},
		{team, http.MethodGet, "/team/1/missing", http.StatusNotFound, "/team/{t}/{param1}"},
		{team, http.MethodGet, "/team/1/item/3", http.StatusOK, "/team/{t}/item/{id}"},
		{team, http.MethodPost, "/team/1/item/3", http.StatusMethodNotAllowed, "/team/{t}/{param1}"},
		{nested, http.MethodGet, "/nest/1/item/3", http.StatusOK, "/nest/{t}/item/{id}"},
		{team, http.MethodGet, "/selected/1", http.StatusOK, "/selected/{id}"},
		{strict, http.MethodGet, "/z%2Fy", http.StatusMovedPermanently, "/z%2Fy/"},
	} {
		mt := mocktracer.Start()
		rec := httptest.NewRecorder()
		tc.router.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.target, nil))
		spans := mt.FinishedSpans()
		mt.Stop()
		require.Equal(t, tc.status, rec.Code, tc.method+" "+tc.target)
		require.Len(t, spans, 1, tc.target)
		if tc.want == "" {
			assert.Nil(t, spans[0].Tag("_dd.appsec.normalized_route"), tc.method+" "+tc.target)
		} else {
			assert.Equal(t, tc.want, spans[0].Tag("_dd.appsec.normalized_route"), tc.method+" "+tc.target)
		}
	}
}
