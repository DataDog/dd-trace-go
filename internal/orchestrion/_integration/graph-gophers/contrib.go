// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package graphgophers

import (
	"context"
	"testing"

	"github.com/graph-gophers/graphql-go"

	graphqltrace "github.com/DataDog/dd-trace-go/contrib/graph-gophers/graphql-go/v2"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseContribTracer checks that a schema the application already traces
// with the contrib is traced once, with the application's options.
type TestCaseContribTracer struct {
	TestCase
}

func (tc *TestCaseContribTracer) Setup(_ context.Context, t *testing.T) {
	tc.serve(t, graphql.MustParseSchema(schema, new(resolver), graphql.Tracer(graphqltrace.NewTracer(graphqltrace.WithService("custom")))))
}

func (*TestCaseContribTracer) ExpectedSpanCount() int {
	return spansPerRequest
}

func (tc *TestCaseContribTracer) ExpectedTraces() trace.Traces {
	traces := tc.TestCase.ExpectedTraces()
	request := traces[0].Children[0].Children[0]
	request.Tags["service"] = "custom"
	request.Children[0].Tags["service"] = "custom"
	return traces
}
