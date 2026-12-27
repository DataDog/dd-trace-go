// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build runtimebench

package otelbridge

import (
	"context"
	"os"
	"testing"

	"github.com/DataDog/orchestrion/runtime/built"
	"go.opentelemetry.io/otel"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"
	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/otelc"
)

func TestMain(m *testing.M) {
	_ = os.Setenv("DD_TRACE_OTEL_ENABLED", "true")
	internalconfig.CreateNew()
	os.Exit(m.Run())
}

func TestVerifyInstrumented(t *testing.T) {
	expect := built.WithOrchestrion || otelc.Enabled() || os.Getenv("TEST_EXPECT_SPANS") == "1"
	mt := mocktracer.Start()
	defer mt.Stop()

	root, ctx := tracer.StartSpanFromContext(t.Context(), "root")
	_, sp := otel.Tracer("bench").Start(ctx, "otel.op")
	sp.End()
	root.Finish()
	spans := mt.FinishedSpans()
	t.Logf("otel bridge count=%d", len(spans))
	if !expect {
		return
	}
	if len(spans) < 2 {
		t.Fatalf("expected >=2 spans (root + otel child), got %d", len(spans))
	}
	var rootSpan, otelSpan *mocktracer.Span
	for _, s := range spans {
		if s.OperationName() == "root" {
			rootSpan = s
		} else {
			otelSpan = s
		}
	}
	if rootSpan == nil || otelSpan == nil {
		t.Fatalf("expected root and otel child spans, got %d spans", len(spans))
	}
	if otelSpan.ParentID() != rootSpan.SpanID() {
		t.Fatalf("expected otel child ParentID %d == root SpanID %d", otelSpan.ParentID(), rootSpan.SpanID())
	}
}

func BenchmarkOTelBridge(b *testing.B) {
	b.Setenv("DD_INSTRUMENTATION_TELEMETRY_ENABLED", "false")
	b.Setenv("DD_RUNTIME_METRICS_V2_ENABLED", "false")
	if err := tracer.Start(
		tracer.WithTestDefaults(nil),
		tracer.WithLogger(testutils.DiscardLogger()),
		tracer.WithLogStartup(false),
		tracer.WithAppSecEnabled(false),
		tracer.WithPartialFlushing(1000),
	); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(tracer.Stop)
	tr := otel.Tracer("bench")
	s, ctx := tracer.StartSpanFromContext(context.Background(), "root")
	defer s.Finish()
	b.ReportAllocs()
	for b.Loop() {
		_, sp := tr.Start(ctx, "otel.op")
		sp.End()
	}
}
