// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build runtimebench

package logcore

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/DataDog/go-libddwaf/v5"
	"github.com/rs/zerolog"
	"github.com/sirupsen/logrus"
	"go.opentelemetry.io/otel"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"
)

func startBenchTracer(b *testing.B) {
	b.Helper()
	if err := tracer.Start(
		tracer.WithTestDefaults(nil),
		tracer.WithLogger(testutils.DiscardLogger()),
		tracer.WithLogStartup(false),
		tracer.WithAppSecEnabled(false),
	); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(tracer.Stop)
}

//go:noinline
func zapLogWithCtx(ctx context.Context, l *zap.Logger) {
	l.Info("hello", zap.String("k", "v"))
}

func TestVerifyInstrumented(t *testing.T) {
	expect := os.Getenv("TEST_EXPECT_SPANS") == "1"
	mt := mocktracer.Start()
	defer mt.Stop()

	t.Run("Zap", func(t *testing.T) {
		var buf bytes.Buffer
		enc := zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig())
		l := zap.New(zapcore.NewCore(enc, zapcore.AddSync(&buf), zapcore.InfoLevel))
		s, ctx := tracer.StartSpanFromContext(t.Context(), "root")
		zapLogWithCtx(ctx, l)
		s.Finish()
		t.Logf("zap out: %s", strings.TrimSpace(buf.String()))
		if expect && !strings.Contains(buf.String(), "dd.trace_id") {
			t.Fatalf("expected dd.trace_id in zap log: %s", buf.String())
		}
	})

	t.Run("Slog", func(t *testing.T) {
		var buf bytes.Buffer
		l := slog.New(slog.NewJSONHandler(&buf, nil))
		s, ctx := tracer.StartSpanFromContext(t.Context(), "root")
		l.InfoContext(ctx, "hello", "k", "v")
		s.Finish()
		t.Logf("slog out: %s", strings.TrimSpace(buf.String()))
		if expect && !strings.Contains(buf.String(), "dd.trace_id") {
			t.Fatalf("expected dd.trace_id in slog log: %s", buf.String())
		}
	})

	t.Run("Zerolog", func(t *testing.T) {
		var buf bytes.Buffer
		l := zerolog.New(&buf)
		s, ctx := tracer.StartSpanFromContext(t.Context(), "root")
		l.Info().Ctx(ctx).Str("k", "v").Msg("hello")
		s.Finish()
		t.Logf("zerolog out: %s", strings.TrimSpace(buf.String()))
		if expect && !strings.Contains(buf.String(), "dd.trace_id") {
			t.Fatalf("expected dd.trace_id in zerolog log: %s", buf.String())
		}
	})

	t.Run("Logrus", func(t *testing.T) {
		var buf bytes.Buffer
		l := logrus.New()
		l.SetOutput(&buf)
		l.SetFormatter(&logrus.JSONFormatter{})
		s, ctx := tracer.StartSpanFromContext(t.Context(), "root")
		l.WithContext(ctx).Info("hello")
		s.Finish()
		t.Logf("logrus out: %s", strings.TrimSpace(buf.String()))
		if expect && !strings.Contains(buf.String(), "dd.trace_id") {
			t.Fatalf("expected dd.trace_id in logrus log: %s", buf.String())
		}
	})

	t.Run("OTelBridge", func(t *testing.T) {
		t.Setenv("DD_TRACE_OTEL_ENABLED", "true")
		mt.Reset()
		_, sp := otel.Tracer("bench").Start(t.Context(), "otel.op")
		sp.End()
		spans := mt.FinishedSpans()
		t.Logf("otel bridge count=%d", len(spans))
		if expect && len(spans) == 0 {
			t.Fatalf("expected >=1 span from otel bridge")
		}
	})
}

func BenchmarkZapInfo(b *testing.B) {
	startBenchTracer(b)
	enc := zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig())
	l := zap.New(zapcore.NewCore(enc, zapcore.AddSync(io.Discard), zapcore.InfoLevel))
	s, ctx := tracer.StartSpanFromContext(context.Background(), "root")
	defer s.Finish()
	b.ReportAllocs()
	for b.Loop() {
		zapLogWithCtx(ctx, l)
	}
}

func BenchmarkSlogInfo(b *testing.B) {
	startBenchTracer(b)
	l := slog.New(slog.NewJSONHandler(io.Discard, nil))
	s, ctx := tracer.StartSpanFromContext(context.Background(), "root")
	defer s.Finish()
	b.ReportAllocs()
	for b.Loop() {
		l.InfoContext(ctx, "hello", "k", "v")
	}
}

func BenchmarkSlogNew(b *testing.B) {
	startBenchTracer(b)
	h := slog.NewJSONHandler(io.Discard, nil)
	b.ReportAllocs()
	for b.Loop() {
		_ = slog.New(h)
	}
}

func BenchmarkZerologInfo(b *testing.B) {
	startBenchTracer(b)
	l := zerolog.New(io.Discard)
	s, ctx := tracer.StartSpanFromContext(context.Background(), "root")
	defer s.Finish()
	b.ReportAllocs()
	for b.Loop() {
		l.Info().Ctx(ctx).Str("k", "v").Msg("hello")
	}
}

func BenchmarkLogrusInfo(b *testing.B) {
	startBenchTracer(b)
	l := logrus.New()
	l.SetOutput(io.Discard)
	l.SetFormatter(&logrus.JSONFormatter{})
	s, ctx := tracer.StartSpanFromContext(context.Background(), "root")
	defer s.Finish()
	b.ReportAllocs()
	for b.Loop() {
		l.WithContext(ctx).Info("hello")
	}
}

func BenchmarkLogrusNew(b *testing.B) {
	startBenchTracer(b)
	b.ReportAllocs()
	for b.Loop() {
		_ = logrus.New()
	}
}

func BenchmarkOTelBridge(b *testing.B) {
	b.Setenv("DD_TRACE_OTEL_ENABLED", "true")
	startBenchTracer(b)
	tr := otel.Tracer("bench")
	s, ctx := tracer.StartSpanFromContext(context.Background(), "root")
	defer s.Finish()
	b.ReportAllocs()
	for b.Loop() {
		_, sp := tr.Start(ctx, "otel.op")
		sp.End()
	}
}

func BenchmarkOSOpenFile(b *testing.B) {
	startBenchTracer(b)
	b.ReportAllocs()
	for b.Loop() {
		f, err := os.Open("/dev/null")
		if err != nil {
			b.Fatal(err)
		}
		_ = f.Close()
	}
}

func BenchmarkOSOpenFileAppSecOn(b *testing.B) {
	if ok, err := libddwaf.Usable(); !ok {
		b.Skip("WAF is not available:", err)
	}
	if err := tracer.Start(
		tracer.WithTestDefaults(nil),
		tracer.WithLogger(testutils.DiscardLogger()),
		tracer.WithLogStartup(false),
		tracer.WithAppSecEnabled(true),
	); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(tracer.Stop)
	b.ReportAllocs()
	for b.Loop() {
		f, err := os.Open("/dev/null")
		if err != nil {
			b.Fatal(err)
		}
		_ = f.Close()
	}
}
