// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datastreams

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/DataDog/sketches-go/ddsketch"
	"github.com/DataDog/sketches-go/ddsketch/pb/sketchpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tinylib/msgp/msgp"
	"google.golang.org/protobuf/proto"

	"github.com/DataDog/dd-trace-go/v2/datastreams/options"
)

func TestQuantizeHopLatency(t *testing.T) {
	for _, d := range []time.Duration{2 * time.Microsecond, time.Millisecond, 37 * time.Millisecond, 400 * time.Millisecond, 3 * time.Second, time.Hour} {
		got := dequantizeHopLatency(quantizeHopLatency(d))
		assert.InEpsilon(t, float64(d), float64(got), 0.05, "duration %s", d)
	}
	assert.Equal(t, uint8(0), quantizeHopLatency(0))
	assert.Equal(t, uint8(0), quantizeHopLatency(-time.Second))
	assert.Equal(t, uint8(255), quantizeHopLatency(1000*time.Hour))
}

func TestUpstreamHopsPushKeepsMostRecent(t *testing.T) {
	var h upstreamHops
	for i := 1; i <= maxUpstreamHops+3; i++ {
		h = h.push(time.Duration(i) * time.Millisecond)
	}
	require.Equal(t, uint8(maxUpstreamHops), h.count)
	assert.Equal(t, quantizeHopLatency(time.Duration(maxUpstreamHops+3)*time.Millisecond), h.latencies[0])
	assert.Equal(t, quantizeHopLatency(4*time.Millisecond), h.latencies[maxUpstreamHops-1])
}

func TestPathwayEncodeDecodeUpstreamHops(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond)
	p := Pathway{hash: 42, pathwayStart: now, edgeStart: now, upstream: upstreamHops{}.push(5 * time.Millisecond).push(400 * time.Millisecond)}

	decoded, _, err := Decode(context.Background(), p.Encode())
	require.NoError(t, err)
	assert.Equal(t, p, decoded)

	withoutHops := Pathway{hash: 42, pathwayStart: now, edgeStart: now}
	assert.Len(t, p.Encode(), len(withoutHops.Encode())+2+2)

	decoded, _, err = Decode(context.Background(), withoutHops.Encode())
	require.NoError(t, err)
	assert.Equal(t, uint8(0), decoded.upstream.count)
}

func TestDecodeIgnoresTruncatedUpstreamHops(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond)
	p := Pathway{hash: 42, pathwayStart: now, edgeStart: now, upstream: upstreamHops{}.push(time.Millisecond).push(time.Millisecond).push(time.Millisecond)}
	data := p.Encode()

	decoded, _, err := Decode(context.Background(), data[:len(data)-1])
	require.NoError(t, err)
	assert.Equal(t, uint8(2), decoded.upstream.count)
}

func sketchMedian(t *testing.T, b []byte) float64 {
	var pb sketchpb.DDSketch
	require.NoError(t, proto.Unmarshal(b, &pb))
	s, err := ddsketch.FromProto(&pb)
	require.NoError(t, err)
	v, err := s.GetValueAtQuantile(0.5)
	require.NoError(t, err)
	return v
}

type pipelineStep struct {
	service string
	at      time.Duration
	tags    []string
}

func runPipeline(t *testing.T, p *Processor, start time.Time, steps []pipelineStep) (Pathway, map[string]StatsPayload) {
	ctx := context.Background()
	var last Pathway
	for _, s := range steps {
		p.timeSource = func() time.Time { return start.Add(s.at) }
		ctx = p.SetCheckpointWithParams(ctx, options.CheckpointParams{ServiceOverride: s.service}, s.tags...)
		last, _ = PathwayFromContext(ctx)
		var err error
		_, ctx, err = Decode(context.Background(), last.Encode())
		require.NoError(t, err)
	}
	p.flushInput()
	return last, p.flush(start.Add(time.Minute))
}

func findPoint(payloads map[string]StatsPayload, service string, hash uint64) (StatsPoint, bool) {
	for _, b := range payloads[service].Stats {
		for _, s := range b.Stats {
			if s.Hash == hash && s.TimestampType == TimestampTypeCurrent {
				return s, true
			}
		}
	}
	return StatsPoint{}, false
}

var conditionalPipeline = []pipelineStep{
	{"producer", 0, []string{"direction:out", "type:kafka", "topic:orders"}},
	{"b", 5 * time.Millisecond, []string{"direction:in", "type:kafka", "topic:orders", "group:b"}},
	{"b", 405 * time.Millisecond, []string{"direction:out", "type:kafka", "topic:large-orders"}},
	{"d", 415 * time.Millisecond, []string{"direction:in", "type:kafka", "topic:large-orders", "group:d"}},
}

func TestUpstreamHopsReportedAtDownstreamCheckpoint(t *testing.T) {
	p := NewProcessor(nil, "env", "service", "v1", &url.URL{Scheme: "http", Host: "agent-address"}, nil, WithUpstreamHops(true))
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	last, payloads := runPipeline(t, p, start, conditionalPipeline)

	point, ok := findPoint(payloads, "d", last.hash)
	require.True(t, ok)
	require.Len(t, point.UpstreamHops, 3)
	expected := []time.Duration{400 * time.Millisecond, 5 * time.Millisecond, 0}
	for i, hop := range point.UpstreamHops {
		assert.Equal(t, uint8(i+1), hop.HopsBack)
		assert.InDelta(t, expected[i].Seconds(), sketchMedian(t, hop.Sketch), expected[i].Seconds()*0.06+1e-6, "hops back %d", hop.HopsBack)
	}

	for _, b := range payloads["d"].Stats {
		for _, s := range b.Stats {
			if s.TimestampType == TimestampTypeOrigin {
				assert.Empty(t, s.UpstreamHops)
			}
		}
	}
}

func TestUpstreamCumulativeReportedAtDownstreamCheckpoint(t *testing.T) {
	p := NewProcessor(nil, "env", "service", "v1", &url.URL{Scheme: "http", Host: "agent-address"}, nil, WithUpstreamHops(true))
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	last, payloads := runPipeline(t, p, start, conditionalPipeline)

	point, ok := findPoint(payloads, "d", last.hash)
	require.True(t, ok)
	require.Len(t, point.UpstreamCumulative, 3)
	expected := []time.Duration{410 * time.Millisecond, 415 * time.Millisecond, 415 * time.Millisecond}
	for i, hop := range point.UpstreamCumulative {
		assert.Equal(t, uint8(i+1), hop.HopsBack)
		assert.InDelta(t, expected[i].Seconds(), sketchMedian(t, hop.Sketch), expected[i].Seconds()*0.06, "hops back %d", hop.HopsBack)
	}

	for _, b := range payloads["d"].Stats {
		for _, s := range b.Stats {
			if s.TimestampType == TimestampTypeOrigin {
				assert.Empty(t, s.UpstreamCumulative)
			}
		}
	}
}

func TestUpstreamHopsDisabled(t *testing.T) {
	p := NewProcessor(nil, "env", "service", "v1", &url.URL{Scheme: "http", Host: "agent-address"}, nil)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	last, payloads := runPipeline(t, p, start, conditionalPipeline)

	assert.Equal(t, uint8(0), last.upstream.count)
	for _, payload := range payloads {
		for _, b := range payload.Stats {
			for _, s := range b.Stats {
				assert.Empty(t, s.UpstreamHops)
				assert.Empty(t, s.UpstreamCumulative)
			}
		}
	}
}

func TestUpstreamHopsPayloadRoundTrip(t *testing.T) {
	p := NewProcessor(nil, "env", "service", "v1", &url.URL{Scheme: "http", Host: "agent-address"}, nil, WithUpstreamHops(true))
	last, payloads := runPipeline(t, p, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), conditionalPipeline)
	want, ok := findPoint(payloads, "d", last.hash)
	require.True(t, ok)

	payload := payloads["d"]
	var buf bytes.Buffer
	require.NoError(t, msgp.Encode(&buf, &payload))
	var decoded StatsPayload
	require.NoError(t, msgp.Decode(&buf, &decoded))

	got, ok := findPoint(map[string]StatsPayload{"d": decoded}, "d", last.hash)
	require.True(t, ok)
	assert.Equal(t, want.UpstreamHops, got.UpstreamHops)
	require.NotEmpty(t, want.UpstreamCumulative)
	assert.Equal(t, want.UpstreamCumulative, got.UpstreamCumulative)
}

func benchmarkSetCheckpointWithParent(b *testing.B, enabled bool) {
	p := NewProcessor(nil, "env", "service", "v1", &url.URL{Scheme: "http", Host: "agent-address"}, nil, WithUpstreamHops(enabled), WithQueueSize(1<<20))
	parent := Pathway{hash: 1, pathwayStart: time.Now(), edgeStart: time.Now()}
	if enabled {
		for range maxUpstreamHops {
			parent.upstream = parent.upstream.push(10 * time.Millisecond)
		}
	}
	header := parent.Encode()
	for b.Loop() {
		_, ctx, _ := Decode(context.Background(), header)
		ctx = p.SetCheckpoint(ctx, "direction:out", "type:kafka", "topic:topic1")
		out, _ := PathwayFromContext(ctx)
		_ = out.Encode()
		if p.in.pop() == nil {
			b.Fatal("point not queued")
		}
	}
}

func BenchmarkSetCheckpointUpstreamHops(b *testing.B) {
	for _, enabled := range []bool{false, true} {
		b.Run(fmt.Sprintf("enabled=%v", enabled), func(b *testing.B) {
			benchmarkSetCheckpointWithParent(b, enabled)
		})
	}
}

func BenchmarkProcessorAddUpstreamHops(b *testing.B) {
	for _, hops := range []int{0, maxUpstreamHops} {
		b.Run(fmt.Sprintf("hops=%d", hops), func(b *testing.B) {
			p := NewProcessor(nil, "env", "service", "v1", &url.URL{Scheme: "http", Host: "agent-address"}, nil)
			var upstream upstreamHops
			for i := range hops {
				upstream = upstream.push(time.Duration(i+1) * time.Millisecond)
			}
			ts := time.Now().UnixNano()
			for b.Loop() {
				p.add(statsPoint{serviceName: "service", edgeTags: []string{"type:kafka"}, hash: 2, parentHash: 1, timestamp: ts, pathwayLatency: int64(time.Second), edgeLatency: int64(time.Millisecond), upstream: upstream})
			}
		})
	}
}
