// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package proxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"testing"

	"github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/dyngo"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/emitter/waf/actions"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/httptrace"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils/dsmtest"
	"github.com/DataDog/dd-trace-go/v2/internal/dsmhttp"
)

func TestFakeResponseWriterReportsBlockMessageFailure(t *testing.T) {
	wantErr := errors.New("block message failure")
	writer := newFakeResponseWriter()
	writer.armBlockDelivery(context.Background(), func(context.Context, BlockActionOptions) error { return wantErr })

	root := dyngo.NewRootOperation()
	var action *actions.BlockHTTP
	dyngo.OnData(root, func(got *actions.BlockHTTP) { action = got })
	actions.SendActionEvents(root, map[string]any{"block_request": map[string]any{}})
	if action == nil {
		t.Fatal("block_request did not emit an HTTP action")
	}

	action.Handler.ServeHTTP(writer, httptest.NewRequest(http.MethodGet, "/", nil))
	if err := actions.CommitBlockResponse(writer); !errors.Is(err, wantErr) {
		t.Fatalf("commit error = %v, want %v", err, wantErr)
	}
	if err := writer.blockResponseError(); !errors.Is(err, wantErr) {
		t.Fatalf("block response error = %v, want %v", err, wantErr)
	}
}

func TestFakeResponseWriterRequiresDelivery(t *testing.T) {
	t.Run("never sent", func(t *testing.T) {
		writer := newFakeResponseWriter()
		writer.armBlockDelivery(context.Background(), func(context.Context, BlockActionOptions) error { return nil })
		if err := writer.blockResponseError(); !errors.Is(err, errBlockResponseNotSent) {
			t.Fatalf("block response error = %v, want %v", err, errBlockResponseNotSent)
		}
	})

	t.Run("no message in flight", func(t *testing.T) {
		writer := newFakeResponseWriter()
		// Armed for one message, then disarmed: a later block cannot be delivered.
		writer.armBlockDelivery(context.Background(), func(context.Context, BlockActionOptions) error { return nil })()
		if err := writer.AppSecCommitBlockResponse(); !errors.Is(err, errBlockResponseNotSent) {
			t.Fatalf("commit error = %v, want %v", err, errBlockResponseNotSent)
		}
		if err := writer.blockResponseError(); !errors.Is(err, errBlockResponseNotSent) {
			t.Fatalf("block response error = %v, want %v", err, errBlockResponseNotSent)
		}
	})

	t.Run("sent once", func(t *testing.T) {
		calls := 0
		writer := newFakeResponseWriter()
		writer.armBlockDelivery(context.Background(), func(context.Context, BlockActionOptions) error {
			calls++
			return nil
		})
		for range 2 {
			if err := writer.AppSecCommitBlockResponse(); err != nil {
				t.Fatalf("commit error = %v, want nil", err)
			}
		}
		if calls != 1 {
			t.Fatalf("block message deliveries = %d, want 1", calls)
		}
		if err := writer.blockResponseError(); err != nil {
			t.Fatalf("block response error = %v, want nil", err)
		}
	})
}

func TestCloseAfterCloseBeforeResponseDoesNotFinalizeResponse(t *testing.T) {
	finalized := 0
	state := RequestState{
		Mu:      new(sync.Mutex),
		Context: context.Background(),
		State:   MessageTypeRequestHeaders,
		afterHandle: func() {
			finalized++
		},
	}

	state.CloseBeforeResponse()
	if err := state.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if finalized != 0 {
		t.Fatalf("afterHandle called %d times, want 0", finalized)
	}
}

func TestResourceName(t *testing.T) {
	for _, tc := range []struct {
		name     string
		renaming string
		method   string
		target   string
		resource string
		endpoint string
	}{
		{name: "numeric id", renaming: "true", method: "GET", target: "/api/users/12345", resource: "GET /api/users/{param:int}", endpoint: "/api/users/{param:int}"},
		{name: "uuid", renaming: "true", method: "DELETE", target: "/orders/550e8400-e29b-41d4-a716-446655440000", resource: "DELETE /orders/{param:hex_id}", endpoint: "/orders/{param:hex_id}"},
		{name: "query string", renaming: "true", method: "GET", target: "/search/12345?q=test", resource: "GET /search/{param:int}", endpoint: "/search/{param:int}"},
		{name: "dot segments", renaming: "true", method: "GET", target: "/../../../resource-span/.", resource: "GET /resource-span", endpoint: "/resource-span"},
		{name: "encoded slash", renaming: "true", method: "GET", target: "/objects/a%2Fb", resource: "GET /objects/{param:str}", endpoint: "/objects/{param:str}"},
		{name: "encoded slash and dot segments", renaming: "true", method: "GET", target: "/x/../objects/a%2Fb/.", resource: "GET /objects/{param:str}", endpoint: "/objects/{param:str}"},
		{name: "encoded dot segments", renaming: "true", method: "GET", target: "/api/%2E%2E/orders/12345/%2e", resource: "GET /orders/{param:int}", endpoint: "/orders/{param:int}"},
		{name: "first 8 segments only", renaming: "true", method: "GET", target: "/api/v1/shops/eu/retail/teams/core/reports/daily", resource: "GET /api/v1/shops/eu/retail/teams/core/reports", endpoint: "/api/v1/shops/eu/retail/teams/core/reports"},
		{name: "root", renaming: "true", method: "POST", target: "/", resource: "POST /", endpoint: "/"},
		{name: "renaming disabled", renaming: "false", method: "GET", target: "/api/users/12345", resource: "GET /api/users/12345"},
		{name: "renaming disabled with encoded slash", renaming: "false", method: "GET", target: "/objects/a%2Fb", resource: "GET /objects/a/b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Registered before t.Setenv so it runs after the environment is restored.
			t.Cleanup(httptrace.ResetCfg)
			t.Setenv("DD_TRACE_RESOURCE_RENAMING_ENABLED", tc.renaming)
			httptrace.ResetCfg()

			resource, endpoint := resourceName(httptest.NewRequest(tc.method, tc.target, nil))
			if resource != tc.resource || endpoint != tc.endpoint {
				t.Fatalf("resourceName() = (%q, %q), want (%q, %q)", resource, endpoint, tc.resource, tc.endpoint)
			}
		})
	}
}

func TestRequestSkipsDataStreams(t *testing.T) {
	mt := dsmtest.Start(t)
	state, _ := newRequestState(httptest.NewRequest(http.MethodGet, "/", nil), netip.Addr{}, 0, "test", false, false, nil)
	if err := state.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if dsmhttp.Allowed(state.Context) {
		t.Fatal("the request of a proxied client is recorded in Data Streams")
	}
	if counts := mt.Counts(); len(counts) != 0 {
		t.Fatalf("checkpoints = %v, want none", counts)
	}
}
