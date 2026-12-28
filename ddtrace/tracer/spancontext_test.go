// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"weak"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/internal"
	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/globalconfig"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/processtags"
	"github.com/DataDog/dd-trace-go/v2/internal/samplernames"
	"github.com/DataDog/dd-trace-go/v2/internal/statsdtest"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry/telemetrytest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupteardown(startSize, maxSize int) func() {
	oldStartSize := traceStartSize
	oldMaxSize := traceMaxSize
	traceStartSize = startSize
	traceMaxSize = maxSize
	return func() {
		traceStartSize = oldStartSize
		traceMaxSize = oldMaxSize
	}
}

func TestTraceIDZero(t *testing.T) {
	c := SpanContext{}
	assert.Equal(t, c.TraceID(), TraceIDZero)
}

func TestNewSpanContextPushError(t *testing.T) {
	defer setupteardown(2, 2)()

	tp := new(log.RecordLogger)
	tp.Ignore(commonLogIgnore...)
	_, _, _, stop, err := startTestTracer(t, WithLogger(tp), WithLambdaMode(true), WithEnv("testEnv"))
	assert.Nil(t, err)
	defer stop()
	parent := newBasicSpan("test1")                  // 1st span in trace
	parent.context.trace.push(newBasicSpan("test2")) // 2nd span in trace
	child := newSpan("child", "", "", 0, 0, 0)

	// new context having a parent with a trace of two spans.
	// One more should overflow.
	child.context = newSpanContext(child, parent.context)

	log.Flush()
	assert.Contains(t, tp.Logs()[0], "ERROR: trace buffer full (2 spans)")
}

/*
This test is an attempt to reproduce one of the panics from incident 37240 [1].
Run the test with -count 100, and you should get a crash like the one shown
below.

[1] https://dd.slack.com/archives/C08NGNZR0C8/p1744390495200339

	fatal error: concurrent map iteration and map write

	goroutine 354 [running]:
	internal/runtime/maps.fatal({0x102db4b48?, 0x14000101d98?})
			/Users/felix.geisendoerfer/.local/share/mise/installs/go/1.24.2/src/runtime/panic.go:1058 +0x20
	internal/runtime/maps.(*Iter).Next(0x1400009dca0?)
			/Users/felix.geisendoerfer/.local/share/mise/installs/go/1.24.2/src/internal/runtime/maps/table.go:683 +0x94
	gopkg.in/DataDog/dd-trace-go.v1/ddtrace/tracer.(*span).EncodeMsg(0x14000140140, 0x14000c1c000)
			/Users/felix.geisendoerfer/go/src/github.com/DataDog/dd-trace-go/ddtrace/tracer/span_msgp.go:392 +0x2e8
	gopkg.in/DataDog/dd-trace-go.v1/ddtrace/tracer.spanList.EncodeMsg({0x140003e0320, 0x1, 0x18?}, 0x14000c1c000)
			/Users/felix.geisendoerfer/go/src/github.com/DataDog/dd-trace-go/ddtrace/tracer/span_msgp.go:596 +0x80
	github.com/tinylib/msgp/msgp.Encode({0x1031ebd00?, 0x14000294d48?}, {0x1031ec060?, 0x1400000e090?})
			/Users/felix.geisendoerfer/go/pkg/mod/github.com/tinylib/msgp@v1.2.5/msgp/write.go:156 +0x60
	gopkg.in/DataDog/dd-trace-go.v1/ddtrace/tracer.(*payload).push(0x14000294d20, {0x140003e0320, 0x1, 0xa})
			/Users/felix.geisendoerfer/go/src/github.com/DataDog/dd-trace-go/ddtrace/tracer/payload.go:76 +0x98
	gopkg.in/DataDog/dd-trace-go.v1/ddtrace/tracer.(*agentTraceWriter).add(0x140003e0000, {0x140003e0320?, 0x0?, 0x0?})
			/Users/felix.geisendoerfer/go/src/github.com/DataDog/dd-trace-go/ddtrace/tracer/writer.go:69 +0x28
	gopkg.in/DataDog/dd-trace-go.v1/ddtrace/tracer.(*tracer).worker(0x140000c40d0, 0x1400012b2d0)
			/Users/felix.geisendoerfer/go/src/github.com/DataDog/dd-trace-go/ddtrace/tracer/tracer.go:457 +0x154
	gopkg.in/DataDog/dd-trace-go.v1/ddtrace/tracer.newTracer.func2()
			/Users/felix.geisendoerfer/go/src/github.com/DataDog/dd-trace-go/ddtrace/tracer/tracer.go:412 +0xa8
	created by gopkg.in/DataDog/dd-trace-go.v1/ddtrace/tracer.newTracer in goroutine 326
			/Users/felix.geisendoerfer/go/src/github.com/DataDog/dd-trace-go/ddtrace/tracer/tracer.go:404 +0x2b4
*/
func TestIncident37240DoubleFinish(t *testing.T) {
	t.Run("with link", func(_ *testing.T) {
		_, _, _, stop, err := startTestTracer(t)
		assert.Nil(t, err)
		defer stop()

		root, _ := StartSpanFromContext(context.Background(), "root", Tag(ext.ManualKeep, true))
		// My theory is that contrib/aws/internal/span_pointers/span_pointers.go
		// adds a span link which is causes `serializeSpanLinksInMeta` to write to
		// `s.Meta` without holding the lock. This crashes when the span flushing
		// code tries to read `s.Meta` without holding the lock.
		root.AddLink(SpanLink{TraceID: 1, SpanID: 2})
		for range 1000 {
			root.Finish()
		}
	})

	t.Run("with NoDebugStack", func(_ *testing.T) {
		_, _, _, stop, err := startTestTracer(t)
		assert.Nil(t, err)
		defer stop()

		root, _ := StartSpanFromContext(context.Background(), "root", Tag(ext.ManualKeep, true))
		for range 1000 {
			root.Finish(NoDebugStack())
		}
	})

	t.Run("with error", func(_ *testing.T) {
		_, _, _, stop, err := startTestTracer(t)
		assert.Nil(t, err)
		defer stop()

		root, _ := StartSpanFromContext(context.Background(), "root", Tag(ext.ManualKeep, true))
		err = errors.New("test error")
		for range 1000 {
			root.Finish(WithError(err))
		}
	})

	t.Run("with rules sampler", func(t *testing.T) {
		_, _, _, stop, err := startTestTracer(t,
			WithService("svc"),
			WithSamplingRules(TraceSamplingRules(Rule{ServiceGlob: "svc", Rate: 1.0})),
		)
		assert.Nil(t, err)
		defer stop()

		root, _ := StartSpanFromContext(context.Background(), "root")
		for range 1000 {
			root.Finish(WithError(err))
			rateRule, _ := getMetric(root, keyRulesSamplerLimiterRate)
			priority, _ := getMetric(root, keySamplingPriority)
			assert.Equal(t, 1.0, rateRule)
			assert.Equal(t, 2.0, priority)
			_, hasPrioRate := getMetric(root, keySamplingPriorityRate)
			assert.False(t, hasPrioRate)
		}
	})
}

func TestAsyncSpanRace(t *testing.T) {
	testAsyncSpanRace(t)
}

func TestAsyncSpanRacePartialFlush(t *testing.T) {
	t.Setenv("DD_TRACE_PARTIAL_FLUSH_ENABLED", "true")
	t.Setenv("DD_TRACE_PARTIAL_FLUSH_MIN_SPANS", "1")
	testAsyncSpanRace(t)
}

func testAsyncSpanRace(t *testing.T) {
	// disabling process tags as it causes map writes on span.meta and span.metrics (due to key deletion)
	// defeating the purpose of testAsyncSpanRace and trigerring systematically a read/write race
	t.Setenv("DD_EXPERIMENTAL_PROPAGATE_PROCESS_TAGS_ENABLED", "false")
	processtags.Reload()
	defer func() {
		t.Setenv("DD_EXPERIMENTAL_PROPAGATE_PROCESS_TAGS_ENABLED", "true")
		// reloading as this is a shared var process and can impact other tests
		processtags.Reload()
	}()
	// This tests a regression where asynchronously finishing spans would
	// modify a flushing root's sampling priority.
	_, _, _, stop, err := startTestTracer(t)
	assert.Nil(t, err)
	defer stop()

	for range 100 {
		// The test has 100 iterations because it is not easy to reproduce the race.
		t.Run("", func(_ *testing.T) {
			var (
				wg, finishes sync.WaitGroup
				done         = make(chan struct{})
			)
			root, ctx := StartSpanFromContext(context.Background(), "root", Tag(ext.ManualKeep, true))
			finishes.Add(2)
			wg.Go(func() {
				for range 500 {
					// Spamming Finish to emulate concurrent Finish calls.
					root.Finish()
				}

				// Syncing the finishes to ensure the rest of the test is executed after the Finish calls.
				finishes.Done()
				finishes.Wait()

				// Closing will attempt trigger the goroutines at approximately the same time.
				// Closing it in the test function will cause a data race that doesn't happen in the wild.
				// Here it's simulating the real Finish flow, as the meta/metrics iteration happen after
				// the span is pushed to the tracer's t.out channel.
				close(done)

				for range 500 {
					for range root.metrics {
						// this range simulates iterating over the metrics map
						// as we do when encoding msgpack upon flushing.
						continue
					}
				}
			})
			wg.Go(func() {
				for range 500 {
					// Spamming Finish to emulate concurrent Finish calls.
					root.Finish()
				}

				finishes.Done()
				finishes.Wait()

				for range 500 {
					for range root.meta.All() {
						// this range simulates iterating over the meta map
						// as we do when encoding msgpack upon flushing.
					}
				}
			})
			wg.Go(func() {
				<-done
				for range 50 {
					// to trigger the bug, the child should be created after the root was finished,
					// as its being flushed
					child, _ := StartSpanFromContext(ctx, "child", Tag(ext.ManualKeep, true))
					child.Finish()
				}
			})
			wg.Wait()
		})
	}

	// Test passes if no panic occurs while running.
}

func TestSpanTracePushOne(t *testing.T) {
	defer setupteardown(2, 5)()

	assert := assert.New(t)

	tracer, transport, flush, stop, err := startTestTracer(t)
	assert.Nil(err)
	defer stop()

	root := tracer.newRootSpan("name1", "a-service", "a-resource")
	trace := root.context.trace

	assert.Len(trace.spans, 1)
	assert.Equal(root, trace.spans[0], "the span is the one pushed before")

	root.Finish()
	flush(1)

	traces := transport.Traces()
	assert.Len(traces, 1)
	trc := traces[0]
	assert.Len(trc, 1, "there was a trace in the channel")
	comparePayloadSpans(t, root, trc[0])
	assert.Equal(0, len(trace.spans), "no more spans in the trace")
}

// Tests to confirm that when the payload queue is full, chunks are dropped,
// the associated trace is counted as dropped, and the drop is reported via statsd.
func TestSubmitChunkQueueFull(t *testing.T) {
	assert := assert.New(t)
	var tg statsdtest.TestStatsdClient
	tracer, err := newUnstartedTracer(withStatsdClient(&tg))
	assert.Nil(err)
	defer tracer.Stop()

	for range cap(tracer.out) + 1 {
		c := chunk{spans: make([]*Span, 1)}
		tracer.submitChunk(&c)
	}
	assert.Equal(uint32(1), tracer.totalTracesDropped)

	tracesDropped := tg.GetCallsByName("datadog.tracer.traces_dropped")
	assert.Equal(int64(1), tg.CountCallsByTag(tracesDropped, "reason:queue_full"))

	spansDropped := tg.GetCallsByName("datadog.tracer.spans_dropped")
	assert.Equal(int64(1), tg.CountCallsByTag(spansDropped, "reason:queue_full"))
}

// Tests to confirm that a filter-rejected chunk that also overflows the
// payload queue is only counted once, under reason:trace_filter, and not
// double-counted under reason:queue_full.
func TestSubmitChunkQueueFullFilterRejected(t *testing.T) {
	assert := assert.New(t)
	var tg statsdtest.TestStatsdClient
	tracer, err := newUnstartedTracer(withStatsdClient(&tg))
	assert.Nil(err)
	defer tracer.Stop()

	for range cap(tracer.out) {
		c := chunk{spans: make([]*Span, 1)}
		tracer.submitChunk(&c)
	}
	c := chunk{spans: make([]*Span, 1), filterRejected: true}
	tracer.submitChunk(&c)

	tracesDropped := tg.GetCallsByName("datadog.tracer.traces_dropped")
	assert.Equal(int64(1), tg.CountCallsByTag(tracesDropped, "reason:trace_filter"))
	assert.Equal(int64(0), tg.CountCallsByTag(tracesDropped, "reason:queue_full"))

	spansDropped := tg.GetCallsByName("datadog.tracer.spans_dropped")
	assert.Equal(int64(1), tg.CountCallsByTag(spansDropped, "reason:trace_filter"))
	assert.Equal(int64(0), tg.CountCallsByTag(spansDropped, "reason:queue_full"))
}

func TestPartialFlush(t *testing.T) {
	t.Setenv("DD_TRACE_PARTIAL_FLUSH_ENABLED", "true")
	t.Setenv("DD_TRACE_PARTIAL_FLUSH_MIN_SPANS", "2")
	t.Run("WithFlush", func(t *testing.T) {
		telemetryClient := new(telemetrytest.RecordClient)
		telemetryClient.ProductStarted(telemetry.NamespaceTracers)
		defer telemetry.MockClient(telemetryClient)()
		tracer, transport, flush, stop, err := startTestTracer(t)
		assert.Nil(t, err)
		defer stop()

		root := tracer.StartSpan("root")
		root.context.trace.setTag("someTraceTag", "someValue")
		children := make([]*Span, 0, 3)
		for i := range 3 { // create 3 child spans
			child := tracer.StartSpan(fmt.Sprintf("child%d", i), ChildOf(root.Context()))
			children = append(children, child)
			child.Finish()
		}
		flush(1)

		ts := transport.Traces()
		require.Len(t, ts, 1)
		require.Len(t, ts[0], 2)
		v0, _ := ts[0][0].meta.Get("someTraceTag")
		assert.Equal(t, "someValue", v0)
		assert.Equal(t, 1.0, ts[0][0].metrics[keySamplingPriority])
		v1, _ := ts[0][1].meta.Get("someTraceTag")
		assert.Empty(t, v1)                                         // the tag should only be on the first span in the chunk
		assert.Equal(t, 1.0, ts[0][1].metrics[keySamplingPriority]) // the tag should only be on the first span in the chunk
		comparePayloadSpans(t, children[0], ts[0][0])
		comparePayloadSpans(t, children[1], ts[0][1])

		assert.Equal(t, 1.0, telemetryClient.Count(telemetry.NamespaceTracers, "trace_partial_flush.count", []string{"reason:large_trace"}).Get())
		assert.Equal(t, 2.0, telemetryClient.Distribution(telemetry.NamespaceTracers, "trace_partial_flush.spans_closed", nil).Get())
		assert.Equal(t, 1.0, telemetryClient.Distribution(telemetry.NamespaceTracers, "trace_partial_flush.spans_remaining", nil).Get())

		root.Finish()
		flush(1)
		tsRoot := transport.Traces()
		require.Len(t, tsRoot, 1)
		require.Len(t, tsRoot[0], 2)
		v0, _ = ts[0][0].meta.Get("someTraceTag")
		assert.Equal(t, "someValue", v0)
		assert.Equal(t, 1.0, ts[0][0].metrics[keySamplingPriority])
		v1, _ = ts[0][1].meta.Get("someTraceTag")
		assert.Empty(t, v1)                                         // the tag should only be on the first span in the chunk
		assert.Equal(t, 1.0, ts[0][1].metrics[keySamplingPriority]) // the tag should only be on the first span in the chunk
		comparePayloadSpans(t, root, tsRoot[0][0])
		comparePayloadSpans(t, children[2], tsRoot[0][1])
	})

	// Verify partition correctness when finished and unfinished spans interleave in t.spans.
	// t.spans order: [root, c0, c1, c2, c3]. Finish c1 and c3 first; root, c0, c2 stay open.
	t.Run("InterleavedFinishOrder", func(t *testing.T) {
		tracer, transport, flush, stop, err := startTestTracer(t)
		assert.Nil(t, err)
		defer stop()

		root := tracer.StartSpan("root")
		children := make([]*Span, 0, 4)
		for i := range 4 {
			children = append(children, tracer.StartSpan(fmt.Sprintf("child%d", i), ChildOf(root.Context())))
		}
		// Finish interleaved: child[1] and child[3]; leave root, child[0], child[2] open.
		children[1].Finish()
		children[3].Finish() // triggers partial flush (t.finished == 2 >= min 2)
		flush(1)

		ts := transport.Traces()
		require.Len(t, ts, 1)
		require.Len(t, ts[0], 2, "first chunk must contain exactly the two finished spans")
		flushedNames := map[string]bool{ts[0][0].name: true, ts[0][1].name: true}
		assert.True(t, flushedNames["child1"], "child1 must be in first chunk")
		assert.True(t, flushedNames["child3"], "child3 must be in first chunk")

		// Finish remaining spans. With min=2 a second partial flush may fire (root+c0),
		// then c2 completes the trace. Collect all remaining chunks and flatten.
		root.Finish()
		children[0].Finish()
		children[2].Finish()
		flush(2) // wait for the two remaining chunks: {root,c0} and {c2}

		remainingNames := map[string]bool{}
		for _, chunk := range transport.Traces() {
			for _, s := range chunk {
				remainingNames[s.name] = true
			}
		}
		assert.True(t, remainingNames["root"])
		assert.True(t, remainingNames["child0"])
		assert.True(t, remainingNames["child2"])
		assert.False(t, remainingNames["child1"], "child1 must not reappear")
		assert.False(t, remainingNames["child3"], "child3 must not reappear")
	})

	// Verify originalFirst is captured correctly when t.spans[0] (root) is itself flushed.
	// root finishes before children, triggering a partial flush where originalFirst == s == root.
	t.Run("OriginalFirstSpanFlushed", func(t *testing.T) {
		t.Setenv("DD_TRACE_PARTIAL_FLUSH_MIN_SPANS", "3")
		tracer, transport, flush, stop, err := startTestTracer(t)
		assert.Nil(t, err)
		defer stop()

		root := tracer.StartSpan("root")
		root.context.trace.setTag("someTraceTag", "someValue")
		children := make([]*Span, 0, 4)
		for i := range 4 {
			children = append(children, tracer.StartSpan(fmt.Sprintf("child%d", i), ChildOf(root.Context())))
		}
		// Finish root + two children; root is t.spans[0] and ends up in finishedSpans.
		root.Finish()
		children[0].Finish()
		children[1].Finish() // triggers partial flush (t.finished == 3 >= min 3)
		flush(1)

		ts := transport.Traces()
		require.Len(t, ts, 1)
		require.Len(t, ts[0], 3, "first chunk must contain root + child[0] + child[1]")
		flushedNames := map[string]bool{}
		for _, s := range ts[0] {
			flushedNames[s.name] = true
		}
		assert.True(t, flushedNames["root"])
		assert.True(t, flushedNames["child0"])
		assert.True(t, flushedNames["child1"])

		// Remaining children should appear in second chunk; root must not.
		children[2].Finish()
		children[3].Finish()
		flush(1)

		ts2 := transport.Traces()
		require.Len(t, ts2, 1)
		remainingNames := map[string]bool{}
		for _, s := range ts2[0] {
			remainingNames[s.name] = true
		}
		assert.False(t, remainingNames["root"], "root must not reappear in second chunk")
		assert.True(t, remainingNames["child2"])
		assert.True(t, remainingNames["child3"])
	})

	// Regression test for the partial-flush path where the span that triggers the
	// flush is NOT the first span in the chunk. In finishedOneLocked this is the
	// !finishingSpanIsFirstInChunk branch: the trace-level tags and sampling
	// priority must still be written onto the first span (root here), even though
	// it finished earlier and s.mu is released around the fSpan update.
	t.Run("FirstSpanInChunkUpdatedWhenNotFinishingSpan", func(t *testing.T) {
		t.Setenv("DD_TRACE_PARTIAL_FLUSH_MIN_SPANS", "3")
		tracer, transport, flush, stop, err := startTestTracer(t)
		require.NoError(t, err)
		defer stop()

		root := tracer.StartSpan("root")
		root.context.trace.setTag("someTraceTag", "someValue")
		child0 := tracer.StartSpan("child0", ChildOf(root.Context()))
		child1 := tracer.StartSpan("child1", ChildOf(root.Context()))

		// root finishes first (so it is finishedSpans[0]), but child1 is the span
		// that crosses the partial-flush threshold and drives finishedOneLocked.
		root.Finish()
		child0.Finish()
		child1.SetTag(ext.ManualKeep, true)
		child1.Finish()
		flush(1)

		ts := transport.Traces()
		require.Len(t, ts, 1)
		require.Len(t, ts[0], 3)
		require.Equal(t, "root", ts[0][0].name)
		require.Contains(t, ts[0][0].metrics, keySamplingPriority)
		require.Equal(t, "someValue", ts[0][0].meta.Map(true)["someTraceTag"])
	})

	// Verify that the backing array tail is cleared after in-place compaction so that
	// flushed spans are not kept alive through stale pointers past len(t.spans).
	t.Run("TailClearedAfterFlush", func(t *testing.T) {
		tracer, _, _, stop, err := startTestTracer(t)
		assert.Nil(t, err)
		defer stop()

		root := tracer.StartSpan("root")
		child0 := tracer.StartSpan("child0", ChildOf(root.Context()))
		child1 := tracer.StartSpan("child1", ChildOf(root.Context()))

		child0.Finish()
		child1.Finish() // triggers partial flush; root is the sole leftover

		// Inspect t.spans immediately: len==1 (root only), tail must be nil.
		root.context.trace.mu.RLock()
		spans := root.context.trace.spans
		root.context.trace.mu.RUnlock()

		require.Equal(t, 1, len(spans), "only root must remain in trace after partial flush")
		full := spans[:cap(spans)]
		for i := len(spans); i < len(full); i++ {
			assert.Nil(t, full[i], "tail slot %d must be nil so flushed spans can be GC'd", i)
		}

		root.Finish()
	})

	// This test covers an issue where partial flushing + a rate sampler would panic
	t.Run("WithRateSamplerNoPanic", func(t *testing.T) {
		tracer, _, _, stop, err := startTestTracer(t, WithSamplerRate(0.000001))
		assert.Nil(t, err)
		defer stop()

		root := tracer.StartSpan("root")
		root.context.trace.setTag("someTraceTag", "someValue")
		for i := range 10 { // create 10 child spans to ensure some aren't sampled
			child := tracer.StartSpan(fmt.Sprintf("child%d", i), ChildOf(root.Context()))
			child.Finish()
		}
	})

}

// TestOTLPExportMarkerOnChunks verifies that OTLP export omits the native export
// marker from chunk-leading spans. Native v0.4 and v1.0 wire behavior is covered
// by TestOTLPExportMarkerAgentPOV.
func TestOTLPExportMarkerOnChunks(t *testing.T) {
	t.Setenv("DD_TRACE_PARTIAL_FLUSH_ENABLED", "true")
	t.Setenv("DD_TRACE_PARTIAL_FLUSH_MIN_SPANS", "2")

	for _, tc := range []struct {
		name string
		otlp bool
		want bool
	}{
		{name: "native", want: true},
		{name: "otlp", otlp: true, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracer, transport, flush, stop, err := startTestTracer(t)
			require.NoError(t, err)
			defer stop()
			tracer.otlpExportMode = tc.otlp

			// child0 and child1 are partially flushed as one chunk; root and
			// child2 follow as a second chunk.
			root := tracer.StartSpan("root")
			for i := range 3 {
				tracer.StartSpan(fmt.Sprintf("child%d", i), ChildOf(root.Context())).Finish()
			}
			root.Finish()
			flush(2)

			chunks := transport.Traces()
			require.Len(t, chunks, 2)
			for i, chunk := range chunks {
				require.Len(t, chunk, 2)
				v, ok := chunk[0].meta.Get(keySDKOTLPExport)
				assert.Equal(t, tc.want, ok, "chunk %d first span", i)
				if tc.want {
					assert.Equal(t, "false", v)
				}
				assert.False(t, chunk[1].meta.Has(keySDKOTLPExport), "chunk %d second span", i)
			}
		})
	}
}

// TestOTLPExportMarkerAgentPOV verifies the native export marker as the agent
// receives it over HTTP: on the first span of each chunk for v0.4 and v1.0, and
// additionally as a payload-level attribute of every v1.0 request.
func TestOTLPExportMarkerAgentPOV(t *testing.T) {
	t.Setenv("DD_TRACE_PARTIAL_FLUSH_ENABLED", "true")
	t.Setenv("DD_TRACE_PARTIAL_FLUSH_MIN_SPANS", "2")

	for _, protocol := range testTraceProtocols {
		t.Run(protocol.name, func(t *testing.T) {
			agent := startTestAgent(t)
			tr := newAgentTracerTest(t, agent, protocol)
			defer stopTracerTest(tr)

			// child0 and child1 are partially flushed as one chunk; root and
			// child2 follow as a second chunk.
			root := tr.StartSpan("root")
			for i := range 3 {
				tr.StartSpan(fmt.Sprintf("child%d", i), ChildOf(root.Context())).Finish()
			}
			root.Finish()
			flushAgentTracerTest(t, tr, agent, 4)
			requireProtocolRequests(t, agent.Requests(), protocol)

			// Only the chunk-leading spans carry the marker: child0 leads the
			// partially flushed chunk, root leads the final one.
			spans := agent.Spans()
			require.Len(t, spans, 4)
			for _, s := range spans {
				v, ok := s.meta.Get(keySDKOTLPExport)
				want := s.name == "child0" || s.name == "root"
				assert.Equal(t, want, ok, s.name)
				if want {
					assert.Equal(t, "false", v, s.name)
				}
			}

			attrs := agent.PayloadAttributes()
			if protocol.path != tracesAPIPathV1 {
				assert.Empty(t, attrs)
				return
			}
			require.Len(t, attrs, len(agent.Requests()))
			for i, a := range attrs {
				require.Contains(t, a, keySDKOTLPExport, "request %d", i)
				assert.Equal(t, "false", a[keySDKOTLPExport].value, "request %d", i)
			}
		})
	}
}

func TestSpanTracePushNoFinish(t *testing.T) {
	defer setupteardown(2, 5)()

	assert := assert.New(t)

	tp := new(log.RecordLogger)
	tp.Ignore(commonLogIgnore...)
	_, _, _, stop, err := startTestTracer(t, WithLogger(tp), WithLambdaMode(true), WithEnv("testEnv"))
	assert.NoError(err)
	defer stop()

	buffer := newTrace()
	assert.NotNil(buffer)
	assert.Len(buffer.spans, 0)

	traceID := randUint64()
	root := newSpan("name1", "a-service", "a-resource", traceID, traceID, 0)
	root.context.trace = buffer

	buffer.push(root)
	assert.Len(buffer.spans, 1, "there is one span in the buffer")
	assert.Equal(root, buffer.spans[0], "the span is the one pushed before")

	<-time.After(time.Second / 10)
	log.Flush()
	assert.Len(tp.Logs(), 0)
	t.Logf("expected timeout, nothing should show up in buffer as the trace is not finished")
}

func TestSpanTracePushSeveral(t *testing.T) {
	defer setupteardown(2, 5)()

	assert := assert.New(t)

	trc, transport, flush, stop, err := startTestTracer(t)
	assert.Nil(err)
	defer stop()
	buffer := newTrace()
	assert.NotNil(buffer)
	assert.Len(buffer.spans, 0)

	traceID := randUint64()
	root := trc.StartSpan("name1", WithSpanID(traceID))
	span2 := trc.StartSpan("name2", ChildOf(root.Context()))
	span3 := trc.StartSpan("name3", ChildOf(root.Context()))
	span3a := trc.StartSpan("name3", ChildOf(span3.Context()))

	trace := []*Span{root, span2, span3, span3a}

	for i, span := range trace {
		span.context.trace = buffer
		buffer.push(span)
		assert.Len(buffer.spans, i+1, "there is one more span in the buffer")
		assert.Equal(span, buffer.spans[i], "the span is the one pushed before")
	}

	for _, span := range trace {
		span.Finish()
	}
	flush(1)

	traces := transport.Traces()
	assert.Len(traces, 1)
	trace = traces[0]
	assert.Len(trace, 4, "there was one trace with the right number of spans in the channel")
	for _, span := range trace {
		assert.Contains(trace, span, "the trace contains the spans")
	}
}

// TestSpanFinishPriority asserts that the root span will have the sampling
// priority metric set by inheriting it from a child.
func TestSpanFinishPriority(t *testing.T) {
	assert := assert.New(t)
	tracer, transport, flush, stop, err := startTestTracer(t)
	assert.Nil(err)
	defer stop()

	root := tracer.StartSpan(
		"root",
	)
	root.setSamplingPriority(ext.PriorityAutoKeep, samplernames.Manual)
	child := tracer.StartSpan(
		"child",
		ChildOf(root.Context()),
		Tag(ext.ManualKeep, true),
	)
	child.Finish()
	root.Finish()

	flush(1)

	traces := transport.Traces()
	assert.Len(traces, 1)
	trace := traces[0]
	assert.Len(trace, 2)
	for _, span := range trace {
		if span.name == "root" {
			// root should have inherited child's sampling priority
			assert.Equal(span.metrics[keySamplingPriority], 2.)
			return
		}
	}
	assert.Fail("span not found")
}

func TestSpanDoesNotDerivePeerServiceWithOTelSemantics(t *testing.T) {
	t.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", "true")

	t.Run("defaults remain disabled", func(t *testing.T) {
		tracer, err := newUnstartedTracer(
			withNoopInfoHTTPClient(),
			withNoopStats(),
			WithPeerServiceDefaults(true),
		)
		require.NoError(t, err)
		assert.False(t, tracer.config.internalConfig.PeerServiceDefaultsEnabled())
		setGlobalTracer(tracer)
		t.Cleanup(func() { setGlobalTracer(&NoopTracer{}) })

		span := tracer.StartSpan("HTTP",
			Tag(ext.SpanKind, ext.SpanKindClient),
			Tag("server.address", "example.com"),
			Tag("out.host", "legacy.example.com"),
		)
		span.Finish()

		assert.False(t, span.meta.Has(ext.PeerService))
		assert.False(t, span.meta.Has(keyPeerServiceSource))
	})
}

func TestSpanPeerService(t *testing.T) {
	testCases := []struct {
		name                        string
		spanOpts                    []StartSpanOption
		peerServiceDefaultsEnabled  bool
		peerServiceMappings         map[string]string
		wantPeerService             string
		wantPeerServiceSource       string
		wantPeerServiceRemappedFrom string
	}{
		{
			name: "PeerServiceSet",
			spanOpts: []StartSpanOption{
				Tag("span.kind", "client"),
				Tag("peer.service", "peer-service"),
			},
			peerServiceDefaultsEnabled:  true,
			peerServiceMappings:         nil,
			wantPeerService:             "peer-service",
			wantPeerServiceSource:       "peer.service",
			wantPeerServiceRemappedFrom: "",
		},
		{
			name: "PeerServiceSetSpanKindInternal",
			spanOpts: []StartSpanOption{
				Tag("span.kind", "internal"),
				Tag("peer.service", "peer-service-asdkjaskjdajsk"),
			},
			peerServiceDefaultsEnabled:  true,
			peerServiceMappings:         nil,
			wantPeerService:             "peer-service-asdkjaskjdajsk",
			wantPeerServiceSource:       "peer.service",
			wantPeerServiceRemappedFrom: "",
		},
		{
			name: "NotAnOutboundRequestSpan",
			spanOpts: []StartSpanOption{
				Tag("span.kind", "internal"),
			},
			peerServiceDefaultsEnabled:  true,
			peerServiceMappings:         nil,
			wantPeerService:             "",
			wantPeerServiceSource:       "",
			wantPeerServiceRemappedFrom: "",
		},
		{
			name: "AWS",
			spanOpts: []StartSpanOption{
				Tag("span.kind", "client"),
				Tag("aws_service", "S3"),
				Tag("bucketname", "some-bucket"),
				Tag("db.system", "db-system"),
				Tag("db.name", "db-name"),
			},
			peerServiceDefaultsEnabled:  true,
			peerServiceMappings:         nil,
			wantPeerService:             "some-bucket",
			wantPeerServiceSource:       "bucketname",
			wantPeerServiceRemappedFrom: "",
		},
		{
			name: "AWS-No-Service",
			spanOpts: []StartSpanOption{
				Tag("span.kind", "client"),
				Tag("region", "us-east-2"),
				Tag("db.system", "db-system"),
				Tag("db.name", "db-name"),
			},
			peerServiceDefaultsEnabled:  true,
			peerServiceMappings:         nil,
			wantPeerService:             "",
			wantPeerServiceSource:       "",
			wantPeerServiceRemappedFrom: "",
		},
		{
			name: "AWS-No-Region",
			spanOpts: []StartSpanOption{
				Tag("span.kind", "client"),
				Tag("aws_service", "S3"),
				Tag("db.system", "db-system"),
				Tag("db.name", "db-name"),
			},
			peerServiceDefaultsEnabled:  true,
			peerServiceMappings:         nil,
			wantPeerService:             "",
			wantPeerServiceSource:       "",
			wantPeerServiceRemappedFrom: "",
		},
		{
			name: "AWS-Nonexistent-Service-And-Region",
			spanOpts: []StartSpanOption{
				Tag("span.kind", "client"),
				Tag("aws_service", "notarealservice"),
				Tag("region", "notarealregion"),
				Tag("db.system", "db-system"),
				Tag("db.name", "db-name"),
			},
			peerServiceDefaultsEnabled:  true,
			peerServiceMappings:         nil,
			wantPeerService:             "",
			wantPeerServiceSource:       "",
			wantPeerServiceRemappedFrom: "",
		},
		{
			name: "AWS-No-Outbound-Request",
			spanOpts: []StartSpanOption{
				Tag("aws_service", "S3"),
				Tag("db.system", "db-system"),
				Tag("db.name", "db-name"),
			},
			peerServiceDefaultsEnabled:  true,
			peerServiceMappings:         nil,
			wantPeerService:             "",
			wantPeerServiceSource:       "",
			wantPeerServiceRemappedFrom: "",
		},
		{
			name: "AWS-S3",
			spanOpts: []StartSpanOption{
				Tag("span.kind", "client"),
				Tag("aws_service", "S3"),
				Tag("region", "us-east-2"),
				Tag("bucketname", "some-bucket"),
				Tag("db.system", "db-system"),
				Tag("db.name", "db-name"),
			},
			peerServiceDefaultsEnabled:  true,
			peerServiceMappings:         nil,
			wantPeerService:             "some-bucket.s3.us-east-2.amazonaws.com",
			wantPeerServiceSource:       "peer.service",
			wantPeerServiceRemappedFrom: "",
		},
		{
			name: "AWS-S3-No-Bucket",
			spanOpts: []StartSpanOption{
				Tag("span.kind", "client"),
				Tag("aws_service", "S3"),
				Tag("region", "us-east-2"),
				Tag("db.system", "db-system"),
				Tag("db.name", "db-name"),
			},
			peerServiceDefaultsEnabled:  true,
			peerServiceMappings:         nil,
			wantPeerService:             "s3.us-east-2.amazonaws.com",
			wantPeerServiceSource:       "peer.service",
			wantPeerServiceRemappedFrom: "",
		},
		{
			name: "AWS-DynamoDB",
			spanOpts: []StartSpanOption{
				Tag("span.kind", "client"),
				Tag("aws_service", "DynamoDB"),
				Tag("region", "us-east-2"),
				Tag("db.system", "db-system"),
				Tag("db.name", "db-name"),
			},
			peerServiceDefaultsEnabled:  true,
			peerServiceMappings:         nil,
			wantPeerService:             "dynamodb.us-east-2.amazonaws.com",
			wantPeerServiceSource:       "peer.service",
			wantPeerServiceRemappedFrom: "",
		},
		{
			name: "AWS-Kinesis",
			spanOpts: []StartSpanOption{
				Tag("span.kind", "client"),
				Tag("aws_service", "Kinesis"),
				Tag("region", "us-east-2"),
			},
			peerServiceDefaultsEnabled:  true,
			peerServiceMappings:         nil,
			wantPeerService:             "kinesis.us-east-2.amazonaws.com",
			wantPeerServiceSource:       "peer.service",
			wantPeerServiceRemappedFrom: "",
		},
		{
			name: "AWS-SNS",
			spanOpts: []StartSpanOption{
				Tag("span.kind", "client"),
				Tag("aws_service", "SNS"),
				Tag("region", "us-east-2"),
			},
			peerServiceDefaultsEnabled:  true,
			peerServiceMappings:         nil,
			wantPeerService:             "sns.us-east-2.amazonaws.com",
			wantPeerServiceSource:       "peer.service",
			wantPeerServiceRemappedFrom: "",
		},
		{
			name: "AWS-SQS",
			spanOpts: []StartSpanOption{
				Tag("span.kind", "client"),
				Tag("aws_service", "SQS"),
				Tag("region", "us-east-2"),
			},
			peerServiceDefaultsEnabled:  true,
			peerServiceMappings:         nil,
			wantPeerService:             "sqs.us-east-2.amazonaws.com",
			wantPeerServiceSource:       "peer.service",
			wantPeerServiceRemappedFrom: "",
		},
		{
			name: "AWS-Events",
			spanOpts: []StartSpanOption{
				Tag("span.kind", "client"),
				Tag("aws_service", "EventBridge"),
				Tag("region", "us-east-2"),
			},
			peerServiceDefaultsEnabled:  true,
			peerServiceMappings:         nil,
			wantPeerService:             "events.us-east-2.amazonaws.com",
			wantPeerServiceSource:       "peer.service",
			wantPeerServiceRemappedFrom: "",
		},
		{
			name: "DBClient",
			spanOpts: []StartSpanOption{
				Tag("span.kind", "client"),
				Tag("db.system", "some-db"),
				Tag("db.instance", "db-instance"),
			},
			peerServiceDefaultsEnabled:  true,
			peerServiceMappings:         nil,
			wantPeerService:             "db-instance",
			wantPeerServiceSource:       "db.instance",
			wantPeerServiceRemappedFrom: "",
		},
		{
			name: "DBClientDefaultsDisabled",
			spanOpts: []StartSpanOption{
				Tag("span.kind", "client"),
				Tag("db.system", "some-db"),
				Tag("db.instance", "db-instance"),
			},
			peerServiceDefaultsEnabled:  false,
			peerServiceMappings:         nil,
			wantPeerService:             "",
			wantPeerServiceSource:       "",
			wantPeerServiceRemappedFrom: "",
		},
		{
			name: "DBCassandra",
			spanOpts: []StartSpanOption{
				Tag("span.kind", "client"),
				Tag("db.system", "cassandra"),
				Tag("db.instance", "db-instance"),
				Tag("db.cassandra.contact.points", "h1,h2,h3"),
				Tag("out.host", "out-host"),
			},
			peerServiceDefaultsEnabled:  true,
			peerServiceMappings:         nil,
			wantPeerService:             "h1,h2,h3",
			wantPeerServiceSource:       "db.cassandra.contact.points",
			wantPeerServiceRemappedFrom: "",
		},
		{
			name: "DBCassandraWithoutContactPoints",
			spanOpts: []StartSpanOption{
				Tag("span.kind", "client"),
				Tag("db.system", "cassandra"),
				Tag("db.instance", "db-instance"),
				Tag("out.host", "out-host"),
			},
			peerServiceDefaultsEnabled:  true,
			peerServiceMappings:         nil,
			wantPeerService:             "",
			wantPeerServiceSource:       "",
			wantPeerServiceRemappedFrom: "",
		},
		{
			name: "GRPCClient",
			spanOpts: []StartSpanOption{
				Tag("span.kind", "client"),
				Tag("rpc.system", "grpc"),
				Tag("rpc.service", "rpc-service"),
				Tag("out.host", "out-host"),
			},
			peerServiceDefaultsEnabled:  true,
			peerServiceMappings:         nil,
			wantPeerService:             "rpc-service",
			wantPeerServiceSource:       "rpc.service",
			wantPeerServiceRemappedFrom: "",
		},
		{
			name: "OtherClients",
			spanOpts: []StartSpanOption{
				Tag("span.kind", "client"),
				Tag("out.host", "out-host"),
			},
			peerServiceDefaultsEnabled:  true,
			peerServiceMappings:         nil,
			wantPeerService:             "out-host",
			wantPeerServiceSource:       "out.host",
			wantPeerServiceRemappedFrom: "",
		},
		{
			name: "WithMapping",
			spanOpts: []StartSpanOption{
				Tag("span.kind", "client"),
				Tag("out.host", "out-host"),
			},
			peerServiceDefaultsEnabled: true,
			peerServiceMappings: map[string]string{
				"out-host": "remapped-out-host",
			},
			wantPeerService:             "remapped-out-host",
			wantPeerServiceSource:       "out.host",
			wantPeerServiceRemappedFrom: "out-host",
		},
		{
			// in this case we skip defaults calculation but track the source and run the remapping.
			name: "WithoutSpanKindAndPeerService",
			spanOpts: []StartSpanOption{
				Tag("peer.service", "peer-service"),
			},
			peerServiceDefaultsEnabled: false,
			peerServiceMappings: map[string]string{
				"peer-service": "remapped-peer-service",
			},
			wantPeerService:             "remapped-peer-service",
			wantPeerServiceSource:       "peer.service",
			wantPeerServiceRemappedFrom: "peer-service",
		},
	}
	for _, tc := range testCases {
		assertSpan := func(t *testing.T, s *Span) {
			if tc.wantPeerService == "" {
				assert.False(t, s.meta.Has("peer.service"))
			} else {
				v, _ := s.meta.Get("peer.service")
				assert.Equal(t, tc.wantPeerService, v)
			}
			if tc.wantPeerServiceSource == "" {
				assert.False(t, s.meta.Has("_dd.peer.service.source"))
			} else {
				v, _ := s.meta.Get("_dd.peer.service.source")
				assert.Equal(t, tc.wantPeerServiceSource, v)
			}
			if tc.wantPeerServiceRemappedFrom == "" {
				assert.False(t, s.meta.Has("_dd.peer.service.remapped_from"))
			} else {
				v, _ := s.meta.Get("_dd.peer.service.remapped_from")
				assert.Equal(t, tc.wantPeerServiceRemappedFrom, v)
			}
		}
		t.Run(tc.name, func(t *testing.T) {
			if strings.Contains(tc.name, "AWS-") {
				t.Setenv("AWS_LAMBDA_FUNCTION_NAME", "test_name")
			}

			tracer, transport, flush, stop, err := startTestTracer(t, WithLambdaMode(false))
			assert.Nil(t, err)
			defer stop()

			tracer.config.internalConfig.SetPeerServiceDefaultsEnabled(tc.peerServiceDefaultsEnabled, telemetry.OriginCode)
			tracer.config.internalConfig.SetPeerServiceMappings(tc.peerServiceMappings, telemetry.OriginCode)

			p := tracer.StartSpan("parent-span", tc.spanOpts...)
			opts := append([]StartSpanOption{ChildOf(p.Context())}, tc.spanOpts...)
			s := tracer.StartSpan("child-span", opts...)
			s.Finish()
			p.Finish()

			flush(1)
			traces := transport.Traces()
			require.Len(t, traces, 1)
			require.Len(t, traces[0], 2)

			t.Run("ParentSpan", func(t *testing.T) {
				assertSpan(t, traces[0][0])
			})
			t.Run("ChildSpan", func(t *testing.T) {
				assertSpan(t, traces[0][1])
			})
		})
	}
}

func TestSpanDDBaseService(t *testing.T) {
	run := func(t *testing.T, tracerOpts []StartOption, spanOpts []StartSpanOption) []*Span {
		prevSvc := globalconfig.ServiceName()
		t.Cleanup(func() { globalconfig.SetServiceName(prevSvc) })

		tracer, transport, flush, stop, err := startTestTracer(t, tracerOpts...)
		assert.Nil(t, err)
		t.Cleanup(stop)

		p := tracer.StartSpan("parent-span", spanOpts...)
		childSpanOpts := append([]StartSpanOption{ChildOf(p.Context())}, spanOpts...)
		s := tracer.StartSpan("child-span", childSpanOpts...)
		s.Finish()
		p.Finish()

		flush(1)
		traces := transport.Traces()
		require.Len(t, traces, 1)
		require.Len(t, traces[0], 2)

		return traces[0]
	}
	t.Run("span-service-not-equal-global-service", func(t *testing.T) {
		tracerOpts := []StartOption{
			WithService("global-service"),
		}
		spanOpts := []StartSpanOption{
			ServiceName("span-service"),
		}
		spans := run(t, tracerOpts, spanOpts)
		for _, s := range spans {
			assert.Equal(t, "span-service", s.service)
			v, _ := s.meta.Get("_dd.base_service")
			assert.Equal(t, "global-service", v)
		}
	})
	t.Run("span-service-equal-global-service", func(t *testing.T) {
		tracerOpts := []StartOption{
			WithService("global-service"),
		}
		spanOpts := []StartSpanOption{
			ServiceName("global-service"),
		}
		spans := run(t, tracerOpts, spanOpts)
		for _, s := range spans {
			assert.Equal(t, "global-service", s.service)
			assert.False(t, s.meta.Has("_dd.base_service"))
		}
	})
	t.Run("span-service-equal-different-case", func(t *testing.T) {
		tracerOpts := []StartOption{
			WithService("global-service"),
		}
		spanOpts := []StartSpanOption{
			ServiceName("GLOBAL-service"),
		}
		spans := run(t, tracerOpts, spanOpts)
		for _, s := range spans {
			assert.Equal(t, "GLOBAL-service", s.service)
			assert.False(t, s.meta.Has("_dd.base_service"))
		}
	})
	t.Run("global-service-not-set", func(t *testing.T) {
		spanOpts := []StartSpanOption{
			ServiceName("span-service"),
		}
		spans := run(t, nil, spanOpts)
		for _, s := range spans {
			assert.Equal(t, "span-service", s.service)
			// in this case we don't assert to a concrete value because the default tracer service name is calculated
			// based on the process name and might change depending on how tests are run.
			v, _ := s.meta.Get("_dd.base_service")
			assert.NotEmpty(t, v)
		}
	})
	t.Run("using-tag-option", func(t *testing.T) {
		tracerOpts := []StartOption{
			WithService("global-service"),
		}
		spanOpts := []StartSpanOption{
			Tag("service.name", "span-service"),
		}
		spans := run(t, tracerOpts, spanOpts)
		for _, s := range spans {
			assert.Equal(t, "span-service", s.service)
			v, _ := s.meta.Get("_dd.base_service")
			assert.Equal(t, "global-service", v)
		}
	})
}

func TestNewSpanContext(t *testing.T) {
	t.Run("basic", func(t *testing.T) {
		span := &Span{
			traceID:  1,
			spanID:   2,
			parentID: 3,
		}
		ctx := newSpanContext(span, nil)
		assert := assert.New(t)
		assert.Equal(ctx.traceID.Lower(), span.traceID)
		assert.Equal(ctx.spanID, span.spanID)
		assert.NotNil(ctx.trace)
		assert.Nil(ctx.trace.priority.Load())
		assert.Equal(ctx.trace.root, span)
		assert.Contains(ctx.trace.spans, span)
	})

	t.Run("priority", func(t *testing.T) {
		span := &Span{
			traceID:  1,
			spanID:   2,
			parentID: 3,
			metrics:  map[string]float64{keySamplingPriority: 1},
		}
		ctx := newSpanContext(span, nil)
		assert := assert.New(t)
		assert.Equal(ctx.traceID.Lower(), span.traceID)
		assert.Equal(ctx.spanID, span.spanID)
		assert.Equal(ctx.SpanID(), span.spanID)
		assert.Equal(*ctx.trace.priority.Load(), 1.)
		assert.Equal(ctx.trace.root, span)
		assert.Contains(ctx.trace.spans, span)
	})

	t.Run("root", func(t *testing.T) {
		t.Setenv(envPropagationStyleExtract, "datadog")
		_, _, _, stop, err := startTestTracer(t)
		assert.Nil(t, err)
		defer stop()
		assert := assert.New(t)
		ctx, err := NewPropagator(nil).Extract(TextMapCarrier(map[string]string{
			DefaultTraceIDHeader:  "1",
			DefaultParentIDHeader: "2",
			DefaultPriorityHeader: "3",
		}))
		assert.Nil(err)
		span := StartSpan("some-span", ChildOf(ctx))
		assert.EqualValues(uint64(1), ctx.traceID.Lower())
		assert.EqualValues(2, ctx.spanID)
		assert.EqualValues(3, *ctx.trace.priority.Load())
		assert.Equal(ctx.trace.root, span)
	})
}

func TestSpanContextParent(t *testing.T) {
	s := &Span{
		traceID:  1,
		spanID:   2,
		parentID: 3,
	}
	for name, parentCtx := range map[string]*SpanContext{
		"basic": {
			baggage:    map[string]string{"A": "A", "B": "B"},
			hasBaggage: 1,
			trace:      newTrace(),
		},
		"nil-trace": {},
		"priority": {
			baggage:    map[string]string{"A": "A", "B": "B"},
			hasBaggage: 1,
			trace: func() *trace {
				t := &trace{spans: []*Span{newBasicSpan("abc")}}
				v := 2.0
				t.priority.Store(&v)
				return t
			}(),
		},
		"sampling_decision": {
			baggage:    map[string]string{"A": "A", "B": "B"},
			hasBaggage: 1,
			trace: &trace{
				spans:            []*Span{newBasicSpan("abc")},
				samplingDecision: decisionKeep,
			},
		},
		"origin": {
			trace:  &trace{spans: []*Span{newBasicSpan("abc")}},
			origin: "synthetics",
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := newSpanContext(s, parentCtx)
			assert := assert.New(t)
			assert.Equal(ctx.traceID.Lower(), s.traceID)
			assert.Equal(ctx.spanID, s.spanID)
			if parentCtx.trace != nil {
				assert.Equal(len(ctx.trace.spans), len(parentCtx.trace.spans))
			}
			assert.NotNil(ctx.trace)
			assert.Contains(ctx.trace.spans, s)
			if parentCtx.trace != nil {
				assert.Equal(ctx.trace.priority.Load(), parentCtx.trace.priority.Load())
				assert.Equal(ctx.trace.samplingDecision, parentCtx.trace.samplingDecision)
			}
			assert.Equal(parentCtx.baggage, ctx.baggage)
			assert.Equal(parentCtx.origin, ctx.origin)
		})
	}
}

func TestSpanContextPushFull(t *testing.T) {
	defer func(old int) { traceMaxSize = old }(traceMaxSize)
	traceMaxSize = 2
	tp := new(log.RecordLogger)
	tp.Ignore(commonLogIgnore...)
	_, _, _, stop, err := startTestTracer(t, WithLogger(tp), WithLambdaMode(true), WithEnv("testEnv"))
	assert.Nil(t, err)
	defer stop()

	span1 := newBasicSpan("span1")
	span2 := newBasicSpan("span2")
	span3 := newBasicSpan("span3")

	buffer := newTrace()
	assert := assert.New(t)
	buffer.push(span1)
	log.Flush()
	assert.Len(tp.Logs(), 0)
	buffer.push(span2)
	log.Flush()
	assert.Len(tp.Logs(), 0)
	buffer.push(span3)
	log.Flush()
	assert.Contains(tp.Logs()[0], "ERROR: trace buffer full (2 spans)")
	for i, sp := range buffer.initialSpans {
		assert.Nil(sp, "initialSpans[%d] should be cleared after pre-flush overflow", i)
	}
}

func TestSpanContextBaggage(t *testing.T) {
	assert := assert.New(t)

	var ctx SpanContext
	ctx.setBaggageItem("key", "value")
	assert.Equal("value", ctx.baggage["key"])
}

func TestSpanContextIterator(t *testing.T) {
	assert := assert.New(t)

	got := make(map[string]string)
	ctx := SpanContext{baggage: map[string]string{"key": "value"}, hasBaggage: 1}
	ctx.ForeachBaggageItem(func(k, v string) bool {
		got[k] = v
		return true
	})

	assert.Len(got, 1)
	assert.Equal("value", got["key"])
}

func TestNilSpanContextIterator(t *testing.T) {
	got := make(map[string]string)
	var ctx *SpanContext
	ctx.ForeachBaggageItem(func(k, v string) bool {
		got[k] = v
		return true
	})

	assert.Len(t, got, 0)
}

func TestSpanContextIteratorBreak(t *testing.T) {
	got := make(map[string]string)
	ctx := SpanContext{baggage: map[string]string{"key": "value"}}
	ctx.ForeachBaggageItem(func(_, _ string) bool {
		return false
	})

	assert.Len(t, got, 0)
}

func BenchmarkBaggageItemPresent(b *testing.B) {
	ctx := SpanContext{baggage: map[string]string{"key": "value"}, hasBaggage: 1}
	for b.Loop() {
		ctx.ForeachBaggageItem(func(_, _ string) bool {
			return true
		})
	}
}

func BenchmarkBaggageItemEmpty(b *testing.B) {
	ctx := SpanContext{}
	for b.Loop() {
		ctx.ForeachBaggageItem(func(_, _ string) bool {
			return true
		})
	}
}

func TestReplacePropagatingTagsImmutability(t *testing.T) {
	// Mutating the input map after replacePropagatingTags must not affect the
	// stored snapshot — lock-free readers rely on the map being immutable.
	var tr trace
	tags := map[string]string{"key": "original"}
	tr.replacePropagatingTags(tags)

	tags["key"] = "mutated"
	tags["extra"] = "added"

	assert.Equal(t, "original", tr.propagatingTag("key"))
	assert.Equal(t, "", tr.propagatingTag("extra"))
}

func TestSetSamplingPriorityLocked(t *testing.T) {
	t.Run("NoPriorAndP0IsIgnored", func(t *testing.T) {
		var tr trace
		tr.mu.Lock()
		tr.setSamplingPriorityLocked(ext.PriorityAutoReject, samplernames.RemoteRate)
		tr.mu.Unlock()
		assert.Empty(t, tr.propagatingTag(keyDecisionMaker))
	})
	t.Run("UnknownSamplerIsIgnored", func(t *testing.T) {
		var tr trace
		tr.mu.Lock()
		tr.setSamplingPriorityLocked(ext.PriorityAutoReject, samplernames.Unknown)
		tr.mu.Unlock()
		assert.Empty(t, tr.propagatingTag(keyDecisionMaker))
	})
	t.Run("NoPriorAndP1IsAccepted", func(t *testing.T) {
		var tr trace
		tr.mu.Lock()
		tr.setSamplingPriorityLocked(ext.PriorityAutoKeep, samplernames.RemoteRate)
		tr.mu.Unlock()
		assert.Equal(t, "-2", tr.propagatingTag(keyDecisionMaker))
	})
	t.Run("PriorAndP1AndSameDMIsIgnored", func(t *testing.T) {
		var tr trace
		tr.propagatingTags.Store(map[string]string{keyDecisionMaker: "-1"})
		tr.dm = parseDecisionMaker("-1")
		tr.mu.Lock()
		tr.setSamplingPriorityLocked(ext.PriorityAutoKeep, samplernames.AgentRate)
		tr.mu.Unlock()
		assert.Equal(t, "-1", tr.propagatingTag(keyDecisionMaker))
	})
	t.Run("PriorAndP1DifferentDMAccepted", func(t *testing.T) {
		var tr trace
		tr.propagatingTags.Store(map[string]string{keyDecisionMaker: "-1"})
		tr.dm = parseDecisionMaker("-1")
		tr.mu.Lock()
		tr.setSamplingPriorityLocked(ext.PriorityAutoKeep, samplernames.RemoteRate)
		tr.mu.Unlock()
		assert.Equal(t, "-2", tr.propagatingTag(keyDecisionMaker))
	})
}

func TestTraceIDHexEncoded(t *testing.T) {
	var tid traceID
	tid.value[15] = 5
	tid.cacheHex()
	assert.Equal(t, "00000000000000000000000000000005", tid.HexEncoded())
}

// TestTraceIDHexConcurrentReads is a regression test for IR-53951. Before the
// fix in #4726, HexEncoded wrote its cache on the read path. Concurrent
// readers of a shared traceID can then see a torn string header. That read
// panics in isValidPropagatableTag with a nil pointer dereference.
//
// The test shares one traceID across goroutines. It reads the trace ID through
// each hex method that Inject uses, and compares each result with the expected
// value. Run it with -race to catch writes on the read path:
//
//	go test -race -run TestTraceIDHexConcurrentReads -count=5 ./ddtrace/tracer/
func TestTraceIDHexConcurrentReads(t *testing.T) {
	const (
		goroutines = 64
		iterations = 500
	)

	// localUpper has the layout of a locally generated 128-bit trace ID:
	// <32-bit unix seconds><32 bits of zero>. UpperHex takes its fast path
	// for this layout.
	localUpper := uint64(uint32(time.Now().Unix())) << 32

	tests := []struct {
		name     string
		upper    uint64
		lower    uint64
		cacheHex bool
	}{
		{name: "empty cache, local layout", upper: localUpper, lower: 0x1122334455667788},
		{name: "empty cache, any layout", upper: 0xdeadbeefcafebabe, lower: 0x1122334455667788},
		{name: "filled cache", upper: 0xdeadbeefcafebabe, lower: 0x1122334455667788, cacheHex: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := &SpanContext{}
			ctx.traceID.SetUpper(tc.upper)
			ctx.traceID.SetLower(tc.lower)
			if tc.cacheHex {
				ctx.traceID.cacheHex()
			}
			wantHex := fmt.Sprintf("%016x%016x", tc.upper, tc.lower)
			wantUpper := wantHex[:16]
			wantCache := ctx.traceID.hexEncoded

			var wg sync.WaitGroup
			start := make(chan struct{})
			for range goroutines {
				wg.Go(func() {
					<-start
					for range iterations {
						if got := ctx.traceID.HexEncoded(); got != wantHex {
							t.Errorf("HexEncoded() = %q, want %q", got, wantHex)
							return
						}
						if got := ctx.traceID.UpperHex(); got != wantUpper {
							t.Errorf("UpperHex() = %q, want %q", got, wantUpper)
							return
						}
						if got := ctx.TraceID(); got != wantHex {
							t.Errorf("TraceID() = %q, want %q", got, wantHex)
							return
						}
					}
				})
			}
			close(start)
			wg.Wait()

			// The read path must never write the cache.
			assert.Equal(t, wantCache, ctx.traceID.hexEncoded)
		})
	}
}

func TestTraceIDEmpty(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		var tid traceID
		assert.True(t, tid.Empty())
	})
	t.Run("not empty", func(t *testing.T) {
		var tid traceID
		tid.value[15] = 5
		assert.False(t, tid.Empty())
	})
}

func TestSpanIDHexEncoded(t *testing.T) {
	sid := spanIDHexEncoded(5, 16)
	assert.Equal(t, fmt.Sprintf("%016x", 5), sid)

	sid = spanIDHexEncoded(5, 32)
	assert.Equal(t, fmt.Sprintf("%032x", 5), sid)

	sid = spanIDHexEncoded(math.MaxInt64, 68)
	assert.Equal(t, fmt.Sprintf("%068x", math.MaxInt64), sid)

	sid = spanIDHexEncoded(math.MaxInt64, 128)
	assert.Equal(t, fmt.Sprintf("%0128x", math.MaxInt64), sid)

	sid = spanIDHexEncoded(math.MaxUint64, -16)
	assert.Equal(t, "ffffffffffffffff", sid)
	assert.Equal(t, spanIDHexEncoded(math.MaxUint64, 0), sid)
	assert.Equal(t, spanIDHexEncoded(math.MaxUint64, 16), sid)
}

func TestSpanProcessTags(t *testing.T) {
	testCases := []struct {
		name     string
		enabled  bool
		protocol float64
	}{
		{name: "v0.4/disabled", enabled: false, protocol: traceProtocolV04},
		{name: "v0.4/enabled", enabled: true, protocol: traceProtocolV04},
		{name: "v1/disabled", enabled: false, protocol: traceProtocolV1},
		{name: "v1/enabled", enabled: true, protocol: traceProtocolV1},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DD_EXPERIMENTAL_PROPAGATE_PROCESS_TAGS_ENABLED", strconv.FormatBool(tc.enabled))
			processtags.Reload()
			tracer, transport, flush, stop, err := startTestTracer(t, func(c *config) {
				c.internalConfig.SetTraceProtocol(tc.protocol, internalconfig.OriginCode)
			})
			assert.NoError(t, err)
			t.Cleanup(stop)

			p := tracer.StartSpan("p")
			c1 := p.StartChild("c1")
			c2 := p.StartChild("c2")
			c11 := c1.StartChild("c1-1")

			c11.Finish()
			c2.Finish()
			c1.Finish()
			p.Finish()

			flush(1)
			traces := transport.Traces()
			require.Len(t, traces, 1)
			require.Len(t, traces[0], 4)

			root := traces[0][0]
			assert.Equal(t, "p", root.name)
			if tc.enabled {
				assertProcessTags(t, traces)
			} else {
				for _, s := range traces[0] {
					assert.False(t, s.meta.Has("_dd.tags.process"))
				}
			}
		})
	}
}

func BenchmarkSpanIDHexEncoded(b *testing.B) {
	for b.Loop() {
		_ = spanIDHexEncoded(32, 16)
	}
}

func BenchmarkSpanIDSprintf(b *testing.B) {
	for b.Loop() {
		_ = fmt.Sprintf("%016x", 32)
	}
}

func BenchmarkTraceIDHasUpper(b *testing.B) {
	var tid traceID
	tid.value[7] = 1
	b.ResetTimer()
	for b.Loop() {
		_ = tid.HasUpper()
	}
}

func FuzzSpanIDHexEncoded(f *testing.F) {
	f.Add(-99, uint64(0))
	f.Add(16, uint64(1))
	f.Add(32, uint64(16))
	f.Add(0, uint64(math.MaxUint64))
	f.Fuzz(func(t *testing.T, p int, v uint64) {
		// We don't support negative padding nor right-padding.
		if p < 0 {
			return
		}
		expected := fmt.Sprintf(
			fmt.Sprintf("%%0%dx", p),
			v,
		)
		actual := spanIDHexEncoded(v, p)
		if actual != expected {
			t.Fatalf("expected %s, got %s", expected, actual)
		}
	})
}

func BenchmarkUpdateTracerGitMetadataTags(b *testing.B) {
	b.Run("old GetTracerGitMetadataTags", func(b *testing.B) {
		b.Setenv(internal.EnvGitMetadataEnabledFlag, "true")
		internal.RefreshGitMetadataTags()
		updateTags := func(tags map[string]string, key, value string) {
			if _, ok := tags[key]; !ok && value != "" {
				tags[key] = value
			}
		}
		// Emulates old implementation of GetTracerGitMetadataTags
		old := func() map[string]string {
			results := make(map[string]string)
			tags := internal.GetGitMetadataTags()
			updateTags(results, internal.TraceTagRepositoryURL, tags[internal.TagRepositoryURL])
			updateTags(results, internal.TraceTagCommitSha, tags[internal.TagCommitSha])
			updateTags(results, internal.TraceTagGoPath, tags[internal.TagGoPath])
			return results
		}
		var sink map[string]string
		b.ResetTimer()
		for b.Loop() {
			sink = old()
		}
		// This is to avoid the compiler optimizing out the map allocation.
		_ = sink
	})
	b.Run("new UpdateTracerGitMetadataTags", func(b *testing.B) {
		b.Setenv(internal.EnvGitMetadataEnabledFlag, "true")
		internal.RefreshGitMetadataTags()
		span := newBasicSpan("span")
		b.ResetTimer()
		for b.Loop() {
			updateTracerGitMetadataTags(span)
		}
	})
}

// genericCtxWithDM is a minimal ddtrace.SpanContext + spanContextV1Adapter that
// simulates a context arriving from an external (non-native) integration.
//   - propagatingTags: carries propagation metadata such as _dd.p.dm (decision maker),
//     used to test that FromGenericCtx correctly caches the sampling mechanism.
//   - decision: the sampling decision (decisionNone/Keep/Drop) from the external context,
//     used to test how FromGenericCtx translates it into DD trace semantics.
//   - priority: the numeric sampling priority (e.g. PriorityAutoKeep, PriorityAutoReject),
//     used to test that FromGenericCtx sets and locks the priority on the trace.
type genericCtxWithDM struct {
	propagatingTags map[string]string
	decision        uint32
	priority        *float64
}

func (g *genericCtxWithDM) SpanID() uint64                              { return 1 }
func (g *genericCtxWithDM) TraceID() string                             { return "1" }
func (g *genericCtxWithDM) TraceIDBytes() [16]byte                      { var b [16]byte; b[15] = 1; return b }
func (g *genericCtxWithDM) TraceIDLower() uint64                        { return 1 }
func (g *genericCtxWithDM) ForeachBaggageItem(_ func(k, v string) bool) {}
func (g *genericCtxWithDM) SamplingDecision() uint32                    { return g.decision }
func (g *genericCtxWithDM) Priority() *float64                          { return g.priority }
func (g *genericCtxWithDM) Origin() string                              { return "" }
func (g *genericCtxWithDM) PropagatingTags() map[string]string          { return g.propagatingTags }
func (g *genericCtxWithDM) Tags() map[string]string                     { return nil }

// TestFromGenericCtxDecisionMakerCached verifies that FromGenericCtx populates
// t.dm so that trace.decisionMaker() returns the correct sampling mechanism for
// traces arriving through generic (non-native) context adapters.
func TestFromGenericCtxDecisionMakerCached(t *testing.T) {
	keepPri := float64(ext.PriorityAutoKeep)
	ctx := &genericCtxWithDM{
		propagatingTags: map[string]string{keyDecisionMaker: "-4"},
		decision:        uint32(decisionKeep),
		priority:        &keepPri,
	}
	sc := FromGenericCtx(ctx)
	require.NotNil(t, sc.trace)
	assert.Equal(t, uint32(4), sc.trace.decisionMaker())
}

func TestFromGenericCtxSamplingDecision(t *testing.T) {
	t.Run("drop_preserves_CAS", func(t *testing.T) {
		// When an external context (e.g. OTel bridge) signals a drop decision,
		// FromGenericCtx should NOT set samplingDecision to decisionDrop directly.
		// It should leave it as decisionNone so that the keep()/drop() CAS flow
		// works normally — allowing error spans to rescue the trace.
		p := float64(ext.PriorityAutoReject)
		ctx := &genericCtxWithDM{
			decision: uint32(decisionDrop),
			priority: &p,
		}
		sc := FromGenericCtx(ctx)
		require.NotNil(t, sc.trace)

		// samplingDecision must be decisionNone, not decisionDrop.
		got := samplingDecision(sc.trace.samplingDecision)
		assert.Equal(t, decisionNone, got,
			"drop decision from external context should not be propagated directly; "+
				"samplingDecision should remain decisionNone so keep()/drop() CAS works")

		// Priority should still reflect the external intent (P0).
		pri, ok := sc.SamplingPriority()
		require.True(t, ok)
		assert.Equal(t, int(ext.PriorityAutoReject), pri,
			"priority should be set to AutoReject (P0) to preserve the external sampling intent")

		// Trace should be locked to prevent the DD sampler from overriding P0.
		assert.True(t, sc.trace.isLocked(),
			"trace should be locked to prevent resampling")

		// keep() CAS should succeed since samplingDecision is decisionNone.
		sc.trace.keep()
		got = samplingDecision(sc.trace.samplingDecision)
		assert.Equal(t, decisionKeep, got,
			"keep() should be able to CAS from decisionNone to decisionKeep, "+
				"allowing error spans to rescue the trace")
	})

	t.Run("keep_propagated", func(t *testing.T) {
		// When an external context signals a keep decision, FromGenericCtx
		// should propagate decisionKeep directly so the trace is guaranteed
		// to be sent.
		p := float64(ext.PriorityAutoKeep)
		ctx := &genericCtxWithDM{
			decision: uint32(decisionKeep),
			priority: &p,
		}
		sc := FromGenericCtx(ctx)
		require.NotNil(t, sc.trace)

		got := samplingDecision(sc.trace.samplingDecision)
		assert.Equal(t, decisionKeep, got,
			"keep decision from external context should be propagated directly")

		pri, ok := sc.SamplingPriority()
		require.True(t, ok)
		assert.Equal(t, int(ext.PriorityAutoKeep), pri)

		assert.True(t, sc.trace.isLocked(),
			"trace should be locked to prevent resampling")
	})

	t.Run("drop_error_span_rescue", func(t *testing.T) {
		// Simulate the OTel bridge scenario: unsampled parent produces a child
		// span that has an error. The error span should rescue the trace via
		// keep(), which only works if samplingDecision starts as decisionNone.
		p := float64(ext.PriorityAutoReject)
		ctx := &genericCtxWithDM{
			decision: uint32(decisionDrop),
			priority: &p,
		}
		sc := FromGenericCtx(ctx)
		require.NotNil(t, sc.trace)

		// Simulate an error on the trace (as setErrorFlagLocked would do).
		sc.errors.Add(1)
		assert.Greater(t, sc.errors.Load(), int32(0))

		// keep() must succeed: CAS(decisionNone -> decisionKeep).
		sc.trace.keep()
		got := samplingDecision(sc.trace.samplingDecision)
		assert.Equal(t, decisionKeep, got,
			"error span should rescue the trace: keep() must CAS to decisionKeep")

		// After keep(), drop() should be a no-op (CAS from decisionNone fails).
		sc.trace.drop()
		got = samplingDecision(sc.trace.samplingDecision)
		assert.Equal(t, decisionKeep, got,
			"drop() after keep() should be a no-op — the trace stays rescued")
	})
}

// genericCtxIDs is a minimal ddtrace.SpanContext with configurable IDs and
// baggage. With zero IDs and no baggage it behaves like the v1 shim's
// SpanContextV1Adapter{Ctx: NoopSpanContext{}}, which reaches FromGenericCtx
// when v1 code passes the context of the NoopSpan returned by SpanFromContext
// to ChildOf.
type genericCtxIDs struct {
	traceID [16]byte
	spanID  uint64
	baggage map[string]string
}

func (g genericCtxIDs) SpanID() uint64         { return g.spanID }
func (g genericCtxIDs) TraceIDBytes() [16]byte { return g.traceID }
func (g genericCtxIDs) TraceIDLower() uint64   { return binary.BigEndian.Uint64(g.traceID[8:]) }
func (g genericCtxIDs) TraceID() string        { return fmt.Sprintf("%032x", g.traceID) }
func (g genericCtxIDs) ForeachBaggageItem(handler func(k, v string) bool) {
	for k, v := range g.baggage {
		if !handler(k, v) {
			return
		}
	}
}

// TestFromGenericCtxWithoutTraceID verifies that a generic parent context with
// no usable trace ID starts a new trace instead of producing spans with trace
// ID 0, which the Agent drops (reason:trace_id_zero).
func TestFromGenericCtxWithoutTraceID(t *testing.T) {
	for name, parent := range map[string]genericCtxIDs{
		"noop":        {},
		"span ID set": {spanID: 42},
		"baggage":     {baggage: map[string]string{"user.id": "u1"}},
	} {
		t.Run(name, func(t *testing.T) {
			tracer, transport, flush, stop, err := startTestTracer(t)
			require.NoError(t, err)
			defer stop()

			child := tracer.StartSpan("child", ChildOf(FromGenericCtx(parent)))
			grandchild := tracer.StartSpan("grandchild", ChildOf(child.Context()))

			assert.NotZero(t, child.Context().TraceIDLower(), "child span has trace ID 0")
			assert.Zero(t, child.parentID, "child should not have a parent")
			assert.Same(t, child, child.Root(), "child should be the local root")

			got := map[string]string{}
			child.Context().ForeachBaggageItem(func(k, v string) bool {
				got[k] = v
				return true
			})
			if parent.baggage == nil {
				assert.Empty(t, got)
			} else {
				assert.Equal(t, parent.baggage, got, "baggage should be kept")
			}

			grandchild.Finish()
			child.Finish()
			flush(1)
			traces := transport.Traces()
			require.Len(t, traces, 1)
			require.Len(t, traces[0], 2)
			for _, s := range traces[0] {
				assert.NotZerof(t, s.traceID, "flushed span %q has trace ID 0", s.name)
			}
		})
	}
}

// TestFromGenericCtxWithTraceIDIsParent guards against the zero-trace-ID
// handling above treating valid generic parents as new traces. That includes
// 128-bit IDs with only upper bits set, which are valid W3C/OTel trace IDs.
func TestFromGenericCtxWithTraceIDIsParent(t *testing.T) {
	var full, upperOnly [16]byte
	binary.BigEndian.PutUint64(full[:8], 0x1234)
	binary.BigEndian.PutUint64(full[8:], 0x5678)
	binary.BigEndian.PutUint64(upperOnly[:8], 0x1234)

	for name, id := range map[string][16]byte{
		"full 128-bit":    full,
		"upper bits only": upperOnly,
	} {
		t.Run(name, func(t *testing.T) {
			tracer, _, _, stop, err := startTestTracer(t)
			require.NoError(t, err)
			defer stop()

			child := tracer.StartSpan("child", ChildOf(FromGenericCtx(genericCtxIDs{traceID: id, spanID: 42})))
			defer child.Finish()

			assert.Equal(t, id, child.Context().TraceIDBytes())
			assert.Equal(t, uint64(42), child.parentID)
		})
	}
}

// TestChildInheritsUpdatedParentService verifies that when a parent span's service
// is changed via SetTag after creation, a subsequently-started child inherits the
// updated service name from the parent's span snapshot.
func TestChildInheritsUpdatedParentService(t *testing.T) {
	trc, _, _, stop, err := startTestTracer(t, WithService("global-svc"))
	require.NoError(t, err)
	defer stop()

	parent := trc.StartSpan("parent", ServiceName("original-svc"))
	defer parent.Finish()
	parent.SetTag(ext.ServiceName, "updated-svc")

	child := trc.StartSpan("child", ChildOf(parent.Context()))
	defer child.Finish()

	assert.Equal(t, "updated-svc", child.service)
}

// TestExtractedContextOriginMarkedOnFirstChildOnly verifies that origin from an
// extracted remote context is set on the first local child span only. The condition
// context.trace.root == nil must be true for remote contexts and false for local ones.
func TestExtractedContextOriginMarkedOnFirstChildOnly(t *testing.T) {
	trc, _, _, stop, err := startTestTracer(t)
	require.NoError(t, err)
	defer stop()

	// Simulate a remote extracted context with an origin.
	// +checklocksignore — initialization time, not yet shared.
	remoteCtx := &SpanContext{
		traceID: traceIDFrom64Bits(42),
		spanID:  99,
		origin:  "synthetics",
	}
	remoteCtx.trace = newTrace() // trace.root is nil — no local spans yet

	child := trc.StartSpan("local-op", ChildOf(remoteCtx))
	defer child.Finish()

	origin, ok := child.meta.Get(keyOrigin)
	assert.True(t, ok, "first local span from remote context should have origin marked")
	assert.Equal(t, "synthetics", origin)

	// Grandchild: parent.Context().trace.root is now non-nil, so origin must not be set.
	grandchild := trc.StartSpan("grandchild", ChildOf(child.Context()))
	defer grandchild.Finish()

	_, hasOrigin := grandchild.meta.Get(keyOrigin)
	assert.False(t, hasOrigin, "grandchild should not have origin — it is not the first local span")
}

// TestSpanSnapshotFieldsMirrorSetTag verifies that context.spanSnapshot is updated
// when env, version, and peer.service tags are mutated on a live span via SetTag.
func TestSpanSnapshotFieldsMirrorSetTag(t *testing.T) {
	trc, _, _, stop, err := startTestTracer(t)
	require.NoError(t, err)
	defer stop()

	span := trc.StartSpan("op")
	defer span.Finish()

	span.SetTag(ext.Environment, "staging")
	span.SetTag(ext.Version, "2.0")
	span.SetTag(ext.PeerService, "my-peer")

	spanSnapshot := span.context.getSpanSnapshot()
	assert.Equal(t, "staging", spanSnapshot.env)
	assert.Equal(t, "2.0", spanSnapshot.version)
	assert.Equal(t, "my-peer", spanSnapshot.peerService)
}

// TestSiblingSpansGetFreshSpanSnapshot verifies that each sibling span captures
// the parent's span snapshot at its own creation time, and that siblings do not
// share or leak context state between them.
func TestSiblingSpansGetFreshSpanSnapshot(t *testing.T) {
	trc, _, _, stop, err := startTestTracer(t, WithService("global-svc"))
	require.NoError(t, err)
	defer stop()

	parent := trc.StartSpan("parent", ServiceName("parent-svc"))
	defer parent.Finish()

	child1 := trc.StartSpan("child1", ChildOf(parent.Context()))
	defer child1.Finish()

	parent.SetTag(ext.ServiceName, "new-parent-svc")

	child2 := trc.StartSpan("child2", ChildOf(parent.Context()))
	defer child2.Finish()

	assert.Equal(t, "parent-svc", child1.service, "child1 was created before service update")
	assert.Equal(t, "new-parent-svc", child2.service, "child2 was created after service update")
	assert.Equal(t, "parent-svc", child1.context.getSpanSnapshot().service)
	assert.Equal(t, "new-parent-svc", child2.context.getSpanSnapshot().service)
}

func TestSpanSnapshotFieldsConcurrentAccess(t *testing.T) {
	trc, _, _, stop, err := startTestTracer(t)
	require.NoError(t, err)
	defer stop()

	parent := trc.StartSpan("parent")
	defer parent.Finish()
	ctx := parent.Context()

	var wg sync.WaitGroup
	errCh := make(chan error, 100)
	for i := range 100 {
		wg.Add(3)
		go func(i int) {
			defer wg.Done()
			parent.SetTag(ext.Environment, fmt.Sprintf("env-%d", i))
			parent.SetTag(ext.Version, fmt.Sprintf("version-%d", i))
			parent.SetTag(ext.PeerService, fmt.Sprintf("peer-%d", i))
			parent.SetTag(ext.ServiceName, fmt.Sprintf("service-%d", i))
		}(i)
		go func() {
			defer wg.Done()
			child := trc.StartSpan("child", ChildOf(ctx))
			child.Finish()
		}()
		go func() {
			defer wg.Done()
			carrier := SQLCommentCarrier{
				Query:         "SELECT 1",
				Mode:          DBMPropagationModeService,
				DBServiceName: "db",
			}
			errCh <- carrier.Inject(ctx)
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		assert.NoError(t, err)
	}
}

func TestRetainedSpanContextDoesNotKeepChildSpansAlive(t *testing.T) {
	t.Run("processed", func(t *testing.T) {
		trc, _, _, stop, err := startTestTracer(t, WithSpanPool(false))
		require.NoError(t, err)

		rootCtx, weakChild := func() (*SpanContext, weak.Pointer[Span]) {
			root := trc.StartSpan("root")
			child := trc.StartSpan("child", ChildOf(root.Context()))
			w := weak.Make(child)
			child.Finish()
			root.Finish()
			return root.Context(), w
		}()

		// Stop drains trc.out so processOutChunk has completed for the trace.
		stop()

		tr := rootCtx.trace
		assert.Nil(t, tr.finalChunk.spans)
		assert.Nil(t, tr.finalChunk.spansToRelease)
		for i, sp := range tr.initialSpans {
			assert.Nil(t, sp, "initialSpans[%d] should be cleared after full flush", i)
		}

		if !deadlockBuildEnabled {
			for range 10 {
				runtime.GC()
				if weakChild.Value() == nil {
					break
				}
			}
			assert.Nil(t, weakChild.Value(), "retained SpanContext kept child span alive after full flush")
		}
		runtime.KeepAlive(rootCtx)
	})

	t.Run("queue_full_drop", func(t *testing.T) {
		trc, err := newUnstartedTracer(WithSpanPool(false))
		require.NoError(t, err)
		defer trc.Stop()
		prev := getGlobalTracer()
		setGlobalTracer(trc)
		defer setGlobalTracer(prev)

		// Fill the output queue so the next full flush is dropped.
		for range cap(trc.out) {
			trc.out <- &chunk{}
		}

		rootCtx, weakChild := func() (*SpanContext, weak.Pointer[Span]) {
			root := trc.StartSpan("root")
			child := trc.StartSpan("child", ChildOf(root.Context()))
			w := weak.Make(child)
			child.Finish()
			root.Finish()
			return root.Context(), w
		}()

		tr := rootCtx.trace
		assert.Nil(t, tr.finalChunk.spans)
		assert.Nil(t, tr.finalChunk.spansToRelease)
		for i, sp := range tr.initialSpans {
			assert.Nil(t, sp, "initialSpans[%d] should be cleared after dropped flush", i)
		}

		if !deadlockBuildEnabled {
			for range 10 {
				runtime.GC()
				if weakChild.Value() == nil {
					break
				}
			}
			assert.Nil(t, weakChild.Value(), "retained SpanContext kept child span alive after dropped flush")
		}
		runtime.KeepAlive(rootCtx)
	})

	t.Run("inline_growth", func(t *testing.T) {
		trc, _, _, stop, err := startTestTracer(t, WithSpanPool(false))
		require.NoError(t, err)
		defer stop()

		root := trc.StartSpan("root")
		for range defaultTraceStartSize {
			child := trc.StartSpan("child", ChildOf(root.Context()))
			child.Finish()
		}

		tr := root.context.trace
		tr.mu.RLock()
		for i, sp := range tr.initialSpans {
			assert.Nil(t, sp, "initialSpans[%d] should be cleared after slice growth", i)
		}
		tr.mu.RUnlock()

		root.Finish()
	})

	t.Run("late_overflow_preserves_queued_final_chunk", func(t *testing.T) {
		defer setupteardown(defaultTraceStartSize, 3)()

		trc, err := newUnstartedTracer(WithSpanPool(false))
		require.NoError(t, err)
		defer trc.Stop()
		prev := getGlobalTracer()
		setGlobalTracer(trc)
		defer setGlobalTracer(prev)

		root := trc.StartSpan("root")
		child := trc.StartSpan("child", ChildOf(root.Context()))
		child.Finish()
		root.Finish()

		require.Len(t, trc.out, 1, "first full flush should be queued")

		// Push unfinished late children until traceMaxSize is exceeded while
		// finalChunk is still queued.
		late := make([]*Span, 4)
		for i := range late {
			late[i] = trc.StartSpan("late", ChildOf(root.Context()))
		}
		require.True(t, root.context.trace.full, "late children should overflow traceMaxSize")
		for _, s := range late {
			s.Finish()
		}

		queued := <-trc.out
		require.Len(t, queued.spans, 2)
		require.NotNil(t, queued.spans[0])
		require.NotNil(t, queued.spans[1])

		trc.processOutChunk(queued)

		tr := root.context.trace
		assert.Nil(t, tr.finalChunk.spans)
		assert.Nil(t, tr.finalChunk.spansToRelease)
		for i, sp := range tr.initialSpans {
			assert.Nil(t, sp, "initialSpans[%d] should be cleared after worker processes finalChunk", i)
		}
	})
}

func TestTraceIDUpperHexCacheHit(t *testing.T) {
	var tid traceID
	binary.BigEndian.PutUint32(tid.value[:4], 123456)
	tid.value[15] = 0xab
	want := tid.HexEncoded()[:16]
	assert.Equal(t, want, tid.UpperHex()) // store branch
	assert.Equal(t, want, tid.UpperHex()) // hit branch (cached.sec == sec)
}

func TestSetPropagatingTagUnsafePrebuiltDMImmutability(t *testing.T) {
	prebuiltPtr := reflect.ValueOf(prebuiltDM0.(map[string]string)).Pointer()

	t.Run("direct", func(t *testing.T) {
		t1 := newTrace()
		t1.setSamplingPriority(ext.PriorityAutoKeep, samplernames.Default)
		require.Equal(t, prebuiltPtr, reflect.ValueOf(t1.loadPropagatingTags()).Pointer())

		t1.setPropagatingTagUnsafe("_dd.p.usr.id", "leaked")

		assert.NotEqual(t, prebuiltPtr, reflect.ValueOf(t1.loadPropagatingTags()).Pointer())
		assert.Equal(t, map[string]string{keyDecisionMaker: "-0"}, prebuiltDM0.(map[string]string))

		t2 := newTrace()
		t2.setSamplingPriority(ext.PriorityAutoKeep, samplernames.Default)
		assert.Equal(t, map[string]string{keyDecisionMaker: "-0"}, t2.loadPropagatingTags())
	})

	t.Run("w3c_extract", func(t *testing.T) {
		t.Setenv(envPropagationStyleExtract, "tracecontext")
		propagator := NewPropagator(nil)
		carrier := TextMapCarrier{
			traceparentHeader: "00-00000000000000001111111111111111-2222222222222222-01",
			tracestateHeader:  "dd=s:0;t.usr.id:leaked",
		}
		ctx, err := propagator.Extract(carrier)
		require.NoError(t, err)

		assert.NotEqual(t, prebuiltPtr, reflect.ValueOf(ctx.trace.loadPropagatingTags()).Pointer())
		assert.Equal(t, map[string]string{keyDecisionMaker: "-0"}, prebuiltDM0.(map[string]string))
		assert.Equal(t, "leaked", ctx.trace.propagatingTag("_dd.p.usr.id"))
	})
}
