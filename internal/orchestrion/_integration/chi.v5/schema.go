// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package chiv5

import (
	"context"
	"net/http"
	"testing"
	"time"

	libddwaf "github.com/DataDog/go-libddwaf/v5"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/net"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

type TestCaseSchema struct{ server *http.Server }

func (*TestCaseSchema) PreBootstrap(_ context.Context, t *testing.T) {
	if ok, err := libddwaf.Usable(); !ok {
		t.Skip("WAF is not available:", err)
	}
	t.Setenv("DD_API_SECURITY_ENABLED", "true")
	t.Setenv("DD_API_SECURITY_SAMPLE_DELAY", "0")
}

func (tc *TestCaseSchema) Setup(_ context.Context, t *testing.T) {
	root := chi.NewRouter()
	root.Get("/users/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	ln := net.FreeListener(t)
	tc.server = &http.Server{Addr: ln.Addr().String(), Handler: root}
	go func() { assert.ErrorIs(t, tc.server.Serve(ln), http.ErrServerClosed) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		assert.NoError(t, tc.server.Shutdown(ctx))
	})
}

func (tc *TestCaseSchema) Run(_ context.Context, t *testing.T) {
	resp, err := http.Get("http://" + tc.server.Addr + "/users/42")
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

func (*TestCaseSchema) ExpectedSpanCount() int { return 3 }

func (*TestCaseSchema) ExpectedTraces() trace.Traces {
	return trace.Traces{&trace.Trace{
		Tags: map[string]any{"name": "http.request", "resource": "GET /users/42"},
		Meta: map[string]string{"component": "net/http", "span.kind": "client"},
		Children: trace.Traces{&trace.Trace{
			Meta:         map[string]string{"component": "net/http", "span.kind": "server"},
			MetaContains: map[string]string{"_dd.appsec.s.req.params": `"id"`},
			Children:     trace.Traces{&trace.Trace{Meta: map[string]string{"component": "go-chi/chi.v5"}}},
		}},
	}}
}
