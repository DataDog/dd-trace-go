// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux || !githubci

package aerospikev7

import (
	"context"
	"testing"

	as "github.com/aerospike/aerospike-client-go/v7"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseFuncLiteral covers a call in a function literal assigned to a
// package-level variable, outside any function declaration.
type TestCaseFuncLiteral struct {
	client *as.Client
}

func (tc *TestCaseFuncLiteral) Setup(_ context.Context, t *testing.T) {
	tc.client = newClient(t)
}

func (tc *TestCaseFuncLiteral) Run(ctx context.Context, t *testing.T) {
	span, ctx := tracer.StartSpanFromContext(ctx, "test.root")
	defer span.Finish()

	key, err := as.NewKey("test", "testset", "func-literal-key")
	require.NoError(t, err)
	require.NoError(t, putFromPackageLiteral(ctx, tc.client, key))
}

var putFromPackageLiteral = func(ctx context.Context, client *as.Client, key *as.Key) error {
	return client.Put(nil, key, as.BinMap{"value": "literal"})
}

func (*TestCaseFuncLiteral) ExpectedTraces() trace.Traces {
	return trace.Traces{
		{
			Tags:     map[string]any{"name": "test.root"},
			Children: trace.Traces{aerospikeChild("Put")},
		},
	}
}
