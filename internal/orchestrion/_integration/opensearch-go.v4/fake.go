// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux || !githubci

package opensearch

import (
	"context"
	"net/http"
	"testing"

	"github.com/opensearch-project/opensearch-go/v4"
	"github.com/opensearch-project/opensearch-go/v4/opensearchapi"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/esfake"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// startFake starts a fake node that answers every request with 200, and
// returns its URL. It does not run a net/http server, so a request only
// produces the client's spans.
func startFake(t *testing.T) string {
	t.Helper()
	srv, err := esfake.Start(nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })
	return srv.URL
}

// createIndex sends PUT /<key> with client, so each client's span has its own
// resource. Keys must not contain digits, which the resource name replaces.
func createIndex(ctx context.Context, t *testing.T, client *opensearch.Client, key string) {
	t.Helper()
	res, err := opensearch.Do(ctx, client, http.MethodPut, opensearchapi.IndicesCreateReq{Index: key}, (*opensearch.NoBody)(nil))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, res.StatusCode)
}

// querySpan is the span of a PUT /<key> request sent by a traced client.
func querySpan(key string) *trace.Trace {
	return &trace.Trace{
		Tags: map[string]any{
			"name":     "opensearch.query",
			"resource": "PUT /" + key,
			"service":  "opensearch-go.v4.test",
			"type":     "opensearch",
		},
		Meta: map[string]string{
			"component":         "opensearch-project/opensearch-go.v4",
			"db.system":         "opensearch",
			"opensearch.method": "PUT",
			"opensearch.url":    "/" + key,
			"span.kind":         "client",
		},
		Children: trace.Traces{
			{
				Tags: map[string]any{
					"name":     "http.request",
					"resource": "PUT /" + key,
					"type":     "http",
				},
				Meta: map[string]string{
					"component": "net/http",
					"span.kind": "client",
				},
			},
		},
	}
}

// rootTrace is a test.root span with a querySpan child for each key.
func rootTrace(keys ...string) trace.Traces {
	children := make(trace.Traces, 0, len(keys))
	for _, key := range keys {
		children = append(children, querySpan(key))
	}
	return trace.Traces{
		{
			Tags: map[string]any{
				"name": "test.root",
			},
			Children: children,
		},
	}
}

// spanCount is test.root, then an opensearch.query span and its net/http span
// for each of n requests.
func spanCount(n int) int {
	return 1 + 2*n
}
