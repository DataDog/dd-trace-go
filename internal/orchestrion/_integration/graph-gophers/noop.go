// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package graphgophers

import (
	"context"
	"testing"

	"github.com/graph-gophers/graphql-go"
	"github.com/graph-gophers/graphql-go/trace/noop"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseNoopTracer checks that a schema the application opts out of tracing
// with a noop tracer has no graphql spans.
type TestCaseNoopTracer struct {
	TestCase
}

func (tc *TestCaseNoopTracer) Setup(_ context.Context, t *testing.T) {
	tc.serve(t, graphql.MustParseSchema(schema, new(resolver), graphql.Tracer(noop.Tracer{})))
}

// ExpectedSpanCount counts the HTTP client and server spans only.
func (*TestCaseNoopTracer) ExpectedSpanCount() int {
	return 2
}

func (tc *TestCaseNoopTracer) ExpectedTraces() trace.Traces {
	traces := tc.TestCase.ExpectedTraces()
	traces[0].Children[0].Children = nil
	return traces
}
