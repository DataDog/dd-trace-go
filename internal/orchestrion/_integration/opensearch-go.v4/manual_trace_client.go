// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux || !githubci

package opensearch

import (
	"context"
	"testing"

	opensearchtrace "github.com/DataDog/dd-trace-go/contrib/opensearch-project/opensearch-go.v4/v2"
	"github.com/opensearch-project/opensearch-go/v4"
	"github.com/opensearch-project/opensearch-go/v4/opensearchapi"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseManualTraceClient checks that an application that keeps its manual
// TraceClient on a client the build already traces gets one span per request,
// with the manual options.
type TestCaseManualTraceClient struct {
	addr string
}

func (tc *TestCaseManualTraceClient) Setup(_ context.Context, t *testing.T) {
	tc.addr = startFake(t)
}

func (tc *TestCaseManualTraceClient) Run(ctx context.Context, t *testing.T) {
	span, ctx := tracer.StartSpanFromContext(ctx, "test.root")
	defer span.Finish()

	c, err := opensearch.NewClient(opensearch.Config{Addresses: []string{tc.addr}})
	require.NoError(t, err)
	opensearchtrace.TraceClient(c, opensearchtrace.WithService("manual.client"))
	createIndex(ctx, t, c, "manual-trace-client")

	a, err := opensearchapi.NewClient(opensearchapi.Config{Client: opensearch.Config{Addresses: []string{tc.addr}}})
	require.NoError(t, err)
	opensearchtrace.TraceClient(a.Client, opensearchtrace.WithService("manual.client"))
	createIndex(ctx, t, a.Client, "manual-trace-api-client")
}

func (*TestCaseManualTraceClient) ExpectedSpanCount() int {
	return spanCount(2)
}

func (*TestCaseManualTraceClient) ExpectedTraces() trace.Traces {
	traces := rootTrace("manual-trace-client", "manual-trace-api-client")
	for _, child := range traces[0].Children {
		child.Tags["service"] = "manual.client"
	}
	return traces
}
