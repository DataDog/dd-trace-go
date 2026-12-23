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
	"github.com/opensearch-project/opensearch-go/v4/opensearchapi"
	"github.com/opensearch-project/opensearch-go/v4/plugins/ism"
	"github.com/opensearch-project/opensearch-go/v4/plugins/security"
	opensearchapiv5 "github.com/opensearch-project/opensearch-go/v4/v5preview/opensearchapi"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseAPIClients checks that the clients of opensearchapi, the security
// and ism plugins, and v5preview/opensearchapi report exactly one
// opensearch.query span per request. Each builds its opensearch.Client inside
// the library.
type TestCaseAPIClients struct {
	addr string
}

func (tc *TestCaseAPIClients) Setup(_ context.Context, t *testing.T) {
	// The v5preview default router checks node health in the background, and
	// each check adds a net/http span at a random time.
	t.Setenv("OPENSEARCH_GO_ROUTER", "false")
	tc.addr = startFake(t)
}

func (tc *TestCaseAPIClients) Run(ctx context.Context, t *testing.T) {
	span, ctx := tracer.StartSpanFromContext(ctx, "test.root")
	defer span.Finish()
	cfg := opensearch.Config{Addresses: []string{tc.addr}}

	api, err := opensearchapi.NewClient(opensearchapi.Config{Client: cfg})
	require.NoError(t, err)
	createIndex(ctx, t, api.Client, "opensearchapi")

	sec, err := security.NewClient(security.Config{Client: cfg})
	require.NoError(t, err)
	createIndex(ctx, t, sec.Client, "security")

	im, err := ism.NewClient(ism.Config{Client: cfg})
	require.NoError(t, err)
	createIndex(ctx, t, im.Client, "ism")

	v5, err := opensearchapiv5.NewClient(opensearchapiv5.Config{Client: cfg})
	require.NoError(t, err)
	createIndex(ctx, t, v5.Client, "vpreview")
}

func (*TestCaseAPIClients) ExpectedSpanCount() int {
	return spanCount(4)
}

func (*TestCaseAPIClients) ExpectedTraces() trace.Traces {
	return rootTrace("opensearchapi", "security", "ism", "vpreview")
}
