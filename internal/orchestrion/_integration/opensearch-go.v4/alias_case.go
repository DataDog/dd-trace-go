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

// TestCaseAliasedImport checks that a client is traced when the library is
// imported under another name, in a file that uses the import only for the
// constructor call (alias.go).
type TestCaseAliasedImport struct{}

func (*TestCaseAliasedImport) Setup(_ context.Context, t *testing.T) {
	t.Setenv("OPENSEARCH_URL", startFake(t))
}

func (*TestCaseAliasedImport) Run(ctx context.Context, t *testing.T) {
	span, ctx := tracer.StartSpanFromContext(ctx, "test.root")
	defer span.Finish()

	c, err := newAliasedDefaultClient()
	require.NoError(t, err)
	createIndex(ctx, t, c.(*opensearch.Client), "alias")
}

func (*TestCaseAliasedImport) ExpectedSpanCount() int {
	return spanCount(1)
}

func (*TestCaseAliasedImport) ExpectedTraces() trace.Traces {
	return rootTrace("alias")
}
