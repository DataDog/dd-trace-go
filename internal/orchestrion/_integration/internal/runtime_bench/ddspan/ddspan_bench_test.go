// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build runtimebench

package ddspan

import (
	"context"
	"os"
	"testing"

	"github.com/DataDog/orchestrion/runtime/built"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"
	"github.com/DataDog/dd-trace-go/v2/internal/otelc"
)

//dd:span arg:renamed
func spanWithRenamedContext(c context.Context) {}

func TestVerifyInstrumented(t *testing.T) {
	expect := built.WithOrchestrion || otelc.Enabled() || os.Getenv("TEST_EXPECT_SPANS") == "1"
	mt := mocktracer.Start()
	defer mt.Stop()

	s, ctx := tracer.StartSpanFromContext(t.Context(), "root")
	spanWithRenamedContext(ctx)
	s.Finish()
	spans := mt.FinishedSpans()
	t.Logf("ddspan count=%d", len(spans))
	if !expect {
		return
	}
	if len(spans) < 2 {
		t.Fatalf("expected >=2 spans (root + dd:span child), got %d", len(spans))
	}
	var root, child *mocktracer.Span
	for _, sp := range spans {
		if sp.OperationName() == "root" {
			root = sp
		} else {
			child = sp
		}
	}
	if root == nil || child == nil {
		t.Fatalf("expected root and child spans, got %d spans", len(spans))
	}
	if child.ParentID() != root.SpanID() {
		t.Fatalf("expected child ParentID %d == root SpanID %d", child.ParentID(), root.SpanID())
	}
	if got := child.Tag("arg"); got != "renamed" {
		t.Fatalf("expected child tag arg=%q, got %v", "renamed", got)
	}
}

func BenchmarkDDSpanDirective(b *testing.B) {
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
	s, ctx := tracer.StartSpanFromContext(context.Background(), "root")
	defer s.Finish()
	b.ReportAllocs()
	for b.Loop() {
		spanWithRenamedContext(ctx)
	}
}
