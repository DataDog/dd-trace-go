// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package otelapi

import (
	"context"
	"testing"

	"github.com/DataDog/orchestrion/runtime/built"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	oteltrace "go.opentelemetry.io/otel/trace"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
	"github.com/DataDog/dd-trace-go/v2/internal/otelc"
)

// TestCaseExactSpans checks that trace.SpanFromContext returns the Datadog span in the context,
// that one Start call on the OpenTelemetry global tracer creates exactly one Datadog span with
// the call's options, and that a nil context does not panic.
type TestCaseExactSpans struct{ bridgeEnabled }

func (*TestCaseExactSpans) Setup(_ context.Context, t *testing.T) {
	if !built.WithOrchestrion && !otelc.Enabled() {
		t.Skip("orchestrion or otelc weaves the OpenTelemetry API bridge")
	}
}

func (*TestCaseExactSpans) Run(ctx context.Context, t *testing.T) {
	//nolint:staticcheck // SA1012: the OpenTelemetry API accepts a nil context.
	require.False(t, oteltrace.SpanFromContext(nil).IsRecording())

	parent, ctx := tracer.StartSpanFromContext(ctx, "dd.parent")
	view := oteltrace.SpanFromContext(ctx)
	require.True(t, view.IsRecording(), "the bridge returned no Datadog span")
	require.Equal(t, parent.Context().SpanID(), spanID(view.SpanContext().SpanID()))
	view.SetAttributes(attribute.String("otel.view.attribute", "value"))

	childCtx, child := otel.Tracer("otel_api.exact").Start(ctx, "otel.child",
		oteltrace.WithAttributes(attribute.String("otel.start.option", "value")))
	require.True(t, child.IsRecording(), "the global tracer did not create a Datadog span")
	// The OpenTelemetry span key now holds the child, so the bridge must keep it.
	got := oteltrace.SpanFromContext(childCtx).SpanContext()
	require.Equal(t, child.SpanContext().TraceID(), got.TraceID())
	require.Equal(t, child.SpanContext().SpanID(), got.SpanID())
	child.End()
	parent.Finish()
}

func spanID(id oteltrace.SpanID) uint64 {
	var v uint64
	for _, b := range id {
		v = v<<8 | uint64(b)
	}
	return v
}

// ExpectedSpanCount is 2: the Datadog span and the span of the global tracer.
func (*TestCaseExactSpans) ExpectedSpanCount() int { return 2 }

func (*TestCaseExactSpans) ExpectedTraces() trace.Traces {
	return trace.Traces{
		{
			Tags: map[string]any{
				"name": "dd.parent",
			},
			Meta: map[string]string{
				"otel.view.attribute": "value",
			},
			Children: trace.Traces{
				{
					Tags: map[string]any{
						"name":     "internal",
						"resource": "otel.child",
					},
					Meta: map[string]string{
						"otel.start.option": "value",
					},
				},
			},
		},
	}
}
