// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRootSnapshotLiveThenFlushed checks that rootSnapshotOf reads the live root before a flush,
// and the copy taken at release after the flush.
func TestRootSnapshotLiveThenFlushed(t *testing.T) {
	tracer, transport, flush, stop, err := startTestTracer(t, WithSpanPool(true))
	require.NoError(t, err)
	defer stop()

	root := tracer.StartSpan("root", ServiceName("svc-root"), ResourceName("/res"), SpanType("web"))
	trc := root.context.trace
	child := root.StartChild("child")

	live := rootSnapshotOf(root, trc)
	assert.Equal(t, "svc-root", live.service)
	assert.Equal(t, "/res", live.resource)
	assert.Equal(t, "web", live.spanType)
	assert.False(t, trc.isFlushed())

	child.Finish()
	root.Finish()
	flush(1)
	transport.Traces() // drain

	require.True(t, trc.isFlushed())
	assert.Equal(t, live, rootSnapshotOf(root, trc))
}

// TestRootSnapshotFlushedWithoutPool checks that a flush sets the flushed state when the pool is off.
func TestRootSnapshotFlushedWithoutPool(t *testing.T) {
	tracer, transport, flush, stop, err := startTestTracer(t)
	require.NoError(t, err)
	defer stop()

	root := tracer.StartSpan("root", ServiceName("svc"), ResourceName("/res"))
	trc := root.context.trace
	root.Finish()
	flush(1)
	transport.Traces() // drain

	require.True(t, trc.isFlushed())
	assert.Equal(t, "/res", rootSnapshotOf(root, trc).resource)
}
