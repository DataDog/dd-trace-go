// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package zerolog

import (
	"context"
	"io"
	"testing"

	"github.com/rs/zerolog"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"
)

func BenchmarkDDContextLogHook(b *testing.B) {
	tracer.Start(
		tracer.WithTraceEnabled(true),
		tracer.WithLogger(testutils.DiscardLogger()),
	)
	b.Cleanup(tracer.Stop)

	span, ctx := tracer.StartSpanFromContext(context.Background(), "bench")
	b.Cleanup(func() { span.Finish() })

	origLog128 := cfg.log128bits
	b.Cleanup(func() { cfg.log128bits = origLog128 })

	logger := zerolog.New(io.Discard).Hook(DDContextLogHook{})

	b.Run("128bit", func(b *testing.B) {
		cfg.log128bits = true
		b.ReportAllocs()
		for b.Loop() {
			logger.Info().Ctx(ctx).Msg("hello")
		}
	})

	b.Run("64bit", func(b *testing.B) {
		cfg.log128bits = false
		b.ReportAllocs()
		for b.Loop() {
			logger.Info().Ctx(ctx).Msg("hello")
		}
	})
}
