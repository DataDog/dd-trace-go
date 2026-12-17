// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package tracer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// zeroGenericCtx mimics the v1 shim's internal.NoopSpanContext, which
// tracer.SpanFromContext returns (via NoopSpan) when the context has no span.
type zeroGenericCtx struct{}

func (zeroGenericCtx) SpanID() uint64                            { return 0 }
func (zeroGenericCtx) TraceID() string                           { return "00000000000000000000000000000000" }
func (zeroGenericCtx) TraceIDBytes() [16]byte                    { return [16]byte{} }
func (zeroGenericCtx) TraceIDLower() uint64                      { return 0 }
func (zeroGenericCtx) ForeachBaggageItem(func(k, v string) bool) {}

// A generic parent context without a trace ID (such as the v1 NoopSpanContext
// that the v1 shim feeds through FromGenericCtx) must not produce a span with
// trace ID 0. The agent drops such chunks (reason:trace_id_zero).
func TestChildOfZeroGenericCtxIsNewRoot(t *testing.T) {
	tracer, transport, flush, stop, err := startTestTracer(t)
	require.NoError(t, err)
	defer stop()

	child := tracer.StartSpan("child", ChildOf(FromGenericCtx(zeroGenericCtx{})))
	grandchild := tracer.StartSpan("grandchild", ChildOf(child.Context()))
	grandchild.Finish()
	child.Finish()

	assert.NotZero(t, child.Context().TraceIDLower(), "child span has trace ID 0")

	flush(1)
	traces := transport.Traces()
	require.Len(t, traces, 1)
	for _, s := range traces[0] {
		assert.NotZerof(t, s.traceID, "flushed span %q has trace ID 0", s.name)
	}
}
