// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	"sync"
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

// TestRuleSamplingRacesWithFlush runs rule sampling on a root while the root finishes and flushes.
// The race detector reports any unlocked read of root fields.
func TestRuleSamplingRacesWithFlush(t *testing.T) {
	t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"sample_rate":1.0}]`)
	// The default rate limit drops traces that arrive quickly. Lift it so every trace is sent.
	t.Setenv("DD_TRACE_RATE_LIMIT", "1000000")
	tr, transport, flush, stop, err := startTestTracer(t, WithSpanPool(true))
	require.NoError(t, err)
	defer stop()

	for range 100 {
		root := tr.StartSpan("root", ServiceName("svc"), ResourceName("/res"))
		trc := root.context.trace
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range 50 {
				tr.rulesSampling.sampleTraceOf(root, trc)
			}
		}()
		root.Finish()
		<-done
		flush(1)
		transport.Traces() // drain
		require.True(t, trc.isFlushed())
		assert.False(t, tr.rulesSampling.sampleTraceOf(root, trc))
	}
}

// TestRootSnapshotNotOverwrittenOnLateChildReuse checks that a late child at
// the root's former address does not overwrite the snapshot on its full flush.
// It reuses the root allocation directly, because sync.Pool does not promise
// to return a given allocation, and race builds drop pooled values at random.
func TestRootSnapshotNotOverwrittenOnLateChildReuse(t *testing.T) {
	tr, transport, flush, stop, err := startTestTracer(t, WithSpanPool(false))
	require.NoError(t, err)
	defer stop()

	root := tr.StartSpan("root", ServiceName("svc-web"), ResourceName("/checkout"), SpanType("web"))
	rootCtx := root.Context()
	trc := rootCtx.trace
	root.Finish()
	flush(1)
	transport.Traces()
	require.True(t, trc.isFlushed())

	// Reinitialize the root allocation as a late child of the flushed trace,
	// the same way the pool would hand it to a new span.
	root.clear()
	root.name = "db"
	root.service = "svc-postgres"
	root.resource = "SELECT 1"
	root.spanType = "sql"
	root.start = now()
	root.spanID = generateSpanID(root.start)
	root.traceID = rootCtx.traceID.Lower()
	root.parentID = rootCtx.spanID
	root.context = newSpanContext(root, rootCtx)
	require.False(t, root.isTraceRoot)
	root.Finish()
	flush(1)
	transport.Traces()

	snap := rootSnapshotOf(root, trc)
	assert.Equal(t, "svc-web", snap.service)
	assert.Equal(t, "/checkout", snap.resource)
	assert.Equal(t, "web", snap.spanType)
	assert.True(t, snap.piiSafe)
}

// TestRootSnapshotPartialFlushMinSpansOne checks that WithPartialFlushing(1) does not
// release the root early on the partial flush and releases it once on the final full flush.
func TestRootSnapshotPartialFlushMinSpansOne(t *testing.T) {
	tr, transport, flush, stop, err := startTestTracer(t, WithSpanPool(true), WithPartialFlushing(1))
	require.NoError(t, err)
	defer stop()

	root := tr.StartSpan("root", ServiceName("svc-root"), ResourceName("/res"), SpanType("web"))
	trc := root.context.trace
	child := root.StartChild("child")

	root.Finish()
	flush(1)
	transport.Traces()

	assert.False(t, trc.isFlushed())
	root.mu.RLock()
	assert.Equal(t, "svc-root", root.service)
	root.mu.RUnlock()
	assert.Equal(t, "svc-root", rootSnapshotOf(root, trc).service)

	child.Finish()
	flush(1)
	transport.Traces()

	require.True(t, trc.isFlushed())
	snap := rootSnapshotOf(root, trc)
	assert.Equal(t, "svc-root", snap.service)
	assert.Equal(t, "/res", snap.resource)
	assert.Equal(t, "web", snap.spanType)
	assert.True(t, snap.piiSafe)
}

// TestDeferredRootOutOfOrderChunks checks that when a full-flush chunk is processed before
// the partial-flush chunk that sent the root, the root stays alive until both chunks finish.
func TestDeferredRootOutOfOrderChunks(t *testing.T) {
	tr, _, _, stop, err := startTestTracer(t, WithSpanPool(true))
	require.NoError(t, err)
	defer stop()

	root := newBasicSpan("root")
	root.service = "svc-root"
	root.resource = "/res"
	root.spanType = "web"
	root.isTraceRoot = true
	trc := root.context.trace
	trc.root.Store(root)
	trc.rootPendingChunks.Store(2)

	child := newBasicSpan("child")
	fullChunk := &chunk{spans: []*Span{child}, spansToRelease: []*Span{child}, filterRejected: true, deferredRoot: trc}
	partialChunk := &chunk{spans: []*Span{root}, spansToRelease: []*Span{}, filterRejected: true, deferredRoot: trc}

	// Process the full chunk first. The root must stay alive for the partial chunk.
	tr.processOutChunk(fullChunk)
	assert.False(t, trc.isFlushed())
	assert.Equal(t, "svc-root", root.service)

	// Process the partial chunk second. Now the snapshot is published and root is cleared.
	tr.processOutChunk(partialChunk)
	assert.True(t, trc.isFlushed())
	snap := rootSnapshotOf(root, trc)
	assert.Equal(t, "svc-root", snap.service)
	assert.Equal(t, "/res", snap.resource)
	assert.Equal(t, "web", snap.spanType)
	assert.Equal(t, "", root.service)
}

// TestUpdateSamplingDoesNotLockWhenTraceFlushed checks that sampleRulesFor returns false
// and updateSampling does not lock the trace once the trace is flushed.
func TestUpdateSamplingDoesNotLockWhenTraceFlushed(t *testing.T) {
	t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"sample_rate":1.0}]`)
	tr, transport, flush, stop, err := startTestTracer(t, WithSpanPool(true))
	require.NoError(t, err)
	defer stop()

	root := tr.StartSpan("root", ServiceName("svc"), ResourceName("/res"))
	trc := root.context.trace
	child := root.StartChild("child")
	child.Finish()
	root.Finish()
	flush(1)
	transport.Traces()
	require.True(t, trc.isFlushed())

	trc.setLocked(false)
	assert.False(t, tr.rulesSampling.sampleTraceOf(root, trc))
	tr.updateSampling(child.Context())
	assert.False(t, trc.isLocked())
}

// TestRootSnapshotFallbackReadersAfterReuse checks that payloadV1.push and
// ciVisibilityRoutingForContext read the snapshot after the root is flushed and reused.
func TestRootSnapshotFallbackReadersAfterReuse(t *testing.T) {
	tr, transport, flush, stop, err := startTestTracer(t, WithSpanPool(true))
	require.NoError(t, err)
	defer stop()

	root := tr.StartSpan("root", ServiceName("svc-orig"), ResourceName("/orig"), SpanType("web"))
	trc := root.context.trace
	child := root.StartChild("child", ServiceName("svc-child"), SpanType("custom"))
	rootCtx := root.Context()
	child.Finish()
	root.Finish()
	flush(1)
	transport.Traces()
	require.True(t, trc.isFlushed())

	// Reuse the pooled root in an unrelated trace with different fields.
	other := tr.StartSpan("other", ServiceName("svc-other"), ResourceName("/other"), SpanType("sql"))
	defer other.Finish()

	// ciVisibilityRoutingForContext must return the original root's spanType.
	_, fallbackSpanType := ciVisibilityRoutingForContext(rootCtx)
	assert.Equal(t, "web", fallbackSpanType)

	// payloadV1.push must tag the chunk with the original root's service.
	lateChild := tr.StartSpan("late", ChildOf(rootCtx), ServiceName("svc-late"))
	defer lateChild.Finish()
	p := newPayloadV1()
	_, err = p.push(spanList{lateChild})
	require.NoError(t, err)
	assert.Equal(t, "svc-orig", p.chunkAttr["service"].value)
}

// TestConcurrentStartsFromExtractedContextElectOneRoot checks that spans that
// start concurrently from the same extracted context elect a single trace root.
// Two roots would let partial flushing release one span to the pool twice. Run
// it with -race: it also checks that the endpoint profiler and CI Visibility
// routing do not read the root service while the root is still starting.
func TestConcurrentStartsFromExtractedContextElectOneRoot(t *testing.T) {
	tr, transport, flush, stop, err := startTestTracer(t,
		WithSpanPool(true),
		WithPartialFlushing(1),
		WithProfilerEndpoints(true),
	)
	require.NoError(t, err)
	defer stop()

	const starts = 8
	for range 50 {
		sctx, err := tr.Extract(TextMapCarrier{
			DefaultTraceIDHeader:  "1",
			DefaultParentIDHeader: "2",
			DefaultPriorityHeader: "1",
		})
		require.NoError(t, err)

		spans := make([]*Span, starts)
		ready := make(chan struct{})
		var wg sync.WaitGroup
		for i := range starts {
			wg.Go(func() {
				<-ready
				spans[i] = tr.StartSpan("op", ChildOf(sctx), ResourceName("/res"), SpanType("web"))
			})
		}
		close(ready)
		wg.Wait()

		roots := 0
		for _, s := range spans {
			if s.isTraceRoot {
				roots++
				assert.Same(t, s, sctx.trace.root.Load())
			}
		}
		assert.Equal(t, 1, roots)

		for _, s := range spans {
			s.Finish()
		}
		flush(-1)
		transport.Traces()
	}
}
