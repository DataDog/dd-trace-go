// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datastreams

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestFastQueue(t *testing.T) {
	q := newFastQueue(defaultQueueSize)
	assert.False(t, q.push(&processorInput{point: statsPoint{hash: 1}}))
	assert.False(t, q.push(&processorInput{point: statsPoint{hash: 2}}))
	assert.False(t, q.push(&processorInput{point: statsPoint{hash: 3}}))
	assert.Equal(t, uint64(1), q.pop().point.hash)
	assert.Equal(t, uint64(2), q.pop().point.hash)
	assert.False(t, q.push(&processorInput{point: statsPoint{hash: 4}}))
	assert.Equal(t, uint64(3), q.pop().point.hash)
	assert.Equal(t, uint64(4), q.pop().point.hash)
	for i := range defaultQueueSize {
		assert.False(t, q.push(&processorInput{point: statsPoint{hash: uint64(i)}}))
		assert.Equal(t, uint64(i), q.pop().point.hash)
	}
}

func TestFastQueueConfigurableSize(t *testing.T) {
	q := newFastQueue(3)
	assert.Equal(t, int64(3), q.size)
	assert.Len(t, q.elements, 3)
}

func TestFastQueueDefaultsWhenSizeNotPositive(t *testing.T) {
	for _, size := range []int{0, -1} {
		q := newFastQueue(size)
		assert.Equal(t, int64(defaultQueueSize), q.size)
	}
}

func TestFastQueueDrainWaitsForStalledWriter(t *testing.T) {
	q := newFastQueue(4)
	reserved := q.writePos.Add(1)
	q.push(&processorInput{point: statsPoint{hash: 2}})

	var got []uint64
	collect := func(in *processorInput) { got = append(got, in.point.hash) }

	q.drain(time.Now().Add(-time.Second), collect)
	assert.Empty(t, got)
	assert.Equal(t, int64(0), q.readPos.Load())

	slot := &q.elements[(reserved-1)%q.size]
	slot.input = processorInput{point: statsPoint{hash: 1}}
	slot.seq.Store(reserved)
	q.drain(time.Now().Add(time.Second), collect)
	assert.Equal(t, []uint64{1, 2}, got)
}

func TestFastQueueDrainEmpty(t *testing.T) {
	q := newFastQueue(4)
	called := false
	q.drain(time.Now().Add(time.Hour), func(*processorInput) { called = true })
	assert.False(t, called)
}

func TestFastQueueDrainSkipsLaterPushes(t *testing.T) {
	q := newFastQueue(4)
	q.push(&processorInput{point: statsPoint{hash: 1}})

	var got []uint64
	q.drain(time.Now().Add(time.Second), func(in *processorInput) {
		got = append(got, in.point.hash)
		q.push(&processorInput{point: statsPoint{hash: in.point.hash + 1}})
	})
	assert.Equal(t, []uint64{1}, got)
	assert.Equal(t, uint64(2), q.pop().point.hash)
}

func TestFastQueueDropsWhenFullAndReusesSlots(t *testing.T) {
	q := newFastQueue(3)
	assert.False(t, q.push(&processorInput{point: statsPoint{hash: 1, edgeTags: []string{"t:1"}}}))
	assert.False(t, q.push(&processorInput{point: statsPoint{hash: 2}}))
	assert.False(t, q.push(&processorInput{point: statsPoint{hash: 3}}))
	assert.True(t, q.push(&processorInput{point: statsPoint{hash: 4}}))

	first := q.pop()
	assert.Equal(t, uint64(1), first.point.hash)
	// Popped slot must be cleared so references aren't retained while idle.
	assert.Nil(t, q.elements[0].input.point.edgeTags)

	assert.False(t, q.push(&processorInput{point: statsPoint{hash: 5}}))
	assert.Equal(t, uint64(2), q.pop().point.hash)
	assert.Equal(t, uint64(3), q.pop().point.hash)
	assert.Equal(t, uint64(5), q.pop().point.hash)
	assert.Nil(t, q.pop())
}

func TestFastQueueConcurrentMPSC(t *testing.T) {
	const (
		writers    = 8
		perWriter  = 2000
		queueSlots = 64
	)
	q := newFastQueue(queueSlots)
	var (
		dropped atomic.Int64
		done    atomic.Bool
		popped  int64
		seen    = make(map[uint64]bool, writers*perWriter)
	)

	var readerWG sync.WaitGroup
	readerWG.Go(func() {
		var in processorInput
		for {
			if q.popInto(&in) {
				assert.False(t, seen[in.point.hash], "duplicate element popped: %d", in.point.hash)
				assert.Equal(t, int64(in.point.hash), in.point.payloadSize, "torn read detected")
				seen[in.point.hash] = true
				popped++
				continue
			}
			if done.Load() {
				for q.popInto(&in) {
					assert.False(t, seen[in.point.hash], "duplicate element popped: %d", in.point.hash)
					assert.Equal(t, int64(in.point.hash), in.point.payloadSize, "torn read detected")
					seen[in.point.hash] = true
					popped++
				}
				return
			}
		}
	})

	var writerWG sync.WaitGroup
	for w := range writers {
		writerWG.Go(func() {
			base := uint64(w*perWriter) + 1
			for i := range perWriter {
				id := base + uint64(i)
				in := processorInput{
					typ: pointTypeStats,
					point: statsPoint{
						hash:        id,
						payloadSize: int64(id),
					},
				}
				if q.push(&in) {
					dropped.Add(1)
				}
			}
		})
	}
	writerWG.Wait()
	done.Store(true)
	readerWG.Wait()

	assert.Equal(t, int64(writers*perWriter), popped+dropped.Load())
}
