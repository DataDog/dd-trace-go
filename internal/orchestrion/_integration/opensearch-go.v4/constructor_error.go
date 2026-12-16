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
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseConstructorError checks that a constructor error comes back
// unchanged, with a nil client and no panic.
type TestCaseConstructorError struct{}

func (*TestCaseConstructorError) Setup(context.Context, *testing.T) {}

func (*TestCaseConstructorError) Run(ctx context.Context, t *testing.T) {
	span, _ := tracer.StartSpanFromContext(ctx, "test.root")
	defer span.Finish()

	bad := opensearch.Config{Addresses: []string{"://bad"}}

	c, err := opensearch.NewClient(bad)
	require.Error(t, err)
	require.Nil(t, c)

	a, err := opensearchapi.NewClient(opensearchapi.Config{Client: bad})
	require.Error(t, err)
	require.Nil(t, a)
}

func (*TestCaseConstructorError) ExpectedSpanCount() int {
	return 1
}

func (*TestCaseConstructorError) ExpectedTraces() trace.Traces {
	return rootTrace()
}
