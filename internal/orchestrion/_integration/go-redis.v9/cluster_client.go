// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux || !githubci

package goredis

import (
	"context"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
	"github.com/DataDog/dd-trace-go/v2/internal/otelc"
)

// TestCaseClusterClient checks that redis.NewClusterClient reports exactly one
// span per command when wrapped by compile-time instrumentation.
type TestCaseClusterClient struct {
	addr string
}

func (tc *TestCaseClusterClient) Setup(_ context.Context, t *testing.T) {
	if !orchestrion.Enabled() && !otelc.Enabled() {
		t.Skip("compile-time instrumentation (orchestrion or otelc) required")
	}
	tc.addr = closedAddr(t)
}

func (tc *TestCaseClusterClient) Run(ctx context.Context, t *testing.T) {
	span, ctx := tracer.StartSpanFromContext(ctx, "test.root")
	defer span.Finish()

	client := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{tc.addr}, MaxRedirects: -1})
	require.Error(t, client.Do(ctx, "get", "new-cluster-client").Err())
	require.NoError(t, client.Close())
}

func (*TestCaseClusterClient) ExpectedSpanCount() int {
	// test.root, then a redis.command span for the cluster client.
	return 2
}

func (*TestCaseClusterClient) ExpectedTraces() trace.Traces {
	return trace.Traces{
		{
			Tags: map[string]any{
				"name": "test.root",
			},
			Children: trace.Traces{
				commandSpan("redis.client", "new-cluster-client", false),
			},
		},
	}
}