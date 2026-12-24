// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package opentelemetry

import (
	"context"
	"testing"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// endAndExport ends sp, flushes the tracer, and returns the exported span.
func endAndExport(t *testing.T, sp oteltrace.Span, payloads chan traces) map[string]any {
	t.Helper()
	sp.End()
	tracer.Flush()
	p, err := waitForPayload(payloads)
	require.NoError(t, err)
	require.NotEmpty(t, p)
	require.NotEmpty(t, p[0])
	return p[0][0]
}

func exportedMeta(t *testing.T, exported map[string]any) map[string]any {
	t.Helper()
	meta, ok := exported["meta"].(map[string]any)
	require.True(t, ok, "exported span has no meta: %v", exported)
	return meta
}

func exportedMetrics(t *testing.T, exported map[string]any) map[string]any {
	t.Helper()
	metrics, ok := exported["metrics"].(map[string]any)
	require.True(t, ok, "exported span has no metrics: %v", exported)
	return metrics
}

// textMapOnlyPropagator accepts only tracer.TextMapCarrier, like a custom
// propagator that type-asserts its carrier.
type textMapOnlyPropagator struct{}

func (textMapOnlyPropagator) Inject(_ *tracer.SpanContext, carrier any) error {
	c := carrier.(tracer.TextMapCarrier) // Panics on any other carrier type.
	c.Set("traceparent", "00-5b8aa5a2d2c872e8321cf37308d69df1-051581bf3cb55c11-01")
	c.Set("tracestate", "dd=s:1,vendor=value")
	return nil
}

func (textMapOnlyPropagator) Extract(any) (*tracer.SpanContext, error) {
	return nil, tracer.ErrSpanContextNotFound
}

func TestSpanContextUsesTextMapCarrier(t *testing.T) {
	tp, _, cleanup := mockTracerProvider(t, tracer.WithPropagator(textMapOnlyPropagator{}))
	defer cleanup()

	_, sp := tp.Tracer("").Start(context.Background(), "op")
	defer sp.End()

	var sc oteltrace.SpanContext
	require.NotPanics(t, func() { sc = sp.SpanContext() })
	assert.True(t, sc.IsSampled())
	assert.Equal(t, "value", sc.TraceState().Get("vendor"))
	assert.Equal(t, "s:1", sc.TraceState().Get("dd"))
}

func TestSpanSliceAttributeReplacement(t *testing.T) {
	cases := []struct {
		name       string
		start      []attribute.KeyValue
		set        [][]attribute.KeyValue
		wantMeta   map[string]any
		absentMeta []string
	}{
		{
			name: "shorter slice",
			set: [][]attribute.KeyValue{
				{attribute.StringSlice("roles", []string{"reader", "writer"})},
				{attribute.StringSlice("roles", []string{"admin"})},
			},
			wantMeta:   map[string]any{"roles.0": "admin"},
			absentMeta: []string{"roles", "roles.1"},
		},
		{
			name:  "start slice replaced by shorter slice",
			start: []attribute.KeyValue{attribute.StringSlice("roles", []string{"reader", "writer"})},
			set: [][]attribute.KeyValue{
				{attribute.StringSlice("roles", []string{"admin"})},
			},
			wantMeta:   map[string]any{"roles.0": "admin"},
			absentMeta: []string{"roles", "roles.1"},
		},
		{
			name: "empty slice",
			set: [][]attribute.KeyValue{
				{attribute.StringSlice("roles", []string{"reader", "writer"})},
				{attribute.StringSlice("roles", nil)},
			},
			absentMeta: []string{"roles", "roles.0", "roles.1"},
		},
		{
			name:  "slice replaced by scalar",
			start: []attribute.KeyValue{attribute.StringSlice("roles", []string{"reader", "writer"})},
			set: [][]attribute.KeyValue{
				{attribute.String("roles", "admin")},
			},
			wantMeta:   map[string]any{"roles": "admin"},
			absentMeta: []string{"roles.0", "roles.1"},
		},
		{
			name: "scalar replaced by slice",
			set: [][]attribute.KeyValue{
				{attribute.String("roles", "admin")},
				{attribute.StringSlice("roles", []string{"reader", "writer"})},
			},
			wantMeta:   map[string]any{"roles.0": "reader", "roles.1": "writer"},
			absentMeta: []string{"roles"},
		},
		{
			name:  "start scalar replaced by slice",
			start: []attribute.KeyValue{attribute.String("roles", "admin")},
			set: [][]attribute.KeyValue{
				{attribute.StringSlice("roles", []string{"reader"})},
			},
			wantMeta:   map[string]any{"roles.0": "reader"},
			absentMeta: []string{"roles"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tp, payloads, cleanup := mockTracerProvider(t)
			defer cleanup()

			_, sp := tp.Tracer("").Start(context.Background(), "op", oteltrace.WithAttributes(tc.start...))
			for _, kv := range tc.set {
				sp.SetAttributes(kv...)
			}
			meta := exportedMeta(t, endAndExport(t, sp, payloads))
			for k, v := range tc.wantMeta {
				assert.Equal(t, v, meta[k], "meta key %q", k)
			}
			for _, k := range tc.absentMeta {
				assert.NotContains(t, meta, k)
			}
		})
	}
}

func TestSpanOperationNameClearsOverwrittenAttributes(t *testing.T) {
	cases := []struct {
		name     string
		kind     oteltrace.SpanKind
		startOpt []tracer.StartSpanOption
		start    []attribute.KeyValue
		set      [][]attribute.KeyValue
		want     string
	}{
		{
			name: "db.system overwritten with empty string",
			kind: oteltrace.SpanKindClient,
			set: [][]attribute.KeyValue{
				{attribute.String("db.system", "redis")},
				{attribute.String("db.system", "")},
			},
			want: "client.request",
		},
		{
			name:  "start db.system overwritten with non-string",
			kind:  oteltrace.SpanKindClient,
			start: []attribute.KeyValue{attribute.String("db.system", "postgresql")},
			set: [][]attribute.KeyValue{
				{attribute.Int("db.system", 1)},
			},
			want: "client.request",
		},
		{
			name:     "start option db.system overwritten with empty string",
			kind:     oteltrace.SpanKindClient,
			startOpt: []tracer.StartSpanOption{tracer.Tag("db.system", "redis")},
			set: [][]attribute.KeyValue{
				{attribute.String("db.system", "")},
			},
			want: "client.request",
		},
		{
			name: "db.system overwritten with another value",
			kind: oteltrace.SpanKindClient,
			set: [][]attribute.KeyValue{
				{attribute.String("db.system", "redis")},
				{attribute.String("db.system", "MySQL")},
			},
			want: "mysql.query",
		},
		{
			name: "messaging.operation overwritten with empty string",
			kind: oteltrace.SpanKindProducer,
			set: [][]attribute.KeyValue{
				{attribute.String("messaging.system", "kafka"), attribute.String("messaging.operation", "publish")},
				{attribute.String("messaging.operation", "")},
			},
			want: "producer",
		},
		{
			name: "network.protocol.name overwritten with empty string",
			kind: oteltrace.SpanKindServer,
			set: [][]attribute.KeyValue{
				{attribute.String("network.protocol.name", "amqp")},
				{attribute.String("network.protocol.name", "")},
			},
			want: "server.request",
		},
		{
			name: "graphql.operation.type overwritten with empty string",
			set: [][]attribute.KeyValue{
				{attribute.String("graphql.operation.type", "query")},
				{attribute.String("graphql.operation.type", "")},
			},
			want: "internal",
		},
		{
			name: "graphql.operation.type overwritten with non-string",
			set: [][]attribute.KeyValue{
				{attribute.String("graphql.operation.type", "query")},
				{attribute.Bool("graphql.operation.type", true)},
			},
			want: "internal",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tp, payloads, cleanup := mockTracerProvider(t)
			defer cleanup()

			ctx := context.Background()
			if len(tc.startOpt) > 0 {
				ctx = ContextWithStartOptions(ctx, tc.startOpt...)
			}
			_, sp := tp.Tracer("").Start(ctx, "op",
				oteltrace.WithSpanKind(tc.kind), oteltrace.WithAttributes(tc.start...))
			for _, kv := range tc.set {
				sp.SetAttributes(kv...)
			}
			exported := endAndExport(t, sp, payloads)
			assert.Equal(t, tc.want, exported["name"])
		})
	}
}

func TestSpanManualSamplingAttributesUseFinalValue(t *testing.T) {
	cases := []struct {
		name  string
		start []attribute.KeyValue
		set   []attribute.KeyValue
		want  float64
	}{
		{
			name: "manual.drop set then cleared",
			set:  []attribute.KeyValue{attribute.Bool(ext.ManualDrop, true), attribute.Bool(ext.ManualDrop, false)},
			want: ext.PriorityAutoKeep,
		},
		{
			name:  "start manual.drop cleared",
			start: []attribute.KeyValue{attribute.Bool(ext.ManualDrop, true)},
			set:   []attribute.KeyValue{attribute.Bool(ext.ManualDrop, false)},
			want:  ext.PriorityAutoKeep,
		},
		{
			name:  "start manual.keep cleared",
			start: []attribute.KeyValue{attribute.Bool(ext.ManualKeep, true)},
			set:   []attribute.KeyValue{attribute.Bool(ext.ManualKeep, false)},
			want:  ext.PriorityAutoKeep,
		},
		{
			name: "manual.keep kept",
			set:  []attribute.KeyValue{attribute.Bool(ext.ManualKeep, true)},
			want: ext.PriorityUserKeep,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tp, payloads, cleanup := mockTracerProvider(t)
			defer cleanup()

			_, sp := tp.Tracer("").Start(context.Background(), "op", oteltrace.WithAttributes(tc.start...))
			for _, kv := range tc.set {
				sp.SetAttributes(kv)
			}
			p, ok := sp.(*span).DD.Context().SamplingPriority()
			require.True(t, ok)
			assert.Equal(t, ext.PriorityAutoKeep, p, "the sampling decision must not change before End")

			metrics := exportedMetrics(t, endAndExport(t, sp, payloads))
			assert.Equal(t, tc.want, metrics["_sampling_priority_v1"])
		})
	}
}

func TestSpanResourceWritesWaitForEnd(t *testing.T) {
	cases := []struct {
		name          string
		otelSemantics bool
		update        func(oteltrace.Span)
		want          string
	}{
		{
			name:          "SetName with OTel semantics",
			otelSemantics: true,
			update:        func(sp oteltrace.Span) { sp.SetName("renamed") },
			want:          "renamed",
		},
		{
			name:          "SetName then resource.name with OTel semantics",
			otelSemantics: true,
			update: func(sp oteltrace.Span) {
				sp.SetName("renamed")
				sp.SetAttributes(attribute.String(ext.ResourceName, "from-attribute"))
			},
			want: "from-attribute",
		},
		{
			name:          "resource.name then SetName with OTel semantics",
			otelSemantics: true,
			update: func(sp oteltrace.Span) {
				sp.SetAttributes(attribute.String(ext.ResourceName, "from-attribute"))
				sp.SetName("renamed")
			},
			want: "renamed",
		},
		{
			name:   "resource.name with Datadog semantics",
			update: func(sp oteltrace.Span) { sp.SetAttributes(attribute.String(ext.ResourceName, "from-attribute")) },
			want:   "from-attribute",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.otelSemantics {
				tp, payloads, cleanup := mockTracerProvider(t)
				defer cleanup()
				_, sp := tp.Tracer("").Start(context.Background(), "original")
				tc.update(sp)
				assertResourceUnchangedBeforeEnd(t, sp)
				assert.Equal(t, tc.want, endAndExport(t, sp, payloads)["resource"])
				return
			}
			// The flag is resolved when the provider is created. Reload on cleanup so
			// it does not leak to other tests.
			t.Cleanup(func() { internalconfig.CreateNew() })
			t.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", "true")
			tp, payloads, cleanup := mockOTLPTracerProvider(t)
			defer cleanup()
			_, sp := tp.Tracer("").Start(context.Background(), "original")
			tc.update(sp)
			assertResourceUnchangedBeforeEnd(t, sp)
			sp.End()
			tracer.Flush()
			payload, err := waitForOTLPPayload(payloads)
			require.NoError(t, err)
			spans := spansFromOTLPPayload(payload)
			require.Len(t, spans, 1)
			assert.Equal(t, tc.want, spans[0].Name)
		})
	}
}

// assertResourceUnchangedBeforeEnd checks that sp did not write its resource to DD
// yet. That write can change the pprof labels of the calling goroutine, so only End
// does it.
func assertResourceUnchangedBeforeEnd(t *testing.T, sp oteltrace.Span) {
	t.Helper()
	assert.Equal(t, "original", sp.(*span).DD.AsMap()[ext.ResourceName])
}

func TestSpanOperationNameAttributes(t *testing.T) {
	cases := []struct {
		name   string
		start  []attribute.KeyValue
		update func(oteltrace.Span)
		want   string
	}{
		{
			name:  "start span.name is lowercased",
			start: []attribute.KeyValue{attribute.String(ext.SpanName, "Upper.Name")},
			want:  "upper.name",
		},
		{
			name:  "start operation.name is lowercased",
			start: []attribute.KeyValue{attribute.String("operation.name", "Upper.Name")},
			want:  "upper.name",
		},
		{
			name: "non-string span.name then string span.name",
			update: func(sp oteltrace.Span) {
				sp.SetAttributes(attribute.Int(ext.SpanName, 1))
				sp.SetAttributes(attribute.String(ext.SpanName, "Final.Name"))
			},
			want: "final.name",
		},
		{
			name:  "start non-string span.name then SetName",
			start: []attribute.KeyValue{attribute.Int(ext.SpanName, 1)},
			update: func(sp oteltrace.Span) {
				sp.SetName("Final.Name")
			},
			want: "final.name",
		},
		{
			name: "non-string span.name then SetName",
			update: func(sp oteltrace.Span) {
				sp.SetAttributes(attribute.Int(ext.SpanName, 1))
				sp.SetName("Final.Name")
			},
			want: "final.name",
		},
		{
			name: "SetName then operation.name",
			update: func(sp oteltrace.Span) {
				sp.SetName("first")
				sp.SetAttributes(attribute.String("operation.name", "Second"))
			},
			want: "second",
		},
		{
			name: "operation.name then SetName",
			update: func(sp oteltrace.Span) {
				sp.SetAttributes(attribute.String("operation.name", "first"))
				sp.SetName("Second")
			},
			want: "second",
		},
		{
			name: "string span.name then non-string span.name keeps the start name",
			update: func(sp oteltrace.Span) {
				sp.SetAttributes(attribute.String(ext.SpanName, "first"))
				sp.SetAttributes(attribute.Int(ext.SpanName, 1))
			},
			want: "op",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tp, payloads, cleanup := mockTracerProvider(t)
			defer cleanup()

			_, sp := tp.Tracer("").Start(context.Background(), "op", oteltrace.WithAttributes(tc.start...))
			if tc.update != nil {
				tc.update(sp)
			}
			assert.Equal(t, tc.want, endAndExport(t, sp, payloads)["name"])
		})
	}
}
