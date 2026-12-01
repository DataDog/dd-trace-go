// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package mongo

import (
	"context"
	"runtime"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
)

// BenchmarkMonitorStarted measures monitor.Started, which the mongo driver
// calls once per command via the event.CommandMonitor hook returned by
// NewMonitor. It goes through a real tracer.StartSpanFromContext call, like
// production code, so option values escape to the heap the same way they do
// in production instead of being optimized away by inlining (caller and
// tracer.Tag/WithStartSpanConfig live in different packages here, same as
// valkey's BenchmarkStartSpan). NewMonitor defaults maxQuerySize to -1 (query
// capture on, uncapped), so "default" explicitly disables it via
// WithMaxQuerySize(0) and "with_query_capture" uses NewMonitor's actual
// default to add the extra dynamic tag, matching the n=6 scenario cited in
// CONTRIBUTING.md's BenchmarkTagsVsWithTags table.
func BenchmarkMonitorStarted(b *testing.B) {
	err := tracer.Start(tracer.WithTestDefaults(nil))
	if err != nil {
		b.Fatal(err)
	}
	defer tracer.Stop()

	raw, err := bson.Marshal(bson.D{{Key: "test-item", Value: "test-value"}})
	if err != nil {
		b.Fatal(err)
	}
	evt := &event.CommandStartedEvent{
		Command:      raw,
		DatabaseName: "test-database",
		CommandName:  "insert",
		RequestID:    1,
		ConnectionID: "localhost:27017[1]",
	}

	b.Run("default", func(b *testing.B) {
		cm := NewMonitor(WithMaxQuerySize(0))
		ctx := context.Background()
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			cm.Started(ctx, evt)
		}
	})

	b.Run("with_query_capture", func(b *testing.B) {
		cm := NewMonitor()
		ctx := context.Background()
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			cm.Started(ctx, evt)
		}
	})

	// A 256 KiB command captured with WithMaxQuerySize(1024). B/op includes
	// MarshalExtJSON's own full-size buffer, which is freed right away.
	// retained-B/span is what each open span keeps alive, and it should stay near
	// the 1 KiB cap plus the span itself rather than grow with the command.
	b.Run("capped_large_query", func(b *testing.B) {
		large, err := bson.Marshal(bson.D{{Key: "insert", Value: strings.Repeat("a", 256<<10)}})
		if err != nil {
			b.Fatal(err)
		}
		largeEvt := *evt
		largeEvt.Command = large
		cm := NewMonitor(WithMaxQuerySize(1024))
		ctx := context.Background()
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			cm.Started(ctx, &largeEvt)
		}
		b.StopTimer()
		b.ReportMetric(retainedPerSpan(cm, largeEvt, 256), "retained-B/span")
	})
}

// retainedPerSpan starts n spans that stay open in cm, and returns the average
// heap each one keeps alive.
func retainedPerSpan(cm *event.CommandMonitor, evt event.CommandStartedEvent, n int) float64 {
	ctx := context.Background()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for i := range n {
		// Distinct request IDs keep every span in the monitor's map of open spans.
		evt.RequestID = int64(1_000_000 + i)
		cm.Started(ctx, &evt)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(evt.Command)
	runtime.KeepAlive(cm)
	return float64(int64(after.HeapAlloc)-int64(before.HeapAlloc)) / float64(n)
}
