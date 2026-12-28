// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package kafkatrace

import (
	"context"
	"encoding/hex"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
)

func TestWrapProduceChannelWithDone(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()
	tr := NewKafkaTracer(testInstr, CKGoVersion1, 0)
	translate := func(m *simpleMessage) Message { return m }

	t.Run("no produce channel", func(t *testing.T) {
		// With the produce channel disabled, Close waits for done right
		// away, so it must already be closed.
		in, done := WrapProduceChannelWithDone[*simpleMessage](tr, nil, translate)
		assert.Nil(t, in)
		select {
		case <-done:
		default:
			t.Fatal("done must be closed when there is no produce channel")
		}
	})
	t.Run("forwards the messages, then closes done", func(t *testing.T) {
		out := make(chan *simpleMessage, 2)
		in, done := WrapProduceChannelWithDone(tr, out, translate)
		msg := &simpleMessage{tp: simpleTopicPartition{topic: "test-topic"}}
		in <- msg
		in <- msg
		close(in)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("done must be closed after the messages were forwarded")
		}
		require.Len(t, out, 2, "done must be closed only after every message was sent to out")
	})
}

// TestStartProduceSpanConcurrentInject is a regression test for IR-53951.
// Concurrent Inject calls raced on a shared trace ID during Kafka writes.
// Before #4726, a torn read of its hex cache caused a nil pointer panic.
//
// The test shares one parent span across goroutines through WithContext. Half
// of the goroutines inject the parent into the message headers and then call
// StartProduceSpan. The other half call StartProduceSpan on
// a message with no headers, so the producer span is a child of the shared
// parent. Each message must then carry the trace ID of the parent.
//
// Run it with -race:
//
//	go test -race -run TestStartProduceSpanConcurrentInject ./contrib/confluentinc/confluent-kafka-go/kafkatrace/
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

			// The WithContext parent takes precedence over headers. So messages
			// with headers use a tracer without it, to depend on extraction.
			headersTracer := NewKafkaTracer(testInstr, CKGoVersion2, 0)
			contextTracer := NewKafkaTracer(testInstr, CKGoVersion2, 0, WithContext(tracer.ContextWithSpan(context.Background(), parent)))
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := range goroutines {
				tr := headersTracer
				if i%2 != 0 {
					tr = contextTracer
				}
				wg.Go(func() {
					<-start
					for range iterations {
						msg := &simpleMessage{tp: simpleTopicPartition{topic: "orders"}}
						if i%2 == 0 {
							if err := tracer.Inject(parentCtx, NewMessageCarrier(msg)); err != nil {
								t.Errorf("Inject failed: %v", err)
								return
							}
						}
						span := tr.StartProduceSpan(msg)
						spanID := span.Context().SpanID()
						span.Finish()

						got, err := tracer.Extract(NewMessageCarrier(msg))
						if err != nil {
							t.Errorf("Extract failed: %v", err)
							return
						}
						if got.TraceID() != want {
							t.Errorf("trace ID = %q, want %q", got.TraceID(), want)
							return
						}
						if got.SpanID() != spanID {
							t.Errorf("span ID = %d, want producer span ID %d", got.SpanID(), spanID)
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
			assert.Equal(t, goroutines*iterations, produced)
		})
	}
}
