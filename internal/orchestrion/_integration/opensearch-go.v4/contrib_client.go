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
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseContribClient checks that a client the application built with the
// contrib is traced once, with the contrib's options.
type TestCaseContribClient struct {
	addr string
}

func (tc *TestCaseContribClient) Setup(_ context.Context, t *testing.T) {
	tc.addr = startFake(t)
	t.Setenv("OPENSEARCH_URL", tc.addr)
}

func (tc *TestCaseContribClient) Run(ctx context.Context, t *testing.T) {
	span, ctx := tracer.StartSpanFromContext(ctx, "test.root")
	defer span.Finish()

	c, err := opensearchtrace.NewClient(opensearch.Config{Addresses: []string{tc.addr}}, opensearchtrace.WithService("contrib.client"))
	require.NoError(t, err)
	createIndex(ctx, t, c, "contrib-new-client")

	d, err := opensearchtrace.NewDefaultClient(opensearchtrace.WithService("contrib.client"))
	require.NoError(t, err)
	createIndex(ctx, t, d, "contrib-new-default-client")
}

func (*TestCaseContribClient) ExpectedSpanCount() int {
	return spanCount(2)
}

func (*TestCaseContribClient) ExpectedTraces() trace.Traces {
	traces := rootTrace("contrib-new-client", "contrib-new-default-client")
	for _, child := range traces[0].Children {
		child.Tags["service"] = "contrib.client"
	}
	return traces
}
