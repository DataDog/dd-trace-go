// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datastreams

import (
	"runtime"
	"sync/atomic"
	"time"
)

const defaultQueueSize = 10000

// queueSlot holds one entry in fastQueue's bounded ring buffer.
// seq coordinates slot ownership between writers and the single reader:
//   - seq == pos:        free for the writer that claims writePos == pos
//   - seq == pos + 1:    published and ready for readPos == pos
//   - seq == pos + size: consumed and released for the next ring cycle
type queueSlot struct {
	seq   atomic.Int64
	input processorInput
}

// there are many writers, there is only 1 reader.
// each value will be read at most once.
// reader will stop if it catches up with writer
// if reader is too slow, new values are dropped without blocking writers.
type fastQueue struct {
	writePos atomic.Int64
	_        [56]byte // avoid false sharing between writePos and readPos
	readPos  atomic.Int64
	_        [56]byte // avoid false sharing between readPos and read-only metadata
	elements []queueSlot
	size     int64
}

// newFastQueue creates a fastQueue with room for size elements. A
// non-positive size falls back to defaultQueueSize.
func newFastQueue(size int) *fastQueue {
	if size <= 0 {
		size = defaultQueueSize
	}
	elements := make([]queueSlot, size)
	for i := range elements {
		elements[i].seq.Store(int64(i))
	}
	return &fastQueue{
		elements: elements,
		size:     int64(size),
	}
}

func (q *fastQueue) push(p *processorInput) (dropped bool) {
	for {
		pos := q.writePos.Load()
		slot := &q.elements[pos%q.size]
		seq := slot.seq.Load()
		diff := seq - pos
		if diff == 0 {
			if q.writePos.CompareAndSwap(pos, pos+1) {
				slot.input = *p
				slot.seq.Store(pos + 1)
				return false
			}
			continue
		}
		if diff < 0 {
			return true
		}
		// diff > 0: another writer already advanced writePos and published this slot; retry.
	}
}

func (q *fastQueue) popInto(out *processorInput) bool {
	pos := q.readPos.Load()
	slot := &q.elements[pos%q.size]
	if slot.seq.Load() != pos+1 {
		return false
	}
	*out = slot.input
	slot.input = processorInput{}
	slot.seq.Store(pos + q.size)
	q.readPos.Store(pos + 1)
	return true
}

func (q *fastQueue) pop() *processorInput {
	var in processorInput
	if !q.popInto(&in) {
		return nil
	}
	return &in
}

func (q *fastQueue) poll(timeout time.Duration) *processorInput {
	deadline := time.Now().Add(timeout)
	for {
		if p := q.pop(); p != nil {
			return p
		}
		if time.Now().After(deadline) {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// drain passes fn every element pushed before the call, waiting until deadline
// for writes that are still in progress. Elements pushed after the call starts
// are left in the queue.
func (q *fastQueue) drain(deadline time.Time, fn func(*processorInput)) {
	end := q.writePos.Load()
	var in processorInput
	for processed := int64(0); processed < q.size && q.readPos.Load() < end; {
		if !q.popInto(&in) {
			// A writer has reserved this slot but not stored its element yet.
			if time.Now().After(deadline) {
				return
			}
			runtime.Gosched()
			continue
		}
		fn(&in)
		processed++
	}
}
