// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux || !githubci

package opensearch

import (
	"context"
	"testing"

	"example.com/opensearchdep"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseDependency checks that clients created in a dependency module, not
// in the module being built, are traced once per request.
type TestCaseDependency struct {
	addr string
}

func (tc *TestCaseDependency) Setup(_ context.Context, t *testing.T) {
	tc.addr = startFake(t)
}

func (tc *TestCaseDependency) Run(ctx context.Context, t *testing.T) {
	span, ctx := tracer.StartSpanFromContext(ctx, "test.root")
	defer span.Finish()

	c, err := opensearchdep.NewClient(tc.addr)
	require.NoError(t, err)
	createIndex(ctx, t, c, "dependency")

	api, err := opensearchdep.NewAPIClient(tc.addr)
	require.NoError(t, err)
	createIndex(ctx, t, api.Client, "dependency-opensearchapi")
}

func (*TestCaseDependency) ExpectedSpanCount() int {
	return spanCount(2)
}

func (*TestCaseDependency) ExpectedTraces() trace.Traces {
	return rootTrace("dependency", "dependency-opensearchapi")
}
