// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package chiv5

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	libddwaf "github.com/DataDog/go-libddwaf/v5"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/net"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

type TestCaseAppSec struct {
	server  *http.Server
	handled atomic.Int32
}

func (*TestCaseAppSec) PreBootstrap(_ context.Context, t *testing.T) {
	if ok, err := libddwaf.Usable(); !ok {
		t.Skip("WAF is not available:", err)
	}
	t.Setenv("DD_APPSEC_RULES", "../testdata/chi-path-params.json")
	t.Setenv("DD_API_SECURITY_ENABLED", "true")
}

func (tc *TestCaseAppSec) Setup(_ context.Context, t *testing.T) {
	root := chi.NewRouter()
	h := func(w http.ResponseWriter, _ *http.Request) { tc.handled.Add(1); w.WriteHeader(http.StatusOK) }
	root.Get("/users/{id}", h)
	root.Get("/catch/*", h)
	newRouter := chi.NewRouter
	hx := newRouter()
	hx.Get("/hx/{tenant}/{name}", h)
	root.Handle("/hx/{tenant}/*", hx)
	root.Route("/routed/{tenant}", func(r chi.Router) { r.Get("/items/{id}", h) })
	child := chi.NewRouter()
	child.Get("/items/{id}", h)
	root.Mount("/mounted/{tenant}", child)
	root.Mount("/files", http.HandlerFunc(h))
	root.Mount("/terminal/{id}", http.HandlerFunc(h))
	api := chi.NewRouter()
	api.Get("/items/{id}", h)
	root.Mount("/w/{tenant}", http.HandlerFunc(api.ServeHTTP))
	ln := net.FreeListener(t)
	tc.server = &http.Server{Addr: ln.Addr().String(), Handler: root}
	go func() { assert.ErrorIs(t, tc.server.Serve(ln), http.ErrServerClosed) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		assert.NoError(t, tc.server.Shutdown(ctx))
	})
}

func (tc *TestCaseAppSec) Run(_ context.Context, t *testing.T) {
	for _, c := range []struct {
		path    string
		status  int
		handled bool
	}{
		{"/users/attack", 403, false}, {"/users/42", 200, true},
		{"/catch/attack", 403, false}, {"/hx/acme/attack", 200, true},
		{"/routed/acme/items/attack", 403, false}, {"/routed/attack", 404, false}, {"/routed/attack/", 404, false},
		{"/terminal/attack", 403, false}, {"/terminal/attack/", 403, false},
		{"/terminal/42", 200, true}, {"/terminal/42/", 200, true},
		{"/terminal/attack/child", 403, false}, {"/terminal/42/child", 200, true},
		{"/mounted/acme/items/attack", 403, false}, {"/mounted/acme/nope", 404, false}, {"/files/attack", 200, true},
		{"/w/attack/items/42", 403, false}, {"/w/acme/items/attack", 403, false},
	} {
		t.Run(c.path, func(t *testing.T) {
			before := tc.handled.Load()
			req, err := http.NewRequest(http.MethodGet, "http://"+tc.server.Addr+c.path, nil)
			require.NoError(t, err)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, c.status, resp.StatusCode)
			if c.handled {
				require.Equal(t, before+1, tc.handled.Load())
			} else {
				require.Equal(t, before, tc.handled.Load())
			}
		})
	}

}

func (*TestCaseAppSec) ExpectedSpanCount() int { return 57 }

func (*TestCaseAppSec) ExpectedTraces() trace.Traces {
	cases := []struct {
		client, route, status, event string
		chiSpans                     int
	}{
		{"GET /users/attack", "GET /users/{id}", "403", "id-block", 1},
		{"GET /users/42", "GET /users/{id}", "200", "", 1},
		{"GET /catch/attack", "GET /catch/*", "403", "wildcard-block", 1},
		{"GET /hx/acme/attack", "GET /hx/{tenant}/hx/{tenant}/{name}", "200", "", 1},
		{"GET /routed/acme/items/attack", "GET /routed/{tenant}/items/{id}", "403", "id-block", 1},
		{"GET /routed/attack", "GET /routed/{tenant}", "404", "", 1},
		{"GET /routed/attack/", "GET /routed/{tenant}", "404", "", 1},
		{"GET /terminal/attack", "GET /terminal/{id}", "403", "id-block", 1},
		{"GET /terminal/attack/", "GET /terminal/{id}", "403", "id-block", 1},
		{"GET /terminal/42", "GET /terminal/{id}", "200", "", 1},
		{"GET /terminal/42/", "GET /terminal/{id}", "200", "", 1},
		{"GET /terminal/attack/child", "GET /terminal/{id}/*", "403", "id-block", 1},
		{"GET /terminal/42/child", "GET /terminal/{id}/*", "200", "", 1},
		{"GET /mounted/acme/items/attack", "GET /mounted/{tenant}/items/{id}", "403", "id-block", 2},
		{"GET /mounted/acme/nope", "GET /mounted/{tenant}/*", "404", "", 2},
		{"GET /files/attack", "GET /files/*", "200", "", 1},
		{"GET /w/attack/items/42", "GET /w/{tenant}/*", "403", "tenant-block", 1},
		{"GET /w/acme/items/attack", "GET /w/{tenant}/items/{id}", "403", "id-block", 2},
	}
	traces := make(trace.Traces, 0, len(cases))
	for _, c := range cases {
		root := &trace.Trace{Tags: map[string]any{"name": "http.request", "resource": c.client}, Meta: map[string]string{"component": "net/http", "span.kind": "client", "http.status_code": c.status}}
		server := &trace.Trace{Meta: map[string]string{"component": "net/http", "span.kind": "server", "http.status_code": c.status}}
		if c.event != "" {
			server.MetaContains = map[string]string{"_dd.appsec.json": `"id":"` + c.event + `"`}
		} else {
			server.MetaAbsent = []string{"_dd.appsec.json"}
		}
		switch c.client {
		case "GET /files/attack":
			server.Meta["_dd.appsec.normalized_route"] = "/files/{param1}"
		case "GET /mounted/acme/nope":
			server.Meta["_dd.appsec.normalized_route"] = "/mounted/{tenant}/{param1}"
		}
		root.Children = trace.Traces{server}
		parent := server
		for i := 0; i < c.chiSpans; i++ {
			chiSpan := &trace.Trace{Tags: map[string]any{"resource": c.route}, Meta: map[string]string{"component": "go-chi/chi.v5", "http.status_code": c.status}}
			parent.Children = trace.Traces{chiSpan}
			parent = chiSpan
		}
		traces = append(traces, root)
	}
	return traces
}
