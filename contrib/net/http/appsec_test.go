// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package http

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/appsec/events"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/emitter/waf/addresses"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"
)

func TestAppsec(t *testing.T) {
	t.Setenv("DD_APPSEC_RULES", "../../../internal/appsec/testdata/rasp.json")

	client := WrapRoundTripper(&emptyRoundTripper{})

	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("DD_APPSEC_RASP_ENABLED=%v", enabled), func(t *testing.T) {
			t.Setenv("DD_APPSEC_RASP_ENABLED", strconv.FormatBool(enabled))

			mt := mocktracer.Start()
			defer mt.Stop()

			testutils.StartAppSec(t)

			w := httptest.NewRecorder()
			r, err := http.NewRequest("GET", "?value=169.254.169.254", nil)
			require.NoError(t, err)

			TraceAndServe(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				req, err := http.NewRequestWithContext(r.Context(), "GET", "http://169.254.169.254", nil)
				require.NoError(t, err)

				resp, err := client.RoundTrip(req)

				if enabled {
					require.True(t, events.IsSecurityError(err))
				} else {
					require.NoError(t, err)
				}

				if resp != nil {
					defer resp.Body.Close()
				}
			}), w, r, &ServeConfig{
				Service:  "service",
				Resource: "resource",
			})

			spans := mt.FinishedSpans()
			require.Len(t, spans, 2) // service entry serviceSpan & http request serviceSpan
			serviceSpan := spans[1]

			if !enabled {
				require.NotContains(t, serviceSpan.Tags(), "_dd.appsec.json")
				require.NotContains(t, serviceSpan.Tags(), "_dd.stack")
				return
			}

			require.Contains(t, serviceSpan.Tags(), "_dd.appsec.json")
			appsecJSON := serviceSpan.Tag("_dd.appsec.json")
			require.Contains(t, appsecJSON, addresses.ServerIONetURLAddr)

			require.Contains(t, serviceSpan.Tags(), "_dd.stack")
			require.NotContains(t, serviceSpan.Tags(), "error.message")

			// This is a nested event so it should contain the child span id in the service entry span
			// TODO(eliott.bouhana): uncomment this once we have the child span id in the service entry span
			// require.Contains(t, appsecJSON, `"span_id":`+strconv.FormatUint(requestSpan.SpanID(), 10))
		})
	}
}

func TestAppsecAPI10(t *testing.T) {
	t.Setenv("DD_APPSEC_RULES", "../../../internal/appsec/testdata/api10.json")
	t.Setenv("DD_API_SECURITY_DOWNSTREAM_BODY_ANALYSIS_SAMPLE_RATE", "1.0")

	var b strings.Builder
	b.WriteString(`{"payload_in":"%s"`)
	for i := 0; i < 1<<12; i++ {
		b.WriteString(fmt.Sprintf(`,"%d":"b"`, i))
	}
	b.WriteString(`}`)

	for _, tc := range []struct {
		name     string
		request  func(ctx context.Context) *http.Request
		response *http.Response
		tagName  string
		tagValue string
	}{
		{
			name: "method",
			request: func(ctx context.Context) *http.Request {
				req, _ := http.NewRequestWithContext(ctx, "TRACE", "http://localhost:8080", nil)
				return req
			},
			tagName:  "_dd.appsec.trace.req_method",
			tagValue: "TAG_API10_REQ_METHOD",
		},
		{
			name: "headers",
			request: func(ctx context.Context) *http.Request {
				req, _ := http.NewRequestWithContext(ctx, "GET", "http://localhost:8080", nil)
				req.Header.Set("Witness", "pwq3ojtropiw3hjtowir")
				return req
			},
			tagName:  "_dd.appsec.trace.req_headers",
			tagValue: "TAG_API10_REQ_HEADERS",
		},
		{
			name: "body",
			request: func(ctx context.Context) *http.Request {
				req, _ := http.NewRequestWithContext(ctx, "GET", "http://localhost:8080", io.NopCloser(strings.NewReader(`{"payload_in":"qw2jedrkjerbgol23ewpfirj2qw3or"}`)))
				req.Header.Set("Content-Type", "application/json")
				return req
			},
			tagName:  "_dd.appsec.trace.req_body",
			tagValue: "TAG_API10_REQ_BODY",
		},
		{
			name: "big-body",
			request: func(ctx context.Context) *http.Request {
				t.Setenv("DD_APPSEC_WAF_TIMEOUT", "1s")
				body := fmt.Sprintf(b.String(), "qw2jedrkjerbgol23ewpfirj2qw3or")
				req, _ := http.NewRequestWithContext(ctx, "GET", "http://localhost:8080", io.NopCloser(strings.NewReader(body)))
				req.Header.Set("Content-Type", "application/json")
				return req
			},
			tagName:  "_dd.appsec.trace.req_body",
			tagValue: "TAG_API10_REQ_BODY",
		},
		{
			name: "resp-status",
			request: func(ctx context.Context) *http.Request {
				req, _ := http.NewRequestWithContext(ctx, "GET", "http://localhost:8080", nil)
				return req
			},
			response: &http.Response{
				StatusCode: 201,
			},
			tagName:  "_dd.appsec.trace.res_status",
			tagValue: "TAG_API10_RES_STATUS",
		},
		{
			name: "resp-headers",
			request: func(ctx context.Context) *http.Request {
				req, _ := http.NewRequestWithContext(ctx, "GET", "http://localhost:8080", nil)
				return req
			},
			response: &http.Response{
				StatusCode: 200,
				Header: map[string][]string{
					"echo-headers": {"qwoierj12l3"},
				},
			},
			tagName:  "_dd.appsec.trace.res_headers",
			tagValue: "TAG_API10_RES_HEADERS",
		},
		{
			name: "resp-body",
			request: func(ctx context.Context) *http.Request {
				req, _ := http.NewRequestWithContext(ctx, "GET", "http://localhost:8080", nil)
				return req
			},
			response: &http.Response{
				StatusCode: 200,
				Header: map[string][]string{
					"Content-Type": {"application/json"},
				},
				Body: io.NopCloser(strings.NewReader(`{"payload_out":"kqehf09123r4lnksef"}`)),
			},
			tagName:  "_dd.appsec.trace.res_body",
			tagValue: "TAG_API10_RES_BODY",
		},
		{
			name: "resp-big-body",
			request: func(ctx context.Context) *http.Request {
				t.Setenv("DD_APPSEC_WAF_TIMEOUT", "1s")
				req, _ := http.NewRequestWithContext(ctx, "GET", "http://localhost:8080", nil)
				return req
			},
			response: &http.Response{
				StatusCode: 200,
				Header: map[string][]string{
					"Content-Type": {"application/json"},
				},
				Body: io.NopCloser(strings.NewReader(fmt.Sprintf(b.String(), "kqehf09123r4lnksef"))),
			},
			tagName:  "_dd.appsec.trace.res_body",
			tagValue: "TAG_API10_RES_BODY",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {

			client := WrapRoundTripper(&emptyRoundTripper{customResponse: tc.response})

			mt := mocktracer.Start()
			defer mt.Stop()

			testutils.StartAppSec(t)

			w := httptest.NewRecorder()
			r, err := http.NewRequest("GET", "", nil)
			require.NoError(t, err)

			TraceAndServe(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				resp, err := client.RoundTrip(tc.request(r.Context()))
				require.NoError(t, err)
				if resp != nil && resp.Body != nil {
					defer resp.Body.Close()
				}
			}), w, r, &ServeConfig{
				Service:  "service",
				Resource: "resource",
			})

			spans := mt.FinishedSpans()
			require.Len(t, spans, 2) // service entry serviceSpan & http request serviceSpan
			serviceSpan := spans[1]

			require.Contains(t, serviceSpan.Tags(), tc.tagName)
			require.Equal(t, serviceSpan.Tags()[tc.tagName], tc.tagValue)

			require.Contains(t, serviceSpan.Tags(), "_dd.appsec.downstream_request")
			require.Equal(t, serviceSpan.Tags()["_dd.appsec.downstream_request"], float64(1))
		})
	}
}

func TestAppsecHTTP30X(t *testing.T) {
	t.Setenv("DD_APPSEC_RULES", "../../../internal/appsec/testdata/api10.json")
	t.Setenv("DD_API_SECURITY_DOWNSTREAM_BODY_ANALYSIS_SAMPLE_RATE", "1.0")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var payload struct {
			Token string `json:"token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		require.NoError(t, r.Body.Close())

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/move":
			http.Redirect(w, r, "/redirect", http.StatusPermanentRedirect)
			err := json.NewEncoder(w).Encode(map[string]any{"redirect_style": "move"})
			require.NoError(t, err)
		case "/redirect":
			http.Redirect(w, r, "/final", http.StatusTemporaryRedirect)
			err := json.NewEncoder(w).Encode(map[string]any{"redirect_style": "redirect"})
			require.NoError(t, err)
		case "/final":
			w.WriteHeader(http.StatusOK)
			err := json.NewEncoder(w).Encode(payload.Token)
			require.NoError(t, err)
		default:
			require.Failf(t, "unexpected request", "path: %s", r.URL.Path)
		}
	}))

	defer srv.Close()

	httpClient := WrapClient(srv.Client())

	mt := mocktracer.Start()
	defer mt.Stop()

	testutils.StartAppSec(t)

	w := httptest.NewRecorder()
	r, err := http.NewRequest("POST", srv.URL+"/move", strings.NewReader(`{"token": "kqehf09123r4lnksef"}`))
	require.NoError(t, err)
	r.Header.Set("Content-Type", "application/json")

	TraceAndServe(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		resp, err := httpClient.Do(r)
		require.NoError(t, err)
		if resp != nil && resp.Body != nil {
			defer resp.Body.Close()
		}
	}), w, r, &ServeConfig{
		Service:  "service",
		Resource: "resource",
	})

	spans := mt.FinishedSpans()

	// Logically: Handler, Downstream, Redirect 1, Redirect 2
	// The last one finished is the Handler, which is the service entry span we tag onto.
	require.Len(t, spans, 4)

	serviceSpan := spans[3] // The last one closed...
	// First has been moved to /redirect...
	assert.Equal(t, "/redirect", serviceSpan.Tags()["appsec.api.redirection.move_target"], "unexpected or missing appsec.api.redirection.move_target tag")
	// Then has been redirected to /final...
	assert.Equal(t, "/final", serviceSpan.Tags()["appsec.api.redirection.redirect_target"], "unexpected or missing appsec.api.redirection.redirect_target tag")
	// And finally, has received a non-redirect response
	assert.Equal(t, float64(1), serviceSpan.Tags()["appsec.api.redirection.nothing"], "unexpected or missing appsec.api.redirection.nothing tag")
	// Which makes a total of 3 downstream requests for this redirect chain
	assert.Equal(t, float64(3), serviceSpan.Tags()["_dd.appsec.downstream_request"], "unexpected or missing _dd.appsec.downstream_request tag")

	// We have analyzed the final response body alright
	assert.Equal(t, "TAG_API10_RES_BODY", serviceSpan.Tags()["_dd.appsec.trace.res_body"], "unexpected or missing _dd.appsec.trace.res_body tag")
	// But we have not analyzed any of the redirect response bodies
	assert.NotContains(t, serviceSpan.Tags(), "_dd.appsec.trace.3xx_res_body")
}

// TestAppsecHTTP30XRedirectChainKeepsFirstHop guards against the #4938 regression surfaced by
// system-tests Test_API10_redirect_status: when every hop of a redirect chain returns the SAME
// status (302 here), the same api-010 rule fires on every hop and writes the same redirection
// attribute from each hop's Location header. The value reported must be the FIRST hop's, not the
// last. Per-hop ephemeral WAF subcontexts (#4938) had regressed this to last-write-wins.
func TestAppsecHTTP30XRedirectChainKeepsFirstHop(t *testing.T) {
	t.Setenv("DD_APPSEC_RULES", "../../../internal/appsec/testdata/api10.json")

	// Uniform-302 chain: /redirect?totalRedirects=3 -> 2 -> 1 -> 0 -> /final, mirroring the
	// system-tests internal_server. api10.json's api-010-110 rule maps 302 -> redirect_target.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/redirect"):
			n, _ := strconv.Atoi(r.URL.Query().Get("totalRedirects"))
			loc := "/final"
			if n > 0 {
				loc = fmt.Sprintf("/redirect?totalRedirects=%d", n-1)
			}
			http.Redirect(w, r, loc, http.StatusFound)
		case r.URL.Path == "/final":
			w.WriteHeader(http.StatusOK)
		default:
			require.Failf(t, "unexpected request", "path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	httpClient := WrapClient(srv.Client())

	mt := mocktracer.Start()
	defer mt.Stop()

	testutils.StartAppSec(t)

	w := httptest.NewRecorder()
	r, err := http.NewRequest("GET", srv.URL+"/redirect?totalRedirects=3", nil)
	require.NoError(t, err)

	TraceAndServe(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		resp, err := httpClient.Do(r)
		require.NoError(t, err)
		if resp != nil && resp.Body != nil {
			defer resp.Body.Close()
		}
	}), w, r, &ServeConfig{
		Service:  "service",
		Resource: "resource",
	})

	spans := mt.FinishedSpans()

	// 1 handler span + 5 downstream requests (4x 302 + the final 200).
	require.Len(t, spans, 6)
	serviceSpan := spans[len(spans)-1]

	assert.Equal(t, "/redirect?totalRedirects=2", serviceSpan.Tags()["appsec.api.redirection.redirect_target"], "redirect_target must reflect the FIRST redirect hop, not the last")
	assert.Equal(t, float64(5), serviceSpan.Tags()["_dd.appsec.downstream_request"], "unexpected or missing _dd.appsec.downstream_request tag")
}

// TestAppsecNormalizedRouteCatchAll checks that the normalized route has the
// catch-all of a ServeMux route only when it has a value, also for a route that is
// registered on a caller-provided *http.ServeMux, which reports no path parameters
// to the WAF. A redirect that ServeMux generates keeps the registered pattern,
// but for CONNECT, whose pattern is then the redirect path.
func TestAppsecNormalizedRouteCatchAll(t *testing.T) {
	t.Setenv("DD_API_SECURITY_ENABLED", "true")
	// Registered before AppSec starts (as when Remote Config enables it): Handle
	// registers the redirect handler itself, of the type of the redirects that
	// ServeMux generates.
	late := NewServeMux()
	late.Handle("/lsub/", http.RedirectHandler("/lsub/", http.StatusTemporaryRedirect))
	testutils.StartAppSec(t)

	underlying := http.NewServeMux()
	underlying.HandleFunc("/direct/{path...}", func(http.ResponseWriter, *http.Request) {})
	underlying.HandleFunc("/panics/{path...}", func(http.ResponseWriter, *http.Request) { panic("handler") })
	// The handler changes the path values after ServeMux matched the route.
	clearPath := func(_ http.ResponseWriter, r *http.Request) { r.SetPathValue("path", "") }
	underlying.HandleFunc("/uset/{path...}", clearPath)
	// A redirect handler registered on the caller-provided *http.ServeMux.
	underlying.Handle("CONNECT /redir/{path...}", http.RedirectHandler("/next", http.StatusFound))
	underlying.Handle("/usub/", http.RedirectHandler("/usub/", http.StatusTemporaryRedirect))
	// With a pattern that the path with a "/" added matches exactly, ServeMux
	// generates a redirect for /esub/x/.., but not for its escaped form.
	underlying.Handle("/esub/", http.RedirectHandler("/esub/", http.StatusTemporaryRedirect))
	underlying.HandleFunc("/esub/{a}/{b}/", func(http.ResponseWriter, *http.Request) {})
	mux := NewServeMux(WithServeMux(underlying))
	// A redirect handler registered for a pattern is not a redirect of ServeMux,
	// wherever it redirects to.
	mux.Handle("CONNECT /credir/{path...}", http.RedirectHandler("/next", http.StatusFound))
	mux.Handle("/rsub/", http.RedirectHandler("/rsub/?canonical=1", http.StatusFound))
	mux.Handle("/csub/", http.RedirectHandler("https://canonical.example/csub/", http.StatusFound))
	mux.Handle("/same/", http.RedirectHandler("/same/", http.StatusFound))
	mux.Handle("/s307/", http.RedirectHandler("/s307/", http.StatusTemporaryRedirect))
	mux.Handle("/h307/", http.RedirectHandler("https://other.example/h307/", http.StatusTemporaryRedirect))
	mux.Handle("/vsub/", http.RedirectHandler("/vsub%2F?view=index", http.StatusTemporaryRedirect))
	mux.HandleFunc("/wrapped/{path...}", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/set/{path...}", clearPath)

	mux.HandleFunc("/static/", func(http.ResponseWriter, *http.Request) {})
	// The normalized route follows the path that the mux matched, not the path
	// of the request URI.
	stripped := http.StripPrefix("/api", mux)
	// A handler behind http.StripPrefix reports the pattern and the path values
	// that a ServeMux bound before the prefix was stripped.
	std := http.NewServeMux()
	std.Handle("/files/{path...}", http.StripPrefix("/files", WrapHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), "svc", "res")))
	// A handler before the ServeMux rewrites URL.Path only: URL.RawPath no longer
	// encodes it, and ServeMux matches the escaped path.
	std.Handle("/v2/", WrapHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), "svc", "res"))
	rewritten := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.URL.Path = "/v2/item"
		std.ServeHTTP(w, r)
	})

	mux.HandleFunc("/users/{id}/", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/users/{id}/{a}/", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/users/{id}/{a}/{b}/", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/x/{id}", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/pair/{a}/{b}/", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/sub/", func(http.ResponseWriter, *http.Request) {})
	// A handler that redirects itself keeps its route.
	mux.HandleFunc("/moved/{id}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Path+"/", http.StatusMovedPermanently)
	})

	for _, tc := range []struct {
		method, target string
		want           string // empty: no tag
		redirect       bool
	}{
		{http.MethodGet, "/direct/a/b", "/direct/{path}", false},
		{http.MethodGet, "/direct/", "/direct/", false},
		{http.MethodGet, "/wrapped/a/b", "/wrapped/{path}", false},
		{http.MethodGet, "/wrapped/", "/wrapped/", false},
		{http.MethodGet, "/api/static/", "/static/", false},
		{http.MethodGet, "/api/static/a", "/static/{param1}", false},
		{http.MethodGet, "/api/wrapped/a", "/wrapped/{path}", false},
		{http.MethodGet, "/api/wrapped/", "/wrapped/", false},
		{http.MethodConnect, "/users/123", "", true},
		{http.MethodConnect, "/users/s3cr3t%2Ftoken", "", true},
		{http.MethodConnect, "/users/x%20%2Fadmin", "", true},
		{http.MethodConnect, "/users/s3cr3t%2F..%2Ftoken", "", true},
		{http.MethodConnect, "/users/.%2Fs3cr3t", "", true},
		// Before Go 1.27, the redirect path is cleaned: /users/s3cr3t-token/.
		{http.MethodConnect, "/users/s3cr3t-token/.", "", true},
		{http.MethodConnect, "/users/s3cr3t-token/x/..", "", true},
		{http.MethodConnect, "/users/s3cr3t-token/x%2F%2E%2E", "", true},
		// ServeMux does not clean the path of a CONNECT request.
		{http.MethodConnect, "/pair/../s3cr3t", "", true},
		{http.MethodConnect, "/pair/%2e%2e/s3cr3t", "", true},
		{http.MethodConnect, "/sub/x/..", "/sub/{param1}", false},
		{http.MethodConnect, "/sub", "", true},
		{http.MethodConnect, "/redir/a", "/redir/{path}", true},
		{http.MethodConnect, "/usub/x/..", "/usub/{param1}", true},
		{http.MethodConnect, "/usub", "", true},
		{http.MethodConnect, "/esub/x%2F%2E%2E", "/esub/{param1}", true},
		{http.MethodConnect, "/esub/x/..", "", true},
		{http.MethodConnect, "/credir/a", "/credir/{path}", true},
		{http.MethodConnect, "/rsub", "", true},
		{http.MethodConnect, "/rsub/", "/rsub/", true},
		{http.MethodConnect, "/rsub/x", "/rsub/{param1}", true},
		{http.MethodConnect, "/rsub/x/..", "/rsub/{param1}", true},
		{http.MethodConnect, "/csub/x", "/csub/{param1}", true},
		{http.MethodConnect, "/same/x", "/same/{param1}", true},
		{http.MethodConnect, "/s307/x/..", "/s307/{param1}", true},
		{http.MethodConnect, "/h307/x/..", "/h307/{param1}", true},
		{http.MethodConnect, "/vsub/x/..?view=index", "/vsub/{param1}", true},
		{http.MethodConnect, "/lsub/x/..", "/lsub/{param1}", true},
		{http.MethodConnect, "/lsub", "", true},
		{http.MethodGet, "/users/123", "/users/{id}/", true},
		{http.MethodGet, "/static/a/../", "/static/", true},
		{http.MethodGet, "/a%2Fb/../x/42", "/x/{id}", true},
		{http.MethodGet, "/direct", "/direct/", true},
		{http.MethodGet, "/moved/42", "/moved/{id}", true},
		{http.MethodGet, "/panics/a/b", "/panics/{path}", false},
		{http.MethodGet, "/set/a/b", "/set/{path}", false},
		{http.MethodGet, "/uset/a/b", "/uset/{path}", false},
		{http.MethodGet, "/files/a", "/files/{path}", false},
		{http.MethodGet, "/files/", "/files/", false},
		{http.MethodGet, "/files/%2F%2F", "/files/", false},
		{http.MethodGet, "/old%2Fname", "/v2/{param1}", false},
	} {
		var handler http.Handler = mux
		if strings.HasPrefix(tc.target, "/api/") {
			handler = stripped
		}
		if strings.HasPrefix(tc.target, "/files/") {
			handler = std
		}
		if strings.HasPrefix(tc.target, "/old") {
			handler = rewritten
		}
		if strings.HasPrefix(tc.target, "/lsub") {
			handler = late
		}
		if strings.HasPrefix(tc.target, "/panics/") {
			handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer func() { _ = recover() }()
				mux.ServeHTTP(w, r)
			})
		}
		mt := mocktracer.Start()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.target, nil))
		spans := mt.FinishedSpans()
		mt.Stop()
		if tc.redirect {
			assert.True(t, rec.Code >= 300 && rec.Code < 400, "%s %s: status %d", tc.method, tc.target, rec.Code)
		} else {
			assert.Equal(t, http.StatusOK, rec.Code, tc.method+" "+tc.target)
		}
		require.Len(t, spans, 1, tc.target)
		if tc.want == "" {
			assert.Nil(t, spans[0].Tag("_dd.appsec.normalized_route"), tc.method+" "+tc.target)
		} else {
			assert.Equal(t, tc.want, spans[0].Tag("_dd.appsec.normalized_route"), tc.target)
		}
	}
}

// TestAppsecNormalizedRouteBlocked checks the normalized route of a ServeMux
// redirect that the WAF blocks before ServeMux serves it.
func TestAppsecNormalizedRouteBlocked(t *testing.T) {
	t.Setenv("DD_APPSEC_RULES", "../../../internal/appsec/testdata/blocking.json")
	t.Setenv("DD_API_SECURITY_ENABLED", "true")
	testutils.StartAppSec(t)

	mux := NewServeMux()
	mux.HandleFunc("/users/{id}/", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/users/{id}/{a}/", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/users/{id}/{a}/{b}/", func(http.ResponseWriter, *http.Request) {})
	for _, tc := range []struct {
		method, target, want string // want empty: no tag
	}{
		{http.MethodConnect, "/users/s3cr3t-token/.?x=$globals", ""},
		{http.MethodConnect, "/users/s3cr3t-token/x/..?x=$globals", ""},
		{http.MethodConnect, "/users/s3cr3t-token/x%2F%2E%2E?x=$globals", ""},
		{http.MethodConnect, "/users/s3cr3t-token?x=$globals", ""},
		{http.MethodConnect, "/users/s3cr3t%2F..%2Ftoken?x=$globals", ""},
		{http.MethodConnect, "/users/.%2Fs3cr3t?x=$globals", ""},
		{http.MethodGet, "/users/s3cr3t-token?x=$globals", "/users/{id}/"},
	} {
		mt := mocktracer.Start()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.target, nil))
		spans := mt.FinishedSpans()
		mt.Stop()
		require.Equal(t, http.StatusForbidden, rec.Code, tc.method)
		require.Len(t, spans, 1, tc.method)
		if tc.want == "" {
			assert.Nil(t, spans[0].Tag("_dd.appsec.normalized_route"), tc.method)
		} else {
			assert.Equal(t, tc.want, spans[0].Tag("_dd.appsec.normalized_route"), tc.method)
		}
	}
}

// TestAppsecNormalizedRouteWithoutPattern checks that a request that ServeMux
// answers without matching a pattern gets no normalized route: "*", and all the
// requests with the matcher of GODEBUG=httpmuxgo121=1, whose patterns are literal
// paths. net/http reads that setting when it starts: the test runs itself again
// with it.
func TestAppsecNormalizedRouteWithoutPattern(t *testing.T) {
	t.Setenv("DD_API_SECURITY_ENABLED", "true")
	testutils.StartAppSec(t)

	mux := NewServeMux()
	mux.HandleFunc("/", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/literal/{item}", func(http.ResponseWriter, *http.Request) {})
	serve := func(method, target string) (int, any) {
		mt := mocktracer.Start()
		defer mt.Stop()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
		spans := mt.FinishedSpans()
		require.Len(t, spans, 1, target)
		return rec.Code, spans[0].Tag("_dd.appsec.normalized_route")
	}

	code, tag := serve(http.MethodOptions, "*")
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Nil(t, tag)

	if strings.Contains(os.Getenv("GODEBUG"), "httpmuxgo121=1") {
		code, tag = serve(http.MethodGet, "/literal/{item}")
		assert.Equal(t, http.StatusOK, code)
		assert.Nil(t, tag)
		return
	}
	code, tag = serve(http.MethodGet, "/literal/x")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "/literal/{item}", tag)
	cmd := exec.Command(os.Args[0], "-test.run=^TestAppsecNormalizedRouteWithoutPattern$", "-test.count=1")
	cmd.Env = append(os.Environ(), "GODEBUG=httpmuxgo121=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
}
