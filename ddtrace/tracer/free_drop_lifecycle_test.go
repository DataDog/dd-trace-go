// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package tracer

import (
	"sort"
	"testing"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/internal/tracerstats"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
)

// lifecycleStats runs build against a hard-drop tracer (every trace dropped
// at the root) and returns the grouped stats flushed at stop. With freeDrop,
// the flag is on and eligible children start non-recording; without it,
// today's behavior is kept. Both still drop the trace and compute stats.
func lifecycleStats(t *testing.T, freeDrop bool, build func(trc *tracer)) []*pb.ClientGroupedStats {
	t.Helper()
	opts := []StartOption{WithLogger(log.DiscardLogger{}), WithSamplerRate(0)}
	if freeDrop {
		opts = append(opts, WithFreeDrop(true))
	}
	trc, transport, _, stop, err := startTestTracer(t, opts...)
	require.NoError(t, err)
	build(trc)
	stop()

	var out []*pb.ClientGroupedStats
	for _, p := range transport.Stats() {
		for _, b := range p.Stats {
			out = append(out, b.Stats...)
		}
	}
	for _, g := range out {
		g.Duration = 0
		g.OkSummary = nil
		g.ErrorSummary = nil
	}
	sort.Slice(out, func(i, j int) bool { return groupedStatsKey(out[i]) < groupedStatsKey(out[j]) })
	return out
}

func TestFreeDropLifecycle(t *testing.T) {
	t.Run("children skip the buffer", func(t *testing.T) {
		trc, transport, _, stop, err := startTestTracer(t,
			WithLogger(log.DiscardLogger{}), WithSamplerRate(0), WithFreeDrop(true))
		require.NoError(t, err)

		root := trc.StartSpan("root")
		child := trc.StartSpan("child", ChildOf(root.Context()),
			Tag("span.kind", "client"),
			Tag("db.system", "postgresql"),
			Tag("custom.chaff", "drop-me"))
		child.Finish()

		tr := root.context.trace
		tr.mu.RLock()
		buffered := len(tr.spans)
		tr.mu.RUnlock()
		assert.Equal(t, 1, buffered, "only the root stays in the trace buffer")
		root.Finish()
		stop()
		assert.True(t, child.nonRecording)
		_, ok := child.meta.Get("custom.chaff")
		assert.False(t, ok)
		v, ok := child.meta.Get("db.system")
		assert.True(t, ok)
		assert.Equal(t, "postgresql", v)

		assert.Equal(t, 0, transport.Len(), "dropped trace must not reach the writer")
		assert.Equal(t, uint32(2), tracerstats.Count(tracerstats.SpanStarted))
		assert.Equal(t, uint32(2), tracerstats.Count(tracerstats.SpansFinished))
		assert.Equal(t, uint32(1), tracerstats.Count(tracerstats.DroppedP0Traces))
		assert.Equal(t, uint32(2), tracerstats.Count(tracerstats.DroppedP0Spans))
	})

	t.Run("errors do not rescue the hard-drop class", func(t *testing.T) {
		// Today a hard drop is irreversible; the change must keep it so.
		for _, freeDrop := range []bool{false, true} {
			t.Run(map[bool]string{false: "flag off", true: "flag on"}[freeDrop], func(t *testing.T) {
				opts := []StartOption{WithLogger(log.DiscardLogger{}), WithSamplerRate(0)}
				if freeDrop {
					opts = append(opts, WithFreeDrop(true))
				}
				trc, transport, _, stop, err := startTestTracer(t, opts...)
				require.NoError(t, err)

				root := trc.StartSpan("root")
				child := trc.StartSpan("child", ChildOf(root.Context()))
				child.SetTag("error", assert.AnError)
				child.Finish()
				root.Finish()

				// Nothing was ever sent, before or after the change.
				stop()
				assert.Equal(t, 0, transport.Len())
			})
		}
	})

	t.Run("late non-recording span sends stats right away", func(t *testing.T) {
		trc, transport, _, stop, err := startTestTracer(t,
			WithLogger(log.DiscardLogger{}), WithSamplerRate(0), WithFreeDrop(true))
		require.NoError(t, err)

		root := trc.StartSpan("root")
		root.Finish()

		// The root's chunk is gone; a late non-recording child still gets its
		// stats out immediately under the root's filter verdict.
		tr := root.context.trace
		tr.mu.RLock()
		empty := len(tr.spans)
		tr.mu.RUnlock()
		require.Equal(t, 0, empty)

		late := trc.StartSpan("late", ChildOf(root.Context()),
			ServiceName("pgx.db"),
			Tag("span.kind", "client"),
			Tag("db.system", "postgresql"))
		late.Finish()

		tr.mu.RLock()
		buffered := len(tr.markerStats)
		tr.mu.RUnlock()
		assert.Equal(t, 0, buffered, "nothing stays buffered once the root is gone")
		stop()
		var names []string
		for _, p := range transport.Stats() {
			for _, b := range p.Stats {
				for _, g := range b.Stats {
					names = append(names, g.Name)
				}
			}
		}
		assert.Contains(t, names, "late")
		assert.Equal(t, 0, transport.Len())
	})

	t.Run("marker stats are capped", func(t *testing.T) {
		defer func(old int) { traceMaxSize = old }(traceMaxSize)
		traceMaxSize = 2
		trc, _, _, stop, err := startTestTracer(t,
			WithLogger(log.DiscardLogger{}), WithSamplerRate(0), WithFreeDrop(true))
		require.NoError(t, err)
		defer stop()

		root := trc.StartSpan("root")
		for range 3 {
			child := trc.StartSpan("child", ChildOf(root.Context()),
				ServiceName("pgx.db"),
				Tag("span.kind", "client"),
				Tag("db.system", "postgresql"))
			child.Finish()
		}
		tr := root.context.trace
		tr.mu.RLock()
		buffered := len(tr.markerStats)
		tr.mu.RUnlock()
		assert.Equal(t, 2, buffered, "past the cap, stats go out right away")
	})
}

// TestFreeDropLifecycleParity is the lifecycle-level parity check: the same
// spans, once recording and once free-dropped, must produce identical grouped
// stats.
func TestFreeDropLifecycleParity(t *testing.T) {
	build := func(trc *tracer) {
		root := trc.StartSpan("http.request",
			Tag("span.type", "web"),
			Tag("span.kind", "server"),
			Tag("http.method", "GET"),
			Tag("http.url", "/io-bound"),
			Tag("http.route", "/io-bound"),
		)
		trc.StartSpan("handler", ChildOf(root.Context()), Tag("span.kind", "server")).Finish()
		trc.StartSpan("pgx.query", ChildOf(root.Context()), ServiceName("pgx.db"),
			Tag("span.kind", "client"), Tag("db.system", "postgresql"), Tag("db.name", "users"),
			Tag("sql.query_type", "Query"), Tag("custom.chaff", "drop-me")).Finish()
		trc.StartSpan("redis.get", ChildOf(root.Context()), ServiceName("redis"),
			Tag("span.kind", "client"), Tag("db.system", "redis"), Tag("out.host", "redis"),
			Tag("custom.chaff", "drop-me")).Finish()
		root.SetTag("http.status_code", 200)
		root.Finish()
	}
	recording := lifecycleStats(t, false, build)
	freeDrop := lifecycleStats(t, true, build)
	require.NotEmpty(t, recording)
	assert.Equal(t, recording, freeDrop)
}
