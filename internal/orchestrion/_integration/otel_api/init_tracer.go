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

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
	"github.com/DataDog/dd-trace-go/v2/internal/otelc"
)

// initTracer is created during package initialization, before the Datadog tracer starts. Only
// the tracer is created here: the bridge reads DD_TRACE_OTEL_ENABLED once, on first use, and the
// test sets it later.
var initTracer = otel.Tracer("otel_api.init")

// TestCaseInitTracer checks that a tracer from package initialization creates Datadog spans
// once the Datadog tracer runs.
type TestCaseInitTracer struct{ bridgeEnabled }

func (*TestCaseInitTracer) Setup(_ context.Context, t *testing.T) {
	if !built.WithOrchestrion && !otelc.Enabled() {
		t.Skip("orchestrion or otelc weaves the OpenTelemetry API bridge")
	}
}

func (*TestCaseInitTracer) Run(ctx context.Context, t *testing.T) {
	_, s := initTracer.Start(ctx, "otel.after.init")
	require.True(t, s.IsRecording(), "the global tracer did not create a Datadog span")
	s.End()
}

// ExpectedSpanCount is 1: the span of initTracer.
func (*TestCaseInitTracer) ExpectedSpanCount() int { return 1 }

func (*TestCaseInitTracer) ExpectedTraces() trace.Traces {
	return trace.Traces{
		{
			Tags: map[string]any{
				"name":     "internal",
				"resource": "otel.after.init",
			},
		},
	}
}
