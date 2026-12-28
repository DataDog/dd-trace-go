// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracing

import (
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"sync"
	"testing"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTracerAnalyticsSettings(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		tr := NewTracer(KafkaConfig{})
		assert.True(t, math.IsNaN(tr.analyticsRate))
	})

	t.Run("global", func(t *testing.T) {
		t.Skip("global flag disabled")
		testutils.SetGlobalAnalyticsRate(t, 0.4)

		tr := NewTracer(KafkaConfig{})
		assert.Equal(t, 0.4, tr.analyticsRate)
	})

	t.Run("enabled", func(t *testing.T) {
		tr := NewTracer(KafkaConfig{}, WithAnalytics(true))
		assert.Equal(t, 1.0, tr.analyticsRate)
	})

	t.Run("override", func(t *testing.T) {
		testutils.SetGlobalAnalyticsRate(t, 0.4)

		tr := NewTracer(KafkaConfig{}, WithAnalyticsRate(0.2))
		assert.Equal(t, 0.2, tr.analyticsRate)
	})

	t.Run("withEnv", func(t *testing.T) {
		t.Setenv("DD_DATA_STREAMS_ENABLED", "true")
		tr := NewTracer(KafkaConfig{})
		assert.True(t, tr.dataStreamsEnabled)
	})

	t.Run("optionOverridesEnv", func(t *testing.T) {
		t.Setenv("DD_DATA_STREAMS_ENABLED", "false")
		tr := NewTracer(KafkaConfig{})
		WithDataStreams().apply(tr)
		assert.True(t, tr.dataStreamsEnabled)
	})
}

func TestClusterIDConcurrency(t *testing.T) {
	tr := NewTracer(KafkaConfig{})

	const numReaders = 10
	const numIterations = 1000

	var wg sync.WaitGroup

	wg.Go(func() {
		for range numIterations {
			tr.SetClusterID(fmt.Sprintf("cluster-%d", 0))
		}
	})

	for range numReaders {
		wg.Go(func() {
			for range numIterations {
				id := tr.ClusterID()
				// The ID should either be empty (not yet set) or a valid cluster ID
				if id != "" {
					assert.Contains(t, id, "cluster-")
				}
			}
		})
	}

	wg.Wait()

	assert.NotEmpty(t, tr.ClusterID())
}

type testWriter struct{ topic string }

func (w testWriter) GetTopic() string { return w.topic }

// TestStartProduceSpanConcurrentInject is a regression test for IR-53951.
// Concurrent Inject calls raced on a shared trace ID during Kafka writes.
// Before #4726, a torn read of its hex cache caused a nil pointer panic.
//
// The test shares one parent span across goroutines. Half of them inject the
// parent into a message. The other half call
// StartProduceSpan, as KafkaWriter.WriteMessages does for each message. That
// starts a child that copies the hex cache of the parent, and injects the
// child. Each message must then carry the trace ID of the parent.
//
// Run it with -race:
//
//	go test -race -run TestStartProduceSpanConcurrentInject ./contrib/segmentio/kafka-go/internal/tracing/
func TestStartProduceSpanConcurrentInject(t *testing.T) {
	t.Setenv("DD_TRACE_128_BIT_TRACEID_GENERATION_ENABLED", "true")
	t.Setenv("DD_TRACE_PROPAGATION_STYLE_INJECT", "datadog")
	t.Setenv("DD_TRACE_PROPAGATION_STYLE_EXTRACT", "datadog")
	t.Setenv("DD_TRACE_PROPAGATION_BEHAVIOR_EXTRACT", "continue")
	// Starting the tracer refreshes the trace ID generation setting used by mocktracer.
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithAppSecEnabled(false)))
	tracer.Stop()

	const (
		goroutines = 32
		iterations = 50
	)

	tests := []struct {
		name   string
		parent func(t *testing.T) *tracer.Span
	}{
		{
			// A span started locally has an empty hex cache.
			name: "local parent",
			parent: func(*testing.T) *tracer.Span {
				return tracer.StartSpan("parent")
			},
		},
		{
			// A child of an extracted context starts with the hex cache
			// filled.
			name: "extracted parent",
			parent: func(t *testing.T) *tracer.Span {
				src := tracer.StartSpan("upstream")
				defer src.Finish()
				carrier := tracer.TextMapCarrier{}
				require.NoError(t, tracer.Inject(src.Context(), carrier))
				sctx, err := tracer.Extract(carrier)
				require.NoError(t, err)
				return tracer.StartSpan("parent", tracer.ChildOf(sctx))
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			parent := tc.parent(t)
			defer parent.Finish()
			parentCtx := parent.Context()
			// Build the expected value from the raw bytes. TraceID can read
			// the hex cache, which is what the test checks.
			tid := parentCtx.TraceIDBytes()
			want := hex.EncodeToString(tid[:])
			require.NotEqual(t, "0000000000000000", want[:16], "test requires a 128-bit trace ID so Inject reads the upper half")
			ctx := tracer.ContextWithSpan(context.Background(), parent)

			tr := NewTracer(KafkaConfig{})
			w := testWriter{topic: "orders"}
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := range goroutines {
				wg.Go(func() {
					<-start
					for range iterations {
						msg := &benchMsg{}
						wantSpanID := parentCtx.SpanID()
						if i%2 == 0 {
							if err := tracer.Inject(parentCtx, NewMessageCarrier(msg)); err != nil {
								t.Errorf("Inject failed: %v", err)
								return
							}
						} else {
							span := tr.StartProduceSpan(ctx, w, msg)
							wantSpanID = span.Context().SpanID()
							tr.FinishProduceSpan(span, 0, 0, nil)
						}

						got, err := tracer.Extract(NewMessageCarrier(msg))
						if err != nil {
							t.Errorf("Extract failed: %v", err)
							return
						}
						if got.TraceID() != want {
							t.Errorf("trace ID = %q, want %q", got.TraceID(), want)
							return
						}
						if got.SpanID() != wantSpanID {
							t.Errorf("span ID = %d, want %d", got.SpanID(), wantSpanID)
							return
						}
					}
				})
			}
			close(start)
			wg.Wait()

			var produced int
			for _, s := range mt.FinishedSpans() {
				if s.Tag(ext.SpanKind) == ext.SpanKindProducer {
					produced++
				}
			}
			assert.Equal(t, goroutines/2*iterations, produced)
		})
	}
}
