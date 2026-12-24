// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package slog

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"
)

// passthrough forwards every call to next, like a third-party handler built
// around logger.Handler().
type passthrough struct {
	next slog.Handler
}

func (h passthrough) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h passthrough) Handle(ctx context.Context, r slog.Record) error {
	return h.next.Handle(ctx, r)
}

func (h passthrough) WithAttrs(attrs []slog.Attr) slog.Handler {
	return passthrough{next: h.next.WithAttrs(attrs)}
}

func (h passthrough) WithGroup(name string) slog.Handler {
	return passthrough{next: h.next.WithGroup(name)}
}

func setOtelcEnabled(t *testing.T, enabled bool) {
	orig := otelcEnabled
	otelcEnabled = func() bool { return enabled }
	t.Cleanup(func() { otelcEnabled = orig })
}

func startSpan(t *testing.T) context.Context {
	tracer.Start(
		tracer.WithTraceEnabled(true),
		tracer.WithLogger(testutils.DiscardLogger()),
	)
	t.Cleanup(tracer.Stop)
	span, ctx := tracer.StartSpanFromContext(context.Background(), "test")
	t.Cleanup(func() { span.Finish() })
	return ctx
}

func TestCorrelatedByOuterSkipsTraceIDFormatting(t *testing.T) {
	setOtelcEnabled(t, true)
	// Avoid real tracer workers in this process-wide allocation check.
	mt := mocktracer.Start()
	t.Cleanup(mt.Stop)
	span, ctx := tracer.StartSpanFromContext(context.Background(), "test", tracer.WithSpanID(123456789))
	span.Finish()
	mt.Stop()
	ids := correlatedIDs{traceID: "outer trace", spanID: "outer span"}
	ctx = markCorrelated(ctx, ids)
	h := &handler{wrapped: slog.DiscardHandler, rootIDs: ids}
	orig := cfg.log128bits
	t.Cleanup(func() { cfg.log128bits = orig })
	for _, log128bits := range []bool{true, false} {
		cfg.log128bits = log128bits
		allocs := testing.AllocsPerRun(100, func() {
			if err := h.Handle(ctx, slog.Record{}); err != nil {
				t.Fatal(err)
			}
		})
		assert.Zero(t, allocs, "log128bits=%v", log128bits)
	}
}

func TestNestedHandler(t *testing.T) {
	for _, tc := range []struct {
		name   string
		otelc  bool
		traces int
	}{
		{name: "otelc", otelc: true, traces: 1},
		{name: "plain", otelc: false, traces: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setOtelcEnabled(t, tc.otelc)
			ctx := startSpan(t)

			var b bytes.Buffer
			inner := WrapHandler(slog.NewJSONHandler(&b, nil))
			slog.New(WrapHandler(passthrough{next: inner})).InfoContext(ctx, "nested")

			assert.Equal(t, tc.traces, strings.Count(b.String(), `"`+ext.LogKeyTraceID+`"`), b.String())
			assert.Equal(t, tc.traces, strings.Count(b.String(), `"`+ext.LogKeySpanID+`"`), b.String())
		})
	}
}

func TestNestedHandlerInnerGroup(t *testing.T) {
	setOtelcEnabled(t, true)
	ctx := startSpan(t)

	var b bytes.Buffer
	inner := WrapHandler(slog.NewJSONHandler(&b, nil)).WithGroup("g")
	slog.New(WrapHandler(passthrough{next: inner})).InfoContext(ctx, "nested", "key", "value")

	// The outer handler's IDs go into the group the inner one has open, so the
	// inner one still adds them at the root level.
	var entry map[string]any
	require.NoError(t, json.Unmarshal(b.Bytes(), &entry))
	assert.Contains(t, entry, ext.LogKeyTraceID)
	assert.Contains(t, entry, ext.LogKeySpanID)
	require.IsType(t, map[string]any{}, entry["g"])
	assert.Contains(t, entry["g"], ext.LogKeyTraceID)
}

func TestNestedHandlerOuterGroup(t *testing.T) {
	setOtelcEnabled(t, true)
	ctx := startSpan(t)

	for name, wrap := range map[string]func(slog.Handler) slog.Handler{
		"direct":      func(h slog.Handler) slog.Handler { return h },
		"passthrough": func(h slog.Handler) slog.Handler { return passthrough{next: h} },
	} {
		t.Run(name, func(t *testing.T) {
			var b bytes.Buffer
			inner := WrapHandler(slog.NewJSONHandler(&b, nil))
			slog.New(WrapHandler(wrap(inner))).WithGroup("g").InfoContext(ctx, "nested", "key", "value")

			// The outer handler adds its IDs at the root level before it opens
			// its groups on the inner one, which must not add them again.
			assert.Equal(t, 1, strings.Count(b.String(), `"`+ext.LogKeyTraceID+`"`), b.String())
			assert.Equal(t, 1, strings.Count(b.String(), `"`+ext.LogKeySpanID+`"`), b.String())
			var entry map[string]any
			require.NoError(t, json.Unmarshal(b.Bytes(), &entry))
			assert.Contains(t, entry, ext.LogKeyTraceID)
			assert.Equal(t, map[string]any{"key": "value"}, entry["g"])
		})
	}
}

// clearing preformats the attributes and clears the slice, which slog.Handler
// allows because the handler owns it.
type clearing struct {
	next slog.Handler
}

func (h clearing) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h clearing) Handle(ctx context.Context, r slog.Record) error {
	return h.next.Handle(ctx, r)
}

func (h clearing) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := h.next.WithAttrs(slices.Clone(attrs))
	clear(attrs)
	return clearing{next: next}
}

func (h clearing) WithGroup(name string) slog.Handler {
	return clearing{next: h.next.WithGroup(name)}
}

func TestNestedHandlerDedup(t *testing.T) {
	setOtelcEnabled(t, true)
	ctx := startSpan(t)

	for name, newInner := range map[string]func(*bytes.Buffer) slog.Handler{
		"empty group": func(b *bytes.Buffer) slog.Handler {
			return WrapHandler(slog.NewJSONHandler(b, nil)).WithGroup("")
		},
		"wrapped handler clears attrs": func(b *bytes.Buffer) slog.Handler {
			return WrapHandler(clearing{next: slog.NewJSONHandler(b, nil)})
		},
	} {
		t.Run(name, func(t *testing.T) {
			var b bytes.Buffer
			slog.New(WrapHandler(passthrough{next: newInner(&b)})).InfoContext(ctx, "nested")

			assert.Equal(t, 1, strings.Count(b.String(), `"`+ext.LogKeyTraceID+`"`), b.String())
			assert.Equal(t, 1, strings.Count(b.String(), `"`+ext.LogKeySpanID+`"`), b.String())
		})
	}
}

func TestNestedHandlerStaleTraceID(t *testing.T) {
	setOtelcEnabled(t, true)
	ctx := startSpan(t)
	span, ok := tracer.SpanFromContext(ctx)
	require.True(t, ok)

	var b bytes.Buffer
	inner := slog.New(WrapHandler(slog.NewJSONHandler(&b, nil))).
		With(ext.LogKeyTraceID, "old").
		WithGroup("g").
		Handler()
	slog.New(WrapHandler(passthrough{next: inner})).InfoContext(ctx, "nested", "key", "value")

	// A dd.trace_id the application set is not the outer handler's, so the
	// inner one adds the current IDs at the root level. The last value wins.
	var entry map[string]any
	require.NoError(t, json.Unmarshal(b.Bytes(), &entry))
	assert.Equal(t, span.Context().TraceID(), entry[ext.LogKeyTraceID], b.String())
	assert.Equal(t, strconv.FormatUint(span.Context().SpanID(), 10), entry[ext.LogKeySpanID], b.String())
}
