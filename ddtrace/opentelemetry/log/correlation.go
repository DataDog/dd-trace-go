// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package log

import (
	"context"
	"encoding/binary"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"

	oteltrace "go.opentelemetry.io/otel/trace"
)

// ddSpanWrapper wraps a Datadog span to implement the OTel Span interface minimally.
// This allows DD spans to be visible to OTel APIs like trace.SpanFromContext.
type ddSpanWrapper struct {
	oteltrace.Span // Embed noop span for unimplemented methods
	dd             *tracer.Span
	spanContext    oteltrace.SpanContext
}

// SpanContext returns the OTel SpanContext derived from the DD span.
func (w *ddSpanWrapper) SpanContext() oteltrace.SpanContext {
	return w.spanContext
}

// IsRecording returns true if the span is recording.
func (w *ddSpanWrapper) IsRecording() bool {
	// This always returns true because DD spans don't expose a "finished" state
	// through the public API. In practice, this is acceptable because logs are
	// typically emitted while spans are active (before Finish is called).
	return true
}

// ddSpanContextToOtel converts a Datadog span context to an OTel SpanContext.
func ddSpanContextToOtel(ddCtx *tracer.SpanContext) oteltrace.SpanContext {
	var traceID oteltrace.TraceID
	traceID = ddCtx.TraceIDBytes()

	var spanID oteltrace.SpanID
	binary.BigEndian.PutUint64(spanID[:], ddCtx.SpanID())

	traceFlags := extractTraceFlagsFromDDContext(ddCtx)

	config := oteltrace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceFlags: traceFlags,
		Remote:     false,
	}

	return oteltrace.NewSpanContext(config)
}

// extractTraceFlagsFromDDContext extracts the W3C trace flags from a DD span context.
// This respects the actual sampling decision made by the DD tracer (considering sampling
// rates, rules, etc.) rather than assuming all DD spans are sampled.
//
// The sampling decision is determined by checking the DD SamplingPriority:
// - SamplingPriority >= 0: span is sampled (FlagsSampled)
// - SamplingPriority < 0: span is dropped (no flags)
// - No SamplingPriority set: defaults to sampled (FlagsSampled)
func extractTraceFlagsFromDDContext(ddCtx *tracer.SpanContext) oteltrace.TraceFlags {
	if priority, ok := ddCtx.SamplingPriority(); ok {
		if priority < 0 {
			return 0
		}
		return oteltrace.FlagsSampled
	}

	return oteltrace.FlagsSampled
}

// contextWithDDSpan wraps a Datadog span in an OpenTelemetry span context and adds it to the context.
// This allows OpenTelemetry APIs like trace.SpanFromContext to find the Datadog span.
//
// If the context already has an OpenTelemetry span, it is preserved.
// If there's a Datadog span in the context but no OpenTelemetry span, this creates a bridge.
//
// This function is internal and used automatically by ddAwareLogger.
func contextWithDDSpan(ctx context.Context) context.Context {
	if oteltrace.SpanFromContext(ctx).SpanContext().IsValid() {
		return ctx
	}

	ddSpan, ok := tracer.SpanFromContext(ctx)
	if !ok {
		return ctx
	}

	otelSpanCtx := ddSpanContextToOtel(ddSpan.Context())

	if !otelSpanCtx.IsValid() {
		return ctx
	}

	wrapper := &ddSpanWrapper{
		Span:        oteltrace.SpanFromContext(ctx),
		dd:          ddSpan,
		spanContext: otelSpanCtx,
	}

	return oteltrace.ContextWithSpan(ctx, wrapper)
}
