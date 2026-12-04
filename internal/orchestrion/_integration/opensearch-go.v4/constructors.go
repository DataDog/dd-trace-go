// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux || !githubci

package opensearch

import (
	"context"
	"testing"

	"github.com/opensearch-project/opensearch-go/v4"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseConstructors checks that clients built by opensearch.NewClient and
// opensearch.NewDefaultClient report exactly one opensearch.query span per
// request.
type TestCaseConstructors struct {
	addr string
}

func (tc *TestCaseConstructors) Setup(_ context.Context, t *testing.T) {
	tc.addr = startFake(t)
	t.Setenv("OPENSEARCH_URL", tc.addr)
}

func (tc *TestCaseConstructors) Run(ctx context.Context, t *testing.T) {
	span, ctx := tracer.StartSpanFromContext(ctx, "test.root")
	defer span.Finish()

	c, err := opensearch.NewClient(opensearch.Config{Addresses: []string{tc.addr}})
	require.NoError(t, err)
	createIndex(ctx, t, c, "new-client")

	d, err := opensearch.NewDefaultClient()
	require.NoError(t, err)
	createIndex(ctx, t, d, "new-default-client")
}

func (*TestCaseConstructors) ExpectedSpanCount() int {
	return spanCount(2)
}

func (*TestCaseConstructors) ExpectedTraces() trace.Traces {
	return rootTrace("new-client", "new-default-client")
}
