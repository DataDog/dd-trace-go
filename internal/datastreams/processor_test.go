// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datastreams

import (
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DataDog/dd-trace-go/v2/datastreams/options"
	"github.com/DataDog/dd-trace-go/v2/internal/processtags"
	"github.com/DataDog/dd-trace-go/v2/internal/statsdtest"
	"github.com/DataDog/dd-trace-go/v2/internal/version"

	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/DataDog/sketches-go/ddsketch"
	"github.com/DataDog/sketches-go/ddsketch/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tinylib/msgp/msgp"
	"google.golang.org/protobuf/proto"
)

func buildSketch(values ...float64) []byte {
	sketch := ddsketch.NewDDSketch(sketchMapping, store.DenseStoreConstructor(), store.DenseStoreConstructor())
	for _, v := range values {
		sketch.Add(v)
	}
	bytes, _ := proto.Marshal(sketch.ToProto())
	return bytes
}

func sortedPayloads(payloads map[string]StatsPayload) map[string]StatsPayload {
	for _, payload := range payloads {
		sort.Slice(payload.Stats, func(i, j int) bool {
			return payload.Stats[i].Start < payload.Stats[j].Start
		})
		for _, bucket := range payload.Stats {
			sort.Slice(bucket.Stats, func(i, j int) bool {
				return bucket.Stats[i].Hash < bucket.Stats[j].Hash
			})
			sort.Slice(bucket.Backlogs, func(i, j int) bool {
				return strings.Join(bucket.Backlogs[i].Tags, "") < strings.Join(bucket.Backlogs[j].Tags, "")
			})
		}
	}
	return payloads
}

func TestProcessor(t *testing.T) {
	p := NewProcessor(nil, "env", "service", "v1", &url.URL{Scheme: "http", Host: "agent-address"}, nil)
	tp1 := time.Now().Truncate(bucketDuration)
	tp2 := tp1.Add(time.Minute)

	p.add(statsPoint{
		serviceName:    "service1",
		edgeTags:       []string{"type:edge-1"},
		hash:           2,
		parentHash:     1,
		timestamp:      tp2.UnixNano(),
		pathwayLatency: time.Second.Nanoseconds(),
		edgeLatency:    time.Second.Nanoseconds(),
		payloadSize:    1,
	})
	p.add(statsPoint{
		serviceName:    "service1",
		edgeTags:       []string{"type:edge-1"},
		hash:           2,
		parentHash:     1,
		timestamp:      tp2.UnixNano(),
		pathwayLatency: (5 * time.Second).Nanoseconds(),
		edgeLatency:    (2 * time.Second).Nanoseconds(),
		payloadSize:    2,
	})
	p.add(statsPoint{
		serviceName:    "service1",
		edgeTags:       []string{"type:edge-1"},
		hash:           3,
		parentHash:     1,
		timestamp:      tp2.UnixNano(),
		pathwayLatency: (5 * time.Second).Nanoseconds(),
		edgeLatency:    (2 * time.Second).Nanoseconds(),
		payloadSize:    2,
	})
	p.add(statsPoint{
		serviceName:    "service1",
		edgeTags:       []string{"type:edge-1"},
		hash:           2,
		parentHash:     1,
		timestamp:      tp1.UnixNano(),
		pathwayLatency: (5 * time.Second).Nanoseconds(),
		edgeLatency:    (2 * time.Second).Nanoseconds(),
		payloadSize:    2,
	})
	got := sortedPayloads(p.flush(tp1.Add(bucketDuration)))
	assert.Len(t, got["service1"].Stats, 2)
	assert.Equal(t, map[string]StatsPayload{
		"service1": {
			Env:         "env",
			Service:     "service1",
			Version:     "v1",
			ProcessTags: processtags.GlobalTags().Slice(),
			Stats: []StatsBucket{
				{
					Start:    uint64(tp1.Add(-10 * time.Second).UnixNano()),
					Duration: uint64(bucketDuration.Nanoseconds()),
					Stats: []StatsPoint{{
						EdgeTags:       []string{"type:edge-1"},
						Hash:           2,
						ParentHash:     1,
						PathwayLatency: buildSketch(5),
						EdgeLatency:    buildSketch(2),
						PayloadSize:    buildSketch(2),
						TimestampType:  "origin",
					}},
					Backlogs: []Backlog{},
				},
				{
					Start:    uint64(tp1.UnixNano()),
					Duration: uint64(bucketDuration.Nanoseconds()),
					Stats: []StatsPoint{{
						EdgeTags:       []string{"type:edge-1"},
						Hash:           2,
						ParentHash:     1,
						PathwayLatency: buildSketch(5),
						EdgeLatency:    buildSketch(2),
						PayloadSize:    buildSketch(2),
						TimestampType:  "current",
					}},
					Backlogs: []Backlog{},
				},
			},
			TracerVersion: version.Tag,
			Lang:          "go",
			ProductMask:   productAPM | productDSM,
		}}, got)

	got = sortedPayloads(p.flush(tp2.Add(bucketDuration)))
	assert.Equal(t, map[string]StatsPayload{
		"service1": {
			Env:         "env",
			Service:     "service1",
			Version:     "v1",
			ProcessTags: processtags.GlobalTags().Slice(),
			Stats: []StatsBucket{
				{
					Start:    uint64(tp2.Add(-time.Second * 10).UnixNano()),
					Duration: uint64(bucketDuration.Nanoseconds()),
					Stats: []StatsPoint{
						{
							EdgeTags:       []string{"type:edge-1"},
							Hash:           2,
							ParentHash:     1,
							PathwayLatency: buildSketch(1, 5),
							EdgeLatency:    buildSketch(1, 2),
							PayloadSize:    buildSketch(1, 2),
							TimestampType:  "origin",
						},
						{
							EdgeTags:       []string{"type:edge-1"},
							Hash:           3,
							ParentHash:     1,
							PathwayLatency: buildSketch(5),
							EdgeLatency:    buildSketch(2),
							PayloadSize:    buildSketch(2),
							TimestampType:  "origin",
						},
					},
					Backlogs: []Backlog{},
				},
				{
					Start:    uint64(tp2.UnixNano()),
					Duration: uint64(bucketDuration.Nanoseconds()),
					Stats: []StatsPoint{
						{
							EdgeTags:       []string{"type:edge-1"},
							Hash:           2,
							ParentHash:     1,
							PathwayLatency: buildSketch(1, 5),
							EdgeLatency:    buildSketch(1, 2),
							PayloadSize:    buildSketch(1, 2),
							TimestampType:  "current",
						},
						{
							EdgeTags:       []string{"type:edge-1"},
							Hash:           3,
							ParentHash:     1,
							PathwayLatency: buildSketch(5),
							EdgeLatency:    buildSketch(2),
							PayloadSize:    buildSketch(2),
							TimestampType:  "current",
						},
					},
					Backlogs: []Backlog{},
				},
			},
			TracerVersion: version.Tag,
			Lang:          "go",
			ProductMask:   productAPM | productDSM,
		}}, got)

	t.Run("test_service_name_override", func(t *testing.T) {
		p := NewProcessor(nil, "env", "service", "v1", &url.URL{Scheme: "http", Host: "agent-address"}, nil)
		// Use a fixed time so the test is deterministic regardless of wall-clock speed.
		tp := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).Truncate(bucketDuration)
		p.timeSource = func() time.Time { return tp }
		p.add(statsPoint{
			serviceName:    "service1",
			edgeTags:       []string{"type:edge-1"},
			hash:           2,
			parentHash:     1,
			timestamp:      tp.UnixNano(),
			pathwayLatency: time.Second.Nanoseconds(),
			edgeLatency:    time.Second.Nanoseconds(),
			payloadSize:    1,
		})
		p.add(statsPoint{
			serviceName:    "service2",
			edgeTags:       []string{"type:edge-1"},
			hash:           2,
			parentHash:     1,
			timestamp:      tp.UnixNano(),
			pathwayLatency: (5 * time.Second).Nanoseconds(),
			edgeLatency:    (2 * time.Second).Nanoseconds(),
			payloadSize:    2,
		})
		got := sortedPayloads(p.flush(tp.Add(bucketDuration)))
		assert.Equal(t, map[string]StatsPayload{
			"service1": {
				Env:         "env",
				Service:     "service1",
				Version:     "v1",
				ProcessTags: processtags.GlobalTags().Slice(),
				Stats: []StatsBucket{
					{
						Start:    uint64(tp.Add(-10 * time.Second).UnixNano()),
						Duration: uint64(bucketDuration.Nanoseconds()),
						Stats: []StatsPoint{{
							EdgeTags:       []string{"type:edge-1"},
							Hash:           2,
							ParentHash:     1,
							PathwayLatency: buildSketch(1),
							EdgeLatency:    buildSketch(1),
							PayloadSize:    buildSketch(1),
							TimestampType:  "origin",
						}},
						Backlogs: []Backlog{},
					},
					{
						Start:    uint64(tp.UnixNano()),
						Duration: uint64(bucketDuration.Nanoseconds()),
						Stats: []StatsPoint{{
							EdgeTags:       []string{"type:edge-1"},
							Hash:           2,
							ParentHash:     1,
							PathwayLatency: buildSketch(1),
							EdgeLatency:    buildSketch(1),
							PayloadSize:    buildSketch(1),
							TimestampType:  "current",
						}},
						Backlogs: []Backlog{},
					},
				},
				TracerVersion: version.Tag,
				Lang:          "go",
				ProductMask:   productAPM | productDSM,
			},
			"service2": {
				Env:         "env",
				Service:     "service2",
				Version:     "v1",
				ProcessTags: processtags.GlobalTags().Slice(),
				Stats: []StatsBucket{
					{
						Start:    uint64(tp.Add(-10 * time.Second).UnixNano()),
						Duration: uint64(bucketDuration.Nanoseconds()),
						Stats: []StatsPoint{{
							EdgeTags:       []string{"type:edge-1"},
							Hash:           2,
							ParentHash:     1,
							PathwayLatency: buildSketch(5),
							EdgeLatency:    buildSketch(2),
							PayloadSize:    buildSketch(2),
							TimestampType:  "origin",
						}},
						Backlogs: []Backlog{},
					},
					{
						Start:    uint64(tp.UnixNano()),
						Duration: uint64(bucketDuration.Nanoseconds()),
						Stats: []StatsPoint{{
							EdgeTags:       []string{"type:edge-1"},
							Hash:           2,
							ParentHash:     1,
							PathwayLatency: buildSketch(5),
							EdgeLatency:    buildSketch(2),
							PayloadSize:    buildSketch(2),
							TimestampType:  "current",
						}},
						Backlogs: []Backlog{},
					},
				},
				TracerVersion: version.Tag,
				Lang:          "go",
				ProductMask:   productAPM | productDSM,
			},
		}, got)
	})

}

func TestSetCheckpoint(t *testing.T) {
	processor := Processor{
		hashCache:  newHashCache(),
		stopped:    1,
		in:         newFastQueue(defaultQueueSize),
		service:    "service-1",
		env:        "env",
		timeSource: time.Now,
	}
	processTags := processtags.GlobalTags().Slice()
	hash1 := pathwayHash(nodeHash("service-1", "env", []string{"direction:in", "type:kafka"}, processTags, ""), 0)
	hash2 := pathwayHash(nodeHash("service-1", "env", []string{"direction:out", "type:kafka"}, processTags, ""), hash1)

	ctx := processor.SetCheckpoint(context.Background(), "direction:in", "type:kafka")
	pathway, _ := PathwayFromContext(processor.SetCheckpoint(ctx, "direction:out", "type:kafka"))

	statsPt1 := processor.in.pop().point
	statsPt2 := processor.in.pop().point

	assert.Equal(t, []string{"direction:in", "type:kafka"}, statsPt1.edgeTags)
	assert.Equal(t, hash1, statsPt1.hash)
	assert.Equal(t, uint64(0), statsPt1.parentHash)

	assert.Equal(t, []string{"direction:out", "type:kafka"}, statsPt2.edgeTags)
	assert.Equal(t, hash2, statsPt2.hash)
	assert.Equal(t, hash1, statsPt2.parentHash)

	assert.Equal(t, statsPt2.hash, pathway.GetHash())
}

func TestSetCheckpointSameDirection(t *testing.T) {
	start := time.Now()
	newProcessor := func() (*Processor, func(time.Duration)) {
		now := start
		p := &Processor{
			hashCache:  newHashCache(),
			stopped:    1,
			in:         newFastQueue(defaultQueueSize),
			service:    "service-1",
			env:        "env",
			timeSource: func() time.Time { return now },
		}
		return p, func(d time.Duration) { now = now.Add(d) }
	}
	consume := []string{"direction:in", "topic:in", "type:kafka"}
	produceA := []string{"direction:out", "topic:a", "type:kafka"}
	produceB := []string{"direction:out", "topic:b", "type:kafka"}

	t.Run("two produces in a row share the parent", func(t *testing.T) {
		p, advance := newProcessor()
		consumed := p.SetCheckpoint(context.Background(), consume...)
		advance(time.Second)
		afterA := p.SetCheckpoint(consumed, produceA...)
		advance(time.Second)
		afterB := p.SetCheckpoint(afterA, produceB...)
		ptConsume, ptA, ptB := p.in.pop().point, p.in.pop().point, p.in.pop().point

		assert.Equal(t, ptConsume.hash, ptA.parentHash)
		assert.Equal(t, ptConsume.hash, ptB.parentHash)

		// The second produce records what it would have recorded on the consume's context.
		p2, advance2 := newProcessor()
		consumed2 := p2.SetCheckpoint(context.Background(), consume...)
		advance2(2 * time.Second)
		want, _ := PathwayFromContext(p2.SetCheckpoint(consumed2, produceB...))
		p2.in.pop()
		ptWant := p2.in.pop().point
		assert.Equal(t, ptWant, ptB)
		got, _ := PathwayFromContext(afterB)
		assert.Equal(t, want.GetHash(), got.GetHash())
	})

	t.Run("repeats on a context without a pathway stay at the root", func(t *testing.T) {
		for _, edgeTags := range [][]string{consume, produceA} {
			p, advance := newProcessor()
			ctx := context.Background()
			var first statsPoint
			for i := range 5 {
				ctx = p.SetCheckpoint(ctx, edgeTags...)
				pt := p.in.pop().point
				if i == 0 {
					first = pt
				}
				assert.Equal(t, uint64(0), pt.parentHash)
				assert.Equal(t, first.hash, pt.hash)
				assert.Zero(t, pt.pathwayLatency)
				advance(time.Second)
			}
		}
	})

	t.Run("a direction change still chains", func(t *testing.T) {
		p, _ := newProcessor()
		ctx := p.SetCheckpoint(context.Background(), produceA...)
		ctx = p.SetCheckpoint(ctx, consume...)
		ctx = p.SetCheckpoint(ctx, produceA...)
		p.SetCheckpoint(ctx, consume...)
		parent := uint64(0)
		for range 4 {
			pt := p.in.pop().point
			assert.Equal(t, parent, pt.parentHash)
			assert.NotEqual(t, parent, pt.hash)
			parent = pt.hash
		}
	})

	t.Run("a run of produces after a consume collapses onto the consume", func(t *testing.T) {
		p, _ := newProcessor()
		ctx := p.SetCheckpoint(context.Background(), consume...)
		for range 3 {
			ctx = p.SetCheckpoint(ctx, produceA...)
		}
		ctx = p.SetCheckpoint(ctx, consume...)
		p.SetCheckpoint(ctx, produceB...)
		pts := make([]statsPoint, 6)
		for i := range pts {
			pts[i] = p.in.pop().point
		}
		for _, pt := range pts[1:4] {
			assert.Equal(t, pts[0].hash, pt.parentHash)
			assert.Equal(t, pts[1].hash, pt.hash)
		}
		assert.Equal(t, pts[3].hash, pts[4].parentHash, "the next consume chains onto the produce")
		assert.Equal(t, pts[4].hash, pts[5].parentHash)
	})

	t.Run("checkpoints without a direction still chain", func(t *testing.T) {
		p, _ := newProcessor()
		ctx := p.SetCheckpoint(context.Background(), "topic:a")
		p.SetCheckpoint(ctx, "topic:a")
		pt1, pt2 := p.in.pop().point, p.in.pop().point
		assert.Equal(t, pt1.hash, pt2.parentHash)
	})

	t.Run("a decoded pathway has no direction", func(t *testing.T) {
		p, _ := newProcessor()
		produced, _ := PathwayFromContext(p.SetCheckpoint(context.Background(), produceA...))
		_, ctx, err := DecodeBase64(context.Background(), produced.EncodeBase64())
		require.NoError(t, err)
		p.SetCheckpoint(ctx, produceB...)
		p.in.pop()
		assert.Equal(t, produced.GetHash(), p.in.pop().point.parentHash)
	})
}

func TestSetCheckpointDoesNotMutateEdgeTags(t *testing.T) {
	newTestProcessor := func() *Processor {
		return &Processor{
			hashCache:  newHashCache(),
			stopped:    1,
			in:         newFastQueue(defaultQueueSize),
			service:    "service-1",
			env:        "env",
			timeSource: time.Now,
		}
	}
	unsorted := func() []string { return []string{"type:kafka", "topic:t", "direction:out"} }

	t.Run("caller slice keeps its order", func(t *testing.T) {
		edgeTags := unsorted()
		pathway, _ := PathwayFromContext(newTestProcessor().SetCheckpoint(context.Background(), edgeTags...))
		assert.Equal(t, unsorted(), edgeTags)

		sorted := unsorted()
		sort.Strings(sorted)
		want, _ := PathwayFromContext(newTestProcessor().SetCheckpoint(context.Background(), sorted...))
		assert.Equal(t, want.GetHash(), pathway.GetHash(), "hash must not depend on edge-tag order")
	})

	t.Run("shared slice across goroutines", func(t *testing.T) {
		// Run with -race: each goroutine misses its own cache, so every call reaches nodeHash with the same slice.
		edgeTags := unsorted()
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				newTestProcessor().SetCheckpoint(context.Background(), edgeTags...)
			})
		}
		wg.Wait()
		assert.Equal(t, unsorted(), edgeTags)
	})
}

func TestSetCheckpointServiceOverride(t *testing.T) {
	edgeTags := []string{"direction:in", "topic:topic1", "type:kafka"}
	checkpoint := func(p *Processor, service string) (statsPoint, uint64) {
		pathway, _ := PathwayFromContext(p.SetCheckpointWithParams(context.Background(), options.CheckpointParams{ServiceOverride: service}, edgeTags...))
		return p.in.pop().point, pathway.GetHash()
	}
	newProcessor := func() *Processor {
		return &Processor{
			hashCache:  newHashCache(),
			stopped:    1,
			in:         newFastQueue(defaultQueueSize),
			service:    "service-1",
			env:        "env",
			timeSource: time.Now,
		}
	}
	processTags := processtags.GlobalTags().Slice()
	containerTagsHash := processtags.ContainerTagsHash()
	defaultHash := pathwayHash(nodeHash("service-1", "env", edgeTags, processTags, containerTagsHash), 0)
	overrideHash := pathwayHash(nodeHash("service-2", "env", edgeTags, processTags, containerTagsHash), 0)
	require.NotEqual(t, defaultHash, overrideHash)

	for _, order := range [][]string{{"", "service-2"}, {"service-2", ""}} {
		t.Run(fmt.Sprintf("%q then %q", order[0], order[1]), func(t *testing.T) {
			p := newProcessor()
			for _, override := range order {
				wantService, wantHash := "service-1", defaultHash
				if override != "" {
					wantService, wantHash = override, overrideHash
				}
				pt, propagated := checkpoint(p, override)
				assert.Equal(t, wantService, pt.serviceName)
				assert.Equal(t, wantHash, pt.hash, "stats point hash for service %s", wantService)
				assert.Equal(t, wantHash, propagated, "propagated pathway hash for service %s", wantService)
			}
		})
	}
}

func TestSetCheckpointProcessTags(t *testing.T) {
	processtags.Reload()
	pTags := processtags.GlobalTags().Slice()
	require.NotEmpty(t, pTags)

	processor := Processor{
		hashCache:  newHashCache(),
		stopped:    1,
		in:         newFastQueue(defaultQueueSize),
		service:    "service-1",
		env:        "env",
		timeSource: time.Now,
	}
	hash1 := pathwayHash(nodeHash("service-1", "env", []string{"direction:in", "type:kafka"}, pTags, ""), 0)
	hash2 := pathwayHash(nodeHash("service-1", "env", []string{"direction:out", "type:kafka"}, pTags, ""), hash1)

	ctx := processor.SetCheckpoint(context.Background(), "direction:in", "type:kafka")
	pathway, _ := PathwayFromContext(processor.SetCheckpoint(ctx, "direction:out", "type:kafka"))

	statsPt1 := processor.in.pop().point
	statsPt2 := processor.in.pop().point

	assert.Equal(t, []string{"direction:in", "type:kafka"}, statsPt1.edgeTags)
	assert.Equal(t, hash1, statsPt1.hash)
	assert.Equal(t, uint64(0), statsPt1.parentHash)

	assert.Equal(t, []string{"direction:out", "type:kafka"}, statsPt2.edgeTags)
	assert.Equal(t, hash2, statsPt2.hash)
	assert.Equal(t, hash1, statsPt2.parentHash)

	assert.Equal(t, statsPt2.hash, pathway.GetHash())
}

func TestSetCheckpointContainerTagsHash(t *testing.T) {
	t.Cleanup(func() {
		processtags.SetContainerTagsHash("")
		processtags.Reload()
	})
	processtags.Reload()
	processtags.SetContainerTagsHash("container-tags-hash")
	pTags := processtags.GlobalTags().Slice()
	require.NotEmpty(t, pTags)

	processor := Processor{
		hashCache:  newHashCache(),
		stopped:    1,
		in:         newFastQueue(defaultQueueSize),
		service:    "service-1",
		env:        "env",
		timeSource: time.Now,
	}
	hash1 := pathwayHash(nodeHash("service-1", "env", []string{"direction:in", "type:kafka"}, pTags, "container-tags-hash"), 0)
	hash2 := pathwayHash(nodeHash("service-1", "env", []string{"direction:out", "type:kafka"}, pTags, "container-tags-hash"), hash1)

	ctx := processor.SetCheckpoint(context.Background(), "direction:in", "type:kafka")
	pathway, _ := PathwayFromContext(processor.SetCheckpoint(ctx, "direction:out", "type:kafka"))

	statsPt1 := processor.in.pop().point
	statsPt2 := processor.in.pop().point

	assert.Equal(t, hash1, statsPt1.hash)
	assert.Equal(t, uint64(0), statsPt1.parentHash)
	assert.Equal(t, hash2, statsPt2.hash)
	assert.Equal(t, hash1, statsPt2.parentHash)
	assert.Equal(t, statsPt2.hash, pathway.GetHash())
}

func TestSetCheckpointContainerTagsHashRequiresProcessTags(t *testing.T) {
	t.Cleanup(func() {
		processtags.SetContainerTagsHash("")
		processtags.Reload()
	})
	t.Setenv("DD_EXPERIMENTAL_PROPAGATE_PROCESS_TAGS_ENABLED", "false")
	processtags.Reload()
	processtags.SetContainerTagsHash("container-tags-hash")

	processor := Processor{
		hashCache:  newHashCache(),
		stopped:    1,
		in:         newFastQueue(defaultQueueSize),
		service:    "service-1",
		env:        "env",
		timeSource: time.Now,
	}
	expectedHash := pathwayHash(nodeHash("service-1", "env", []string{"direction:in", "type:kafka"}, nil, ""), 0)

	pathway, _ := PathwayFromContext(processor.SetCheckpoint(context.Background(), "direction:in", "type:kafka"))
	statsPt := processor.in.pop().point

	assert.Equal(t, expectedHash, statsPt.hash)
	assert.Equal(t, expectedHash, pathway.GetHash())
}

func TestKafkaLag(t *testing.T) {
	p := NewProcessor(nil, "env", "service", "v1", &url.URL{Scheme: "http", Host: "agent-address"}, nil)
	tp1 := time.Now()
	p.addKafkaOffset(kafkaOffset{offset: 1, topic: "topic1", partition: 1, group: "group1", offsetType: commitOffset})
	p.addKafkaOffset(kafkaOffset{offset: 10, topic: "topic2", partition: 1, group: "group1", offsetType: commitOffset})
	p.addKafkaOffset(kafkaOffset{offset: 5, topic: "topic1", partition: 1, offsetType: produceOffset})
	p.addKafkaOffset(kafkaOffset{offset: 15, topic: "topic1", partition: 1, offsetType: produceOffset})
	payloads := sortedPayloads(p.flush(tp1.Add(bucketDuration * 2)))
	expectedBacklogs := []Backlog{
		{
			Tags:  []string{"consumer_group:group1", "partition:1", "topic:topic1", "type:kafka_commit"},
			Value: 1,
		},
		{
			Tags:  []string{"consumer_group:group1", "partition:1", "topic:topic2", "type:kafka_commit"},
			Value: 10,
		},
		{
			Tags:  []string{"partition:1", "topic:topic1", "type:kafka_produce"},
			Value: 15,
		},
	}
	assert.Equal(t, expectedBacklogs, payloads["service"].Stats[0].Backlogs)
}

func TestKafkaLagWithCluster(t *testing.T) {
	p := NewProcessor(nil, "env", "service", "v1", &url.URL{Scheme: "http", Host: "agent-address"}, nil)
	tp1 := time.Now()
	p.addKafkaOffset(kafkaOffset{offset: 1, topic: "topic1", partition: 1, group: "group1", offsetType: commitOffset, cluster: "cluster-1"})
	p.addKafkaOffset(kafkaOffset{offset: 10, topic: "topic2", partition: 1, group: "group1", offsetType: commitOffset, cluster: "cluster-1"})
	p.addKafkaOffset(kafkaOffset{offset: 5, topic: "topic1", partition: 1, offsetType: produceOffset, cluster: "cluster-1"})
	p.addKafkaOffset(kafkaOffset{offset: 15, topic: "topic1", partition: 1, offsetType: produceOffset, cluster: "cluster-1"})
	p.addKafkaOffset(kafkaOffset{offset: 20, topic: "topic1", partition: 1, offsetType: highWatermarkOffset, cluster: "cluster-1"})
	payloads := sortedPayloads(p.flush(tp1.Add(bucketDuration * 2)))
	expectedBacklogs := []Backlog{
		{
			Tags:  []string{"consumer_group:group1", "partition:1", "topic:topic1", "type:kafka_commit", "kafka_cluster_id:cluster-1"},
			Value: 1,
		},
		{
			Tags:  []string{"consumer_group:group1", "partition:1", "topic:topic2", "type:kafka_commit", "kafka_cluster_id:cluster-1"},
			Value: 10,
		},
		{
			Tags:  []string{"partition:1", "topic:topic1", "type:kafka_high_watermark", "kafka_cluster_id:cluster-1"},
			Value: 20,
		},
		{
			Tags:  []string{"partition:1", "topic:topic1", "type:kafka_produce", "kafka_cluster_id:cluster-1"},
			Value: 15,
		},
	}
	assert.Equal(t, expectedBacklogs, payloads["service"].Stats[0].Backlogs)
}

type noOpTransport struct{}

// RoundTrip does nothing and returns a dummy response.
func (t *noOpTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// You can customize the dummy response if needed.
	return &http.Response{
		StatusCode:    200,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Request:       req,
		ContentLength: -1,
		Body:          http.NoBody,
	}, nil
}

// blockingTransport blocks every RoundTrip until release is closed, so tests
// can observe the reader goroutine while it's stalled sending to the agent.
type blockingTransport struct {
	release chan struct{}
}

func (t *blockingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	<-t.release
	return &http.Response{
		StatusCode:    200,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Request:       req,
		ContentLength: -1,
		Body:          http.NoBody,
	}, nil
}

func TestRecordDropAttribution(t *testing.T) {
	p := NewProcessor(&statsd.NoOpClientDirect{}, "env", "service", "v1", &url.URL{Scheme: "http", Host: "agent-address"}, nil)

	p.readerState.Store(int32(readerStalledOnAgent))
	p.recordDrop()
	assert.Equal(t, int64(1), p.stats.dropped.Load())
	assert.Equal(t, int64(1), p.stats.droppedAgentStall.Load())
	assert.Equal(t, int64(0), p.stats.droppedPollStall.Load())

	p.readerState.Store(int32(readerStalledOnEmptyQueue))
	p.recordDrop()
	assert.Equal(t, int64(2), p.stats.dropped.Load())
	assert.Equal(t, int64(1), p.stats.droppedAgentStall.Load())
	assert.Equal(t, int64(1), p.stats.droppedPollStall.Load())

	p.readerState.Store(int32(readerProcessing))
	p.recordDrop()
	assert.Equal(t, int64(3), p.stats.dropped.Load())
	assert.Equal(t, int64(1), p.stats.droppedAgentStall.Load())
	assert.Equal(t, int64(1), p.stats.droppedPollStall.Load())
}

func TestRunMarksReaderStalledOnEmptyQueue(t *testing.T) {
	p := NewProcessor(&statsd.NoOpClientDirect{}, "env", "service", "v1", &url.URL{Scheme: "http", Host: "agent-address"}, nil)
	p.stop = make(chan struct{})
	tick := make(chan time.Time)
	done := make(chan struct{})
	go func() {
		p.run(tick)
		close(done)
	}()

	assert.Eventually(t, func() bool {
		return readerState(p.readerState.Load()) == readerStalledOnEmptyQueue
	}, time.Second, time.Millisecond)

	close(p.stop)
	<-done
}

func TestRunMarksReaderStalledOnAgentCall(t *testing.T) {
	release := make(chan struct{})
	client := &http.Client{Transport: &blockingTransport{release: release}}
	p := NewProcessor(&statsd.NoOpClientDirect{}, "env", "service", "v1", &url.URL{Scheme: "http", Host: "agent-address"}, client)
	// Seed a bucket old enough to be flushed as soon as the tick fires.
	tp := time.Now().Truncate(bucketDuration).Add(-2 * bucketDuration)
	p.add(statsPoint{serviceName: "service1", hash: 1, timestamp: tp.UnixNano()})

	p.stop = make(chan struct{})
	tick := make(chan time.Time, 1)
	done := make(chan struct{})
	go func() {
		p.run(tick)
		close(done)
	}()
	tick <- time.Now()

	assert.Eventually(t, func() bool {
		return readerState(p.readerState.Load()) == readerStalledOnAgent
	}, time.Second, time.Millisecond)

	close(release)
	close(p.stop)
	<-done
}

func TestReportStatsEmitsDropStallMetrics(t *testing.T) {
	statsdClient := &statsdtest.TestStatsdClient{}
	p := NewProcessor(statsdClient, "env", "service", "v1", &url.URL{Scheme: "http", Host: "agent-address"}, nil)
	p.stop = make(chan struct{})
	p.stats.dropped.Store(3)
	p.stats.droppedAgentStall.Store(2)
	p.stats.droppedPollStall.Store(1)

	tick := make(chan time.Time, 1)
	done := make(chan struct{})
	go func() {
		p.reportStats(tick)
		close(done)
	}()
	tick <- time.Now()

	require.NoError(t, statsdClient.Wait(assert.New(t), 7, time.Second))
	close(p.stop)
	<-done

	counts := statsdClient.Counts()
	assert.Equal(t, int64(3), counts["datadog.datastreams.processor.dropped_payloads"])
	assert.Equal(t, int64(2), counts["datadog.datastreams.processor.dropped_payloads_agent_stall"])
	assert.Equal(t, int64(1), counts["datadog.datastreams.processor.dropped_payloads_poll_stall"])
}

// blockingCaptureTransport decodes every pipeline_stats payload it receives.
// The first request blocks until release is closed, which holds the run
// goroutine inside sendToAgent so the test controls exactly what is still
// queued when Stop is called.
type blockingCaptureTransport struct {
	entered   chan struct{}
	release   chan struct{}
	firstOnce sync.Once

	mu       sync.Mutex
	payloads []StatsPayload
}

func (t *blockingCaptureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	gz, err := gzip.NewReader(req.Body)
	if err != nil {
		return nil, err
	}
	var payload StatsPayload
	if err := msgp.Decode(gz, &payload); err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.payloads = append(t.payloads, payload)
	t.mu.Unlock()

	t.firstOnce.Do(func() {
		close(t.entered)
		<-t.release
	})
	return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
}

func TestStopSendsQueuedPoints(t *testing.T) {
	ft := &blockingCaptureTransport{entered: make(chan struct{}), release: make(chan struct{})}
	p := NewProcessor(&statsd.NoOpClientDirect{}, "env", "service", "v1", &url.URL{Scheme: "http", Host: "agent-address"}, &http.Client{Transport: ft})
	p.Start()

	// Park the run goroutine in a slow agent request.
	p.SetCheckpoint(context.Background(), "type:kafka", "topic:warmup")
	flushDone := make(chan struct{})
	go func() {
		p.Flush()
		close(flushDone)
	}()
	select {
	case <-ft.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("run goroutine never reached the agent")
	}

	// These are pushed while the reader is busy, so they are still in the
	// queue when Stop is called.
	const n = 50
	for i := range n {
		p.SetCheckpoint(context.Background(), "type:kafka", fmt.Sprintf("topic:queued-%d", i))
		p.TrackKafkaCommitOffset("group", "queued", int32(i), int64(1000+i))
	}

	stopDone := make(chan struct{})
	go func() {
		p.Stop()
		close(stopDone)
	}()
	require.Eventually(t, func() bool {
		select {
		case <-p.stop:
			return true
		default:
			return false
		}
	}, 5*time.Second, time.Millisecond)

	close(ft.release)
	<-flushDone
	select {
	case <-stopDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return")
	}

	ft.mu.Lock()
	defer ft.mu.Unlock()
	edgeTags := map[string]bool{}
	backlogs := map[string]bool{}
	for _, payload := range ft.payloads {
		for _, bucket := range payload.Stats {
			for _, s := range bucket.Stats {
				for _, tag := range s.EdgeTags {
					edgeTags[tag] = true
				}
			}
			for _, b := range bucket.Backlogs {
				backlogs[strings.Join(b.Tags, ",")] = true
			}
		}
	}
	var missingCheckpoints, missingOffsets int
	for i := range n {
		if !edgeTags[fmt.Sprintf("topic:queued-%d", i)] {
			missingCheckpoints++
		}
		if !backlogs[fmt.Sprintf("consumer_group:group,partition:%d,topic:queued,type:kafka_commit", i)] {
			missingOffsets++
		}
	}
	assert.Zero(t, missingCheckpoints, "checkpoints queued before Stop were not sent (%d of %d missing)", missingCheckpoints, n)
	assert.Zero(t, missingOffsets, "kafka commit offsets queued before Stop were not sent (%d of %d missing)", missingOffsets, n)
}

func BenchmarkSetCheckpoint(b *testing.B) {
	client := &http.Client{
		Transport: &noOpTransport{},
	}
	p := NewProcessor(&statsd.NoOpClientDirect{}, "env", "service", "v1", &url.URL{Scheme: "http", Host: "agent-address"}, client)
	p.Start()
	for b.Loop() {
		p.SetCheckpointWithParams(context.Background(), options.CheckpointParams{PayloadSize: 1000}, "type:edge-1", "direction:in", "type:kafka", "topic:topic1", "group:group1")
	}
	p.Stop()
}

func BenchmarkSetCheckpointProcessTags(b *testing.B) {
	processtags.Reload()

	client := &http.Client{
		Transport: &noOpTransport{},
	}
	p := NewProcessor(&statsd.NoOpClientDirect{}, "env", "service", "v1", &url.URL{Scheme: "http", Host: "agent-address"}, client)
	p.Start()
	for b.Loop() {
		p.SetCheckpointWithParams(context.Background(), options.CheckpointParams{PayloadSize: 1000}, "type:edge-1", "direction:in", "type:kafka", "topic:topic1", "group:group1")
	}
	p.Stop()
}

// latencyTransport answers after a fixed delay, standing in for an agent that
// is slow to accept pipeline stats.
type latencyTransport struct {
	noOpTransport
	latency time.Duration
}

func (t *latencyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	time.Sleep(t.latency)
	return t.noOpTransport.RoundTrip(req)
}

// droppedCounter accumulates the dropped_payloads counts that reportStats
// swaps out of the processor every 10s, so a benchmark that runs longer than
// one reporting interval doesn't lose them.
type droppedCounter struct {
	statsd.NoOpClientDirect
	dropped atomic.Int64
}

func (c *droppedCounter) Count(name string, value int64, _ []string, _ float64) error {
	if name == "datadog.datastreams.processor.dropped_payloads" {
		c.dropped.Add(value)
	}
	return nil
}

const (
	// benchFlushInterval compresses the production flush cadence
	// (bucketDuration, 10s) so a sub-second benchmark still observes several
	// agent calls. It is held constant across sub-benchmarks so that agent
	// latency is the only variable.
	benchFlushInterval = 20 * time.Millisecond

	// benchPacedRate is the checkpoint rate, in calls per second, of the
	// "paced" sub-benchmarks. It has to sit comfortably below what the single
	// run goroutine can consume, so that drops are attributable to the agent
	// stall rather than to a permanently overflowing queue. At this rate the
	// queue (defaultQueueSize, 10000) holds roughly 50ms worth of checkpoints,
	// so loss is expected to begin somewhere between the 10ms and 100ms cases.
	benchPacedRate = 200_000

	// benchPacingBatch is how many checkpoints are pushed between pacing
	// sleeps. At benchPacedRate it corresponds to ~1.3ms, which is around the
	// floor of what time.Sleep can resolve.
	benchPacingBatch = 256
)

// BenchmarkSetCheckpointSlowAgent measures checkpoint loss when the agent is
// slow to respond. (*Processor).run pops the input queue and calls sendToAgent
// from the same goroutine, so an in-flight agent request stops queue
// consumption entirely, while fastQueue.push never blocks its caller and
// silently overwrites unread slots once it wraps. The cost therefore shows up
// as dropped checkpoints, not as a slower SetCheckpointWithParams: drops/op is
// the metric of interest here and ns/op is not meaningful (in the paced cases
// it mostly measures the pacing sleep).
//
// The "paced" cases push below the consumer's capacity, isolating the loss
// caused by the agent stall. The "saturated" cases push as fast as the
// caller can, which overruns the queue at every latency including zero, and
// so measures the consumer's own throughput ceiling rather than the stall.
func BenchmarkSetCheckpointSlowAgent(b *testing.B) {
	latencies := []time.Duration{0, time.Millisecond, 10 * time.Millisecond, 100 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond}
	for _, mode := range []struct {
		name string
		rate float64 // pushes per second; 0 means push as fast as possible
	}{
		{"paced", benchPacedRate},
		{"saturated", 0},
	} {
		for _, latency := range latencies {
			b.Run(mode.name+"/"+latency.String(), func(b *testing.B) {
				stats := &droppedCounter{}
				client := &http.Client{Transport: &latencyTransport{latency: latency}}
				p := NewProcessor(stats, "env", "service", "v1", &url.URL{Scheme: "http", Host: "agent-address"}, client)
				p.Start()

				// Flush from a dedicated goroutine: in production nothing
				// blocks the caller of SetCheckpoint, the run goroutine merely
				// stops popping while the agent call is in flight. Calling
				// p.Flush from the measured loop would serialize the two and
				// model the wrong thing.
				stopFlushing := make(chan struct{})
				flusherDone := make(chan struct{})
				var flushes atomic.Int64
				go func() {
					defer close(flusherDone)
					tick := time.NewTicker(benchFlushInterval)
					defer tick.Stop()
					for {
						select {
						case <-stopFlushing:
							return
						case <-tick.C:
							p.Flush()
							flushes.Add(1)
						}
					}
				}()

				var pushed int64
				start := time.Now()
				for b.Loop() {
					p.SetCheckpointWithParams(context.Background(), options.CheckpointParams{PayloadSize: 1000}, "type:edge-1", "direction:in", "type:kafka", "topic:topic1", "group:group1")
					pushed++
					if mode.rate > 0 && pushed%benchPacingBatch == 0 {
						due := time.Duration(float64(pushed) / mode.rate * float64(time.Second))
						if ahead := due - time.Since(start); ahead > 0 {
							time.Sleep(ahead)
						}
					}
				}

				elapsed := time.Since(start)

				close(stopFlushing)
				<-flusherDone
				p.Stop()

				dropped := stats.dropped.Load() + p.stats.dropped.Load()
				b.ReportMetric(float64(dropped)/float64(pushed), "drops/op")
				b.ReportMetric(100*float64(dropped)/float64(pushed), "%drops")
				b.ReportMetric(float64(pushed)/elapsed.Seconds(), "pushes/s")
				b.ReportMetric(float64(flushes.Load()), "flushes")
			})
		}
	}
}

// benchSustainedRates are offered rates the processor's single consumer can
// keep up with. That is the regime BenchmarkSetCheckpointSlowAgent cannot
// show: its saturated cases pin the queue full, which leaves the consumer
// reading the slot the producer is overwriting, and cost there is dominated
// by the cache line those two fight over rather than by the work a checkpoint
// actually does.
var benchSustainedRates = []float64{50_000, 200_000, 1_000_000}

// BenchmarkSetCheckpointSustained reports what one checkpoint costs at a rate
// the processor keeps up with.
//
// Read ns/push, not ns/op: the benchmark timer spans the pacing sleeps too,
// while ns/push is accumulated only across batches of calls. drops/op is the
// control -- it has to stay at zero, otherwise the offered rate outran the
// consumer and the case is measuring saturation after all.
func BenchmarkSetCheckpointSustained(b *testing.B) {
	for _, rate := range benchSustainedRates {
		for _, producers := range []int{1, 8, 64} {
			name := strconv.Itoa(int(rate)/1000) + "k/s/" + strconv.Itoa(producers) + "-producers"
			b.Run(name, func(b *testing.B) {
				stats := &droppedCounter{}
				client := &http.Client{Transport: &noOpTransport{}}
				p := NewProcessor(stats, "env", "service", "v1", &url.URL{Scheme: "http", Host: "agent-address"}, client)
				p.Start()

				var pushNanos, pushed atomic.Int64
				perProducer := rate / float64(producers)
				// Pace in roughly 1ms units whatever the producer count: with
				// a fixed batch, a producer's share of a low rate turns into a
				// sleep of hundreds of milliseconds, and what the timer then
				// samples is mostly cold caches rather than the call.
				batchSize := int64(perProducer / 1000)
				batchSize = max(1, min(int64(benchPacingBatch), batchSize))
				var wg sync.WaitGroup
				start := time.Now()
				for w := range producers {
					// b.N is split across producers rather than using
					// b.Loop, which a single goroutine has to own.
					iters := int64(b.N / producers)
					if w < b.N%producers {
						iters++
					}
					wg.Go(func() {
						start := time.Now()
						var done int64
						var timed time.Duration
						for done < iters {
							batch := min(batchSize, iters-done)
							t0 := time.Now()
							for range batch {
								p.SetCheckpointWithParams(context.Background(), options.CheckpointParams{PayloadSize: 1000}, "type:edge-1", "direction:in", "type:kafka", "topic:topic1", "group:group1")
							}
							timed += time.Since(t0)
							done += batch
							due := time.Duration(float64(done) / perProducer * float64(time.Second))
							if ahead := due - time.Since(start); ahead > 0 {
								time.Sleep(ahead)
							}
						}
						pushNanos.Add(int64(timed))
						pushed.Add(done)
					})
				}
				wg.Wait()
				elapsed := time.Since(start)
				p.Stop()

				n := pushed.Load()
				dropped := stats.dropped.Load() + p.stats.dropped.Load()
				b.ReportMetric(float64(pushNanos.Load())/float64(n), "ns/push")
				b.ReportMetric(float64(dropped)/float64(n), "drops/op")
				b.ReportMetric(float64(n)/elapsed.Seconds(), "pushes/s")
			})
		}
	}
}

// startBenchReader runs only the reader loop, without the stats reporter, so
// that p.stats counters are not reset mid-benchmark.
func startBenchReader(b *testing.B) *Processor {
	client := &http.Client{
		Transport: &noOpTransport{},
	}
	p := NewProcessor(&statsd.NoOpClientDirect{}, "env", "service", "v1", &url.URL{Scheme: "http", Host: "agent-address"}, client)
	p.stop = make(chan struct{})
	done := make(chan struct{})
	go func() {
		p.run(make(chan time.Time))
		close(done)
	}()
	b.Cleanup(func() {
		close(p.stop)
		<-done
	})
	return p
}

// BenchmarkReaderBurstAfterIdle leaves the reader idle for 50ms, then has
// writers push at 2M payloads/s for 20ms, and reports the percentage of
// payloads dropped.
func BenchmarkReaderBurstAfterIdle(b *testing.B) {
	const (
		writers = 8
		idle    = 50 * time.Millisecond
		window  = 20 * time.Millisecond
		batch   = 64
		rate    = 2_000_000
	)
	p := startBenchReader(b)
	perWriter := float64(rate) / writers
	var pushed int64
	for b.Loop() {
		time.Sleep(idle)
		var wg sync.WaitGroup
		start := time.Now()
		for range writers {
			wg.Go(func() {
				n := 0
				for {
					elapsed := time.Since(start)
					if elapsed >= window {
						break
					}
					if float64(n) >= perWriter*elapsed.Seconds() {
						continue
					}
					for range batch {
						p.SetCheckpointWithParams(context.Background(), options.CheckpointParams{PayloadSize: 1000}, "type:edge-1", "direction:in", "type:kafka", "topic:topic1", "group:group1")
					}
					n += batch
				}
				atomic.AddInt64(&pushed, int64(n))
			})
		}
		wg.Wait()
	}
	b.ReportMetric(100*float64(p.stats.dropped.Load())/float64(pushed), "drop-%")
}
