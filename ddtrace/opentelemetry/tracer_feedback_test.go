// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package opentelemetry

import (
	"context"
	"runtime/pprof"
	"sync"
	"testing"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// spanKindSampler keeps every span and records the span.kind tag that it sees
// the first time it samples a span.
type spanKindSampler struct {
	mu      sync.Mutex
	sampled bool
	kind    any
}

func (s *spanKindSampler) Sample(span *tracer.Span) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.sampled {
		s.sampled = true
		s.kind = span.AsMap()[ext.SpanKind]
	}
	return true
}

func (s *spanKindSampler) firstKind() (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.kind, s.sampled
}

func TestStartSpanKindVisibleToSampler(t *testing.T) {
	sampler := &spanKindSampler{}
	_, payloads, cleanup := mockTracerProvider(t, tracer.WithSampler(sampler))
	defer cleanup()

	_, sp := otel.Tracer("").Start(context.Background(), "op", oteltrace.WithSpanKind(oteltrace.SpanKindServer))
	kind, sampled := sampler.firstKind()
	require.True(t, sampled)
	assert.Equal(t, "server", kind)
	sp.End()

	tracer.Flush()
	p, err := waitForPayload(payloads)
	require.NoError(t, err)
	assert.Equal(t, "server", p[0][0]["meta"].(map[string]any)[ext.SpanKind])
}

func TestStartContextOptionOverridesSpanKind(t *testing.T) {
	sampler := &spanKindSampler{}
	_, payloads, cleanup := mockTracerProvider(t, tracer.WithSampler(sampler))
	defer cleanup()

	ctx := ContextWithStartOptions(context.Background(), tracer.Tag(ext.SpanKind, "custom"))
	_, sp := otel.Tracer("").Start(ctx, "op", oteltrace.WithSpanKind(oteltrace.SpanKindServer))
	kind, sampled := sampler.firstKind()
	require.True(t, sampled)
	assert.Equal(t, "custom", kind)
	sp.End()

	tracer.Flush()
	p, err := waitForPayload(payloads)
	require.NoError(t, err)
	assert.Equal(t, "custom", p[0][0]["meta"].(map[string]any)[ext.SpanKind])
}

func TestStartSpanKindAttributeOverridesExportedTag(t *testing.T) {
	sampler := &spanKindSampler{}
	_, payloads, cleanup := mockTracerProvider(t, tracer.WithSampler(sampler))
	defer cleanup()

	_, sp := otel.Tracer("").Start(context.Background(), "op",
		oteltrace.WithSpanKind(oteltrace.SpanKindServer),
		oteltrace.WithAttributes(attribute.String(ext.SpanKind, "client")),
	)
	kind, sampled := sampler.firstKind()
	require.True(t, sampled)
	assert.Equal(t, "server", kind)
	sp.End()

	tracer.Flush()
	p, err := waitForPayload(payloads)
	require.NoError(t, err)
	assert.Equal(t, "client", p[0][0]["meta"].(map[string]any)[ext.SpanKind])
}

func TestDefaultSpanKindOverridesAttribute(t *testing.T) {
	_, payloads, cleanup := mockTracerProvider(t)
	defer cleanup()

	_, sp := otel.Tracer("").Start(context.Background(), "op",
		oteltrace.WithAttributes(attribute.String(ext.SpanKind, "client")),
	)
	sp.End()

	tracer.Flush()
	p, err := waitForPayload(payloads)
	require.NoError(t, err)
	assert.Equal(t, "internal", p[0][0]["name"])
	assert.Equal(t, "internal", p[0][0]["meta"].(map[string]any)[ext.SpanKind])
}

func TestStartOptionTagWinsOverGlobalTag(t *testing.T) {
	_, payloads, cleanup := mockTracerProvider(t, tracer.WithGlobalTag("region", "us"))
	defer cleanup()

	ctx := ContextWithStartOptions(context.Background(), tracer.Tag("region", "eu"))
	_, sp := otel.Tracer("").Start(ctx, "op")
	sp.End()

	tracer.Flush()
	p, err := waitForPayload(payloads)
	require.NoError(t, err)
	assert.Equal(t, "eu", p[0][0]["meta"].(map[string]any)["region"])
}

func TestStartOptionOperationNameWinsOverGlobalTag(t *testing.T) {
	_, payloads, cleanup := mockTracerProvider(t, tracer.WithGlobalTag("operation.name", "global"))
	defer cleanup()

	ctx := ContextWithStartOptions(context.Background(), tracer.Tag("operation.name", "local"))
	_, sp := otel.Tracer("").Start(ctx, "op")
	sp.End()

	tracer.Flush()
	p, err := waitForPayload(payloads)
	require.NoError(t, err)
	assert.Equal(t, "local", p[0][0]["name"])
	assert.Equal(t, "local", p[0][0]["meta"].(map[string]any)["operation.name"])
}

func TestSetAttributesWinsOverStartOptionTag(t *testing.T) {
	_, payloads, cleanup := mockTracerProvider(t, tracer.WithGlobalTag("region", "us"))
	defer cleanup()

	ctx := ContextWithStartOptions(context.Background(), tracer.Tag("region", "eu"))
	_, sp := otel.Tracer("").Start(ctx, "op")
	sp.SetAttributes(attribute.String("region", "ap"))
	sp.End()

	tracer.Flush()
	p, err := waitForPayload(payloads)
	require.NoError(t, err)
	assert.Equal(t, "ap", p[0][0]["meta"].(map[string]any)["region"])
}

func TestSetNamePreservesPprofLabels(t *testing.T) {
	t.Cleanup(func() { internalconfig.CreateNew() })
	t.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", "true")
	internalconfig.CreateNew()
	tp, _, cleanup := mockTracerProvider(t,
		tracer.WithProfilerCodeHotspots(true),
		tracer.WithProfilerEndpoints(true),
	)
	defer cleanup()
	tr := tp.Tracer("")

	t.Run("worker goroutine", func(t *testing.T) {
		ctx := ContextWithStartOptions(context.Background(), tracer.SpanType(ext.SpanTypeWeb))
		_, parent := tr.Start(ctx, "parent", oteltrace.WithSpanKind(oteltrace.SpanKindServer))
		defer parent.End()

		type labels struct{ before, after string }
		done := make(chan labels, 1)
		go func() {
			pprof.Do(context.Background(), pprof.Labels(testLabelKey, "worker"), func(context.Context) {
				before := goroutineLabels()
				parent.SetName("renamed")
				done <- labels{before: before, after: goroutineLabels()}
			})
		}()
		got := <-done
		require.Contains(t, got.before, `"`+testLabelKey+`":"worker"`)
		assert.Equal(t, got.before, got.after)
	})

	t.Run("active child", func(t *testing.T) {
		pprof.Do(context.Background(), pprof.Labels(testLabelKey, "owner"), func(ctx context.Context) {
			ctx = ContextWithStartOptions(ctx, tracer.SpanType(ext.SpanTypeWeb))
			parentCtx, parent := tr.Start(ctx, "parent", oteltrace.WithSpanKind(oteltrace.SpanKindServer))
			defer parent.End()
			childCtx, child := tr.Start(parentCtx, "child")
			defer child.End()
			pprof.SetGoroutineLabels(childCtx)

			before := goroutineLabels()
			require.Contains(t, before, `"span id"`)
			parent.SetName("renamed")
			assert.Equal(t, before, goroutineLabels())
		})
	})
}
