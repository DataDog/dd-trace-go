// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package slog

import (
	"context"
	"log/slog"
	"testing"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"
)

func BenchmarkHandlerHandle(b *testing.B) {
	tracer.Start(
		tracer.WithTraceEnabled(true),
		tracer.WithLogger(testutils.DiscardLogger()),
	)
	b.Cleanup(tracer.Stop)

	span, ctx := tracer.StartSpanFromContext(context.Background(), "bench")
	b.Cleanup(func() { span.Finish() })

	origLog128 := cfg.log128bits
	cfg.log128bits = true
	b.Cleanup(func() { cfg.log128bits = origLog128 })

	b.Run("Direct", func(b *testing.B) {
		cfg.log128bits = true
		h := WrapHandler(slog.DiscardHandler)
		rec := slog.Record{}
		b.ReportAllocs()
		for b.Loop() {
			if err := h.Handle(ctx, rec); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("Direct64Bit", func(b *testing.B) {
		cfg.log128bits = false
		h := WrapHandler(slog.DiscardHandler)
		rec := slog.Record{}
		b.ReportAllocs()
		for b.Loop() {
			if err := h.Handle(ctx, rec); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("CorrelatedByOuter", func(b *testing.B) {
		cfg.log128bits = true
		origOtelc := otelcEnabled
		otelcEnabled = func() bool { return true }
		b.Cleanup(func() { otelcEnabled = origOtelc })

		ids := correlatedIDs{traceID: "outer trace", spanID: "outer span"}
		markedCtx := markCorrelated(ctx, ids)
		h := &handler{wrapped: slog.DiscardHandler, rootIDs: ids}
		rec := slog.Record{}
		b.ReportAllocs()
		for b.Loop() {
			if err := h.Handle(markedCtx, rec); err != nil {
				b.Fatal(err)
			}
		}
	})
}
