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
	opensearchapitrace "github.com/DataDog/dd-trace-go/contrib/opensearch-project/opensearch-go.v4/v2/opensearchapi"
	"github.com/opensearch-project/opensearch-go/v4"
	"github.com/opensearch-project/opensearch-go/v4/opensearchapi"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseContribAPIClient checks that an opensearchapi client the application
// built with the contrib is traced once, with the contrib's options.
type TestCaseContribAPIClient struct {
	addr string
}

func (tc *TestCaseContribAPIClient) Setup(_ context.Context, t *testing.T) {
	tc.addr = startFake(t)
}

func (tc *TestCaseContribAPIClient) Run(ctx context.Context, t *testing.T) {
	span, ctx := tracer.StartSpanFromContext(ctx, "test.root")
	defer span.Finish()

	c, err := opensearchapitrace.NewClient(opensearchapi.Config{Client: opensearch.Config{Addresses: []string{tc.addr}}}, opensearchtrace.WithService("contrib.client"))
	require.NoError(t, err)
	createIndex(ctx, t, c.Client, "contrib-opensearchapi")
}

func (*TestCaseContribAPIClient) ExpectedSpanCount() int {
	return spanCount(1)
}

func (*TestCaseContribAPIClient) ExpectedTraces() trace.Traces {
	traces := rootTrace("contrib-opensearchapi")
	traces[0].Children[0].Tags["service"] = "contrib.client"
	return traces
}
