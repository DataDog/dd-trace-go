// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux || !githubci

package opensearch

import (
	"context"
	"net"
	"strconv"
	"testing"

	"github.com/opensearch-project/opensearch-go/v4"
	"github.com/opensearch-project/opensearch-go/v4/opensearchapi"
	opensearchapiv5 "github.com/opensearch-project/opensearch-go/v4/v5preview/opensearchapi"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/esfake"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseAPIDefaultClients checks that opensearchapi.NewDefaultClient and
// v5preview/opensearchapi.NewDefaultClient report exactly one opensearch.query
// span per request. Both ignore OPENSEARCH_URL and use localhost:9200, so the
// fake node listens there.
type TestCaseAPIDefaultClients struct{}

func (*TestCaseAPIDefaultClients) Setup(_ context.Context, t *testing.T) {
	// The v5preview default router checks node health in the background, and
	// each check adds a net/http span at a random time.
	t.Setenv("OPENSEARCH_GO_ROUTER", "false")
	srv, err := esfake.Listen(net.JoinHostPort("127.0.0.1", strconv.Itoa(opensearch.DefaultPort)))
	if err != nil {
		t.Skipf("the fake node cannot listen on the default port: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
}

func (*TestCaseAPIDefaultClients) Run(ctx context.Context, t *testing.T) {
	span, ctx := tracer.StartSpanFromContext(ctx, "test.root")
	defer span.Finish()

	api, err := opensearchapi.NewDefaultClient()
	require.NoError(t, err)
	createIndex(ctx, t, api.Client, "opensearchapi-default")

	v5, err := opensearchapiv5.NewDefaultClient()
	require.NoError(t, err)
	createIndex(ctx, t, v5.Client, "vpreview-default")
}

func (*TestCaseAPIDefaultClients) ExpectedSpanCount() int {
	return spanCount(2)
}

func (*TestCaseAPIDefaultClients) ExpectedTraces() trace.Traces {
	return rootTrace("opensearchapi-default", "vpreview-default")
}
