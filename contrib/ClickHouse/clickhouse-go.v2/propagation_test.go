// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package clickhouse

import (
	"context"
	"encoding/binary"
	"strconv"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	oteltrace "go.opentelemetry.io/otel/trace"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"
)

func TestNativeSpanPropagation(t *testing.T) {
	t.Run("noop tracer", func(t *testing.T) {
		span, ctx := tracer.StartSpanFromContext(t.Context(), "noop")
		defer span.Finish()
		assert.Equal(t, ctx, withClickHouseSpan(ctx, span.Context()))
	})

	styleTests := []struct {
		name       string
		injectEnv  string
		priority   string
		wantInject bool
		wantFlags  oteltrace.TraceFlags
	}{
		{name: "default sampled", priority: "1", wantInject: true, wantFlags: oteltrace.FlagsSampled},
		{name: "default unsampled", priority: "0", wantInject: true, wantFlags: 0},
		{name: "datadog sampled", injectEnv: "datadog", priority: "1", wantInject: true, wantFlags: oteltrace.FlagsSampled},
		{name: "datadog unsampled", injectEnv: "datadog", priority: "0", wantInject: true, wantFlags: 0},
		{name: "b3 multi sampled", injectEnv: "b3multi", priority: "1", wantInject: true, wantFlags: oteltrace.FlagsSampled},
		{name: "b3 single sampled", injectEnv: "b3 single header", priority: "1", wantInject: true, wantFlags: oteltrace.FlagsSampled},
		{name: "disabled none", injectEnv: "none", priority: "1", wantInject: false},
		{name: "baggage only", injectEnv: "baggage", priority: "1", wantInject: false},
	}
	for _, tt := range styleTests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DD_TRACE_PROPAGATION_STYLE_INJECT", tt.injectEnv)
			mt := mocktracer.Start()
			defer mt.Stop()

			parent, err := tracer.Extract(tracer.TextMapCarrier{
				"x-datadog-trace-id":          "1",
				"x-datadog-parent-id":         "2",
				"x-datadog-sampling-priority": tt.priority,
			})
			require.NoError(t, err)
			span := tracer.StartSpan("clickhouse.query", tracer.ChildOf(parent))
			defer span.Finish()

			sc, ok := injectedSpanContext(span.Context())
			assert.Equal(t, tt.wantInject, ok)
			if !tt.wantInject {
				ctx := t.Context()
				assert.Equal(t, ctx, withClickHouseSpan(ctx, span.Context()))
				return
			}
			require.True(t, sc.IsValid())
			assert.Equal(t, oteltrace.TraceID(span.Context().TraceIDBytes()), sc.TraceID())
			var wantSpanID oteltrace.SpanID
			binary.BigEndian.PutUint64(wantSpanID[:], span.Context().SpanID())
			assert.Equal(t, wantSpanID, sc.SpanID())
			assert.Equal(t, tt.wantFlags, sc.TraceFlags())
		})
	}

	t.Run("custom datadog trace header", func(t *testing.T) {
		prop := tracer.NewPropagator(&tracer.PropagatorConfig{
			TraceHeader:    "x-custom-trace-id",
			ParentHeader:   "x-custom-parent-id",
			PriorityHeader: "x-custom-priority",
			InjectStyle:    "datadog",
		})
		require.NoError(t, tracer.Start(
			tracer.WithPropagator(prop),
			tracer.WithLogStartup(false),
			tracer.WithLogger(testutils.DiscardLogger()),
		))
		defer tracer.Stop()

		span := tracer.StartSpan("clickhouse.query")
		defer span.Finish()

		sc, ok := injectedSpanContext(span.Context())
		require.True(t, ok)
		assert.Equal(t, oteltrace.TraceID(span.Context().TraceIDBytes()), sc.TraceID())
		var wantSpanID oteltrace.SpanID
		binary.BigEndian.PutUint64(wantSpanID[:], span.Context().SpanID())
		assert.Equal(t, wantSpanID, sc.SpanID())
	})

	t.Run("rejects non-trace and incomplete custom propagators", func(t *testing.T) {
		cases := []struct {
			name   string
			inject func(ctx *tracer.SpanContext, w tracer.TextMapWriter)
		}{
			{
				name: "metadata only",
				inject: func(_ *tracer.SpanContext, w tracer.TextMapWriter) {
					w.Set("x-request-id", "req-123")
				},
			},
			{
				name: "single coinciding trace id header",
				inject: func(ctx *tracer.SpanContext, w tracer.TextMapWriter) {
					w.Set("x-request-id", strconv.FormatUint(ctx.SpanID(), 10))
				},
			},
			{
				name: "malformed traceparent only",
				inject: func(_ *tracer.SpanContext, w tracer.TextMapWriter) {
					w.Set("traceparent", "not-a-traceparent")
				},
			},
			{
				name: "b3 sampling only",
				inject: func(_ *tracer.SpanContext, w tracer.TextMapWriter) {
					w.Set("b3", "1")
				},
			},
			{
				name: "b3 trace id without span id",
				inject: func(ctx *tracer.SpanContext, w tracer.TextMapWriter) {
					w.Set("x-b3-traceid", ctx.TraceID())
				},
			},
			{
				name: "cleared traceparent mixed case",
				inject: func(ctx *tracer.SpanContext, w tracer.TextMapWriter) {
					_ = tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "tracecontext"}).Inject(ctx, w)
					w.Set("Traceparent", "   ")
				},
			},
			{
				name: "cleared datadog headers",
				inject: func(ctx *tracer.SpanContext, w tracer.TextMapWriter) {
					_ = tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog"}).Inject(ctx, w)
					w.Set("X-Datadog-Trace-Id", "")
				},
			},
			{
				name: "overwritten datadog header",
				inject: func(ctx *tracer.SpanContext, w tracer.TextMapWriter) {
					_ = tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog"}).Inject(ctx, w)
					w.Set("x-datadog-parent-id", "not-a-span-id")
				},
			},
			{
				name: "cleared datadog trace id with matching legacy baggage",
				inject: func(ctx *tracer.SpanContext, w tracer.TextMapWriter) {
					_ = tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog"}).Inject(ctx, w)
					w.Set("x-datadog-trace-id", "")
					traceBytes := ctx.TraceIDBytes()
					w.Set(tracer.DefaultBaggageHeaderPrefix+"id", strconv.FormatUint(binary.BigEndian.Uint64(traceBytes[8:]), 10))
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				require.NoError(t, tracer.Start(
					tracer.WithPropagator(funcPropagator(tc.inject)),
					tracer.WithLogStartup(false),
					tracer.WithLogger(testutils.DiscardLogger()),
				))
				defer tracer.Stop()

				span := tracer.StartSpan("clickhouse.query")
				defer span.Finish()

				_, ok := injectedSpanContext(span.Context())
				assert.False(t, ok)
			})
		}
	})

	t.Run("surviving format after another format is cleared", func(t *testing.T) {
		prop := funcPropagator(func(ctx *tracer.SpanContext, w tracer.TextMapWriter) {
			_ = tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext"}).Inject(ctx, w)
			w.Set("Traceparent", "")
		})
		require.NoError(t, tracer.Start(
			tracer.WithPropagator(prop),
			tracer.WithLogStartup(false),
			tracer.WithLogger(testutils.DiscardLogger()),
		))
		defer tracer.Stop()

		span := tracer.StartSpan("clickhouse.query")
		defer span.Finish()

		sc, ok := injectedSpanContext(span.Context())
		require.True(t, ok)
		assert.Equal(t, oteltrace.TraceID(span.Context().TraceIDBytes()), sc.TraceID())
	})

	t.Run("skips injection when unused", func(t *testing.T) {
		prop := &countingPropagator{Propagator: tracer.NewPropagator(nil)}
		require.NoError(t, tracer.Start(
			tracer.WithPropagator(prop),
			tracer.WithLogStartup(false),
			tracer.WithLogger(testutils.DiscardLogger()),
		))
		defer tracer.Stop()

		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()

		// HTTP via Open, raw Wrap, and re-wrapped tracedConn must all skip tracer.Inject.
		httpOpen, err := Open(&clickhouse.Options{Protocol: clickhouse.HTTP})
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, httpOpen.Close()) })
		_ = httpOpen.Exec(canceledCtx, "SELECT 1")
		_ = Wrap(httpOpen, WithService("rewrapped")).Exec(canceledCtx, "SELECT 1")

		rawHTTP, err := clickhouse.Open(&clickhouse.Options{Protocol: clickhouse.HTTP})
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, rawHTTP.Close()) })
		_ = Wrap(rawHTTP).Exec(canceledCtx, "SELECT 1")

		// Custom DialStrategy can override transport to HTTP, so Open, raw Wrap, and re-wrap skip injection.
		customDialOpts := &clickhouse.Options{
			Protocol:     clickhouse.Native,
			DialStrategy: clickhouse.DefaultDialStrategy,
		}
		dialOpen, err := Open(customDialOpts)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, dialOpen.Close()) })
		_ = dialOpen.Exec(canceledCtx, "SELECT 1")
		_ = Wrap(dialOpen, WithService("rewrapped")).Exec(canceledCtx, "SELECT 1")

		rawDial, err := clickhouse.Open(customDialOpts)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, rawDial.Close()) })
		_ = Wrap(rawDial).Exec(canceledCtx, "SELECT 1")

		// Opaque/decorated connections skip injection because their transport is unknown.
		require.NoError(t, Wrap(&mockConn{}).Exec(t.Context(), "SELECT 1"))

		// Format methods are HTTP-only and skip injection even on native connections.
		nativeOpen, err := Open(&clickhouse.Options{Protocol: clickhouse.Native})
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, nativeOpen.Close()) })
		_, _ = nativeOpen.QueryFormat(canceledCtx, "CSV", "SELECT 1")
		_ = nativeOpen.InsertFormat(canceledCtx, "CSV", "INSERT INTO t", nil)
		assert.Zero(t, prop.injects)

		// Caller-supplied clickhouse.WithSpan skips injection and is preserved unchanged.
		callerSpan := oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
			TraceID:    oteltrace.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
			SpanID:     oteltrace.SpanID{1, 2, 3, 4, 5, 6, 7, 8},
			TraceFlags: oteltrace.FlagsSampled,
		})
		callerCtx := clickhouse.Context(t.Context(), clickhouse.WithSpan(callerSpan))
		callerMock := &mockConn{}
		require.NoError(t, wrap(callerMock, true).Exec(callerCtx, "SELECT 1"))
		assert.Zero(t, prop.injects)
		var gotOpts, wantOpts clickhouse.QueryOptions
		clickhouse.Context(callerMock.ctx, func(o *clickhouse.QueryOptions) error {
			gotOpts = *o
			return nil
		})
		clickhouse.Context(callerCtx, func(o *clickhouse.QueryOptions) error {
			wantOpts = *o
			return nil
		})
		assert.Equal(t, wantOpts, gotOpts)

		// Native via Open, raw Wrap, and re-wrapped tracedConn each invoke tracer.Inject once.
		_ = nativeOpen.Exec(canceledCtx, "SELECT 1")
		assert.Equal(t, 1, prop.injects)

		_ = Wrap(nativeOpen, WithService("rewrapped")).Exec(canceledCtx, "SELECT 1")
		assert.Equal(t, 2, prop.injects)

		rawNative, err := clickhouse.Open(&clickhouse.Options{Protocol: clickhouse.Native})
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, rawNative.Close()) })
		_ = Wrap(rawNative).Exec(canceledCtx, "SELECT 1")
		assert.Equal(t, 3, prop.injects)
	})
}

type countingPropagator struct {
	tracer.Propagator
	injects int
}

func (p *countingPropagator) Inject(ctx *tracer.SpanContext, carrier any) error {
	p.injects++
	return p.Propagator.Inject(ctx, carrier)
}

type funcPropagator func(ctx *tracer.SpanContext, w tracer.TextMapWriter)

func (f funcPropagator) Inject(ctx *tracer.SpanContext, carrier any) error {
	if w, ok := carrier.(tracer.TextMapWriter); ok {
		f(ctx, w)
	}
	return nil
}

func (funcPropagator) Extract(any) (*tracer.SpanContext, error) {
	return nil, tracer.ErrSpanContextNotFound
}
