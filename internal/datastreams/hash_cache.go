// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datastreams

import (
	"encoding/binary"
	"hash/maphash"
	"slices"
	"sync"
	"sync/atomic"
)

const (
	maxHashCacheSize = 1000
)

type hashCacheEntry struct {
	hash     uint64
	edgeTags []string
}

// hashCache maps a fingerprint to a pathway hash and immutable edgeTags slice.
// sync.Map gives lock-free reads on the per-message hot path; size bounds growth.
type hashCache struct {
	m    sync.Map // map[uint64]*hashCacheEntry
	size atomic.Int32
}

var maphashSeed = maphash.MakeSeed()

// computeFingerprint returns a fast, allocation-free fingerprint for a cache lookup key.
// It must cover every input of nodeHash and pathwayHash, or different nodes share a cached hash.
func computeFingerprint(service, env string, edgeTags, processTags []string, containerTagsHash string, parentHash uint64) uint64 {
	var h maphash.Hash
	h.SetSeed(maphashSeed)
	_, _ = h.WriteString(service)
	_ = h.WriteByte(0)
	_, _ = h.WriteString(env)
	_ = h.WriteByte(0)
	for _, t := range edgeTags {
		_, _ = h.WriteString(t)
		_ = h.WriteByte(0)
	}
	for _, t := range processTags {
		_, _ = h.WriteString(t)
		_ = h.WriteByte(0)
	}
	_, _ = h.WriteString(containerTagsHash)
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], parentHash)
	_, _ = h.Write(b[:])
	return h.Sum64()
}

func (c *hashCache) get(service, env string, edgeTags, processTags []string, containerTagsHash string, parentHash uint64) (uint64, []string) {
	fp := computeFingerprint(service, env, edgeTags, processTags, containerTagsHash, parentHash)
	if v, ok := c.m.Load(fp); ok {
		entry := v.(*hashCacheEntry)
		return entry.hash, entry.edgeTags
	}
	hash := pathwayHash(nodeHash(service, env, edgeTags, processTags, containerTagsHash), parentHash)
	clonedTags := slices.Clone(edgeTags)
	// Reserve a slot atomically; give it back if we'd exceed the bound or the key is already present.
	if c.size.Add(1) > maxHashCacheSize {
		c.size.Add(-1)
		return hash, clonedTags
	}
	entry := &hashCacheEntry{hash: hash, edgeTags: clonedTags}
	if existing, loaded := c.m.LoadOrStore(fp, entry); loaded {
		c.size.Add(-1)
		e := existing.(*hashCacheEntry)
		return e.hash, e.edgeTags
	}
	return hash, clonedTags
}

func newHashCache() *hashCache {
	return &hashCache{}
}
