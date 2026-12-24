// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	"maps"
	"strconv"
	"strings"
	_ "unsafe" // for go:linkname

	"github.com/DataDog/dd-trace-go/v2/internal"
	"github.com/DataDog/dd-trace-go/v2/internal/locking/assert"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
)

// rawTagsCacheEntry wraps a serialized x-datadog-tags header string for
// lock-free atomic.Pointer storage on trace.
type rawTagsCacheEntry struct {
	header string
}

// isDatadogPropagatingTag reports whether key is serialized into the
// x-datadog-tags header. W3C headers are stored in propagatingTags but skipped
// by marshalPropagatingTags, so updating them does not invalidate rawTagsCache.
func isDatadogPropagatingTag(key string) bool {
	return key != tracestateHeader && key != traceparentHeader
}

// loadPropagatingTags returns the current propagating-tags snapshot. The
// returned map must not be modified.
func (t *trace) loadPropagatingTags() map[string]string {
	if snap := t.propagatingTags.Load(); snap != nil {
		return snap.(map[string]string)
	}
	return nil
}

// Pre-allocated immutable single-entry maps boxed as any so storing the
// common _dd.p.dm tag on a fresh root trace avoids both map and interface
// allocations in atomic.Value.Store.
var (
	prebuiltDM0  any = map[string]string{keyDecisionMaker: "-0"}
	prebuiltDM1  any = map[string]string{keyDecisionMaker: "-1"}
	prebuiltDM2  any = map[string]string{keyDecisionMaker: "-2"}
	prebuiltDM3  any = map[string]string{keyDecisionMaker: "-3"}
	prebuiltDM4  any = map[string]string{keyDecisionMaker: "-4"}
	prebuiltDM5  any = map[string]string{keyDecisionMaker: "-5"}
	prebuiltDM6  any = map[string]string{keyDecisionMaker: "-6"}
	prebuiltDM8  any = map[string]string{keyDecisionMaker: "-8"}
	prebuiltDM11 any = map[string]string{keyDecisionMaker: "-11"}
	prebuiltDM12 any = map[string]string{keyDecisionMaker: "-12"}
)

func prebuiltDMSnap(dm string) any {
	switch dm {
	case "-0":
		return prebuiltDM0
	case "-1":
		return prebuiltDM1
	case "-2":
		return prebuiltDM2
	case "-3":
		return prebuiltDM3
	case "-4":
		return prebuiltDM4
	case "-5":
		return prebuiltDM5
	case "-6":
		return prebuiltDM6
	case "-8":
		return prebuiltDM8
	case "-11":
		return prebuiltDM11
	case "-12":
		return prebuiltDM12
	default:
		return nil
	}
}

// copyOnWriteSet stores key=value in the propagating-tags map using
// copy-on-write so concurrent readers remain lock-free. Caller must hold t.mu.
// +checklocks:t.mu
func (t *trace) copyOnWriteSet(key, value string) {
	assert.RWMutexLocked(&t.mu)
	oldMap := t.loadPropagatingTags()
	if oldMap != nil && oldMap[key] == value {
		return // value unchanged — skip allocation
	}
	affectsDDTags := isDatadogPropagatingTag(key)
	if affectsDDTags {
		t.propagatingTagsGen.Add(1)
		t.rawTagsCache.Store(nil)
	}
	if oldMap == nil {
		if key == keyDecisionMaker {
			if pre := prebuiltDMSnap(value); pre != nil {
				t.prebuiltDM = true
				t.propagatingTags.Store(pre)
				if affectsDDTags {
					t.propagatingTagsGen.Add(1)
				}
				return
			}
		}
		t.prebuiltDM = false
		t.propagatingTags.Store(map[string]string{key: value})
		if affectsDDTags {
			t.propagatingTagsGen.Add(1)
		}
		return
	}
	n := len(oldMap)
	if _, exists := oldMap[key]; !exists {
		n++ // new key, not an update
	}
	m := make(map[string]string, n)
	maps.Copy(m, oldMap)
	m[key] = value
	t.prebuiltDM = false
	t.propagatingTags.Store(m)
	if affectsDDTags {
		t.propagatingTagsGen.Add(1)
	}
}

// copyOnWriteDelete removes key from the propagating-tags map.
// Caller must hold t.mu.
// +checklocks:t.mu
func (t *trace) copyOnWriteDelete(key string) {
	assert.RWMutexLocked(&t.mu)
	oldMap := t.loadPropagatingTags()
	if oldMap == nil {
		return
	}
	if _, exists := oldMap[key]; !exists {
		return
	}
	affectsDDTags := isDatadogPropagatingTag(key)
	if affectsDDTags {
		t.propagatingTagsGen.Add(1)
		t.rawTagsCache.Store(nil)
	}
	m := make(map[string]string, len(oldMap)-1)
	for k, v := range oldMap {
		if k != key {
			m[k] = v
		}
	}
	t.prebuiltDM = false
	t.propagatingTags.Store(m)
	if affectsDDTags {
		t.propagatingTagsGen.Add(1)
	}
}

func (t *trace) hasPropagatingTag(k string) bool {
	m := t.loadPropagatingTags()
	if m == nil {
		return false
	}
	_, ok := m[k]
	return ok
}

func (t *trace) propagatingTag(k string) string {
	if m := t.loadPropagatingTags(); m != nil {
		return m[k]
	}
	return ""
}

// iteratePropagatingTags iterates the propagating tags without holding any
// lock. f should return false to stop iteration.
func (t *trace) iteratePropagatingTags(f func(k, v string) bool) {
	for k, v := range t.loadPropagatingTags() {
		if !f(k, v) {
			break
		}
	}
}

// setPropagatingTagUnsafe writes key=value directly into the propagating-tags
// map without copy-on-write. The caller must guarantee the trace is not yet
// visible to other goroutines (for example, during header extraction before
// SpanContext is returned). It mutates the stored map in place. It allocates
// and stores a new map atomically only when the atomic.Value holds nil or a
// shared prebuilt decision-maker snapshot, which must not be mutated. If an
// intervening CoW write (for example, from setSamplingPriority) has swapped in
// a new map, this call loads and mutates that newer map instead.
// +checklocksignore - Caller guarantees no concurrent access.
func (t *trace) setPropagatingTagUnsafe(key, value string) {
	m := t.loadPropagatingTags()
	if m == nil {
		m = make(map[string]string, 4)
		t.propagatingTags.Store(m)
	} else if t.prebuiltDM {
		cp := make(map[string]string, 4)
		maps.Copy(cp, m)
		m = cp
		t.prebuiltDM = false
		t.propagatingTags.Store(m)
	}
	m[key] = value
	if isDatadogPropagatingTag(key) {
		t.rawTagsCache.Store(nil)
		t.propagatingTagsGen.Add(2)
	}
	if key == keyDecisionMaker {
		t.dm = parseDecisionMaker(value)
	}
}

// setPropagatingTag sets the key/value pair as a trace propagating tag.
func (t *trace) setPropagatingTag(key, value string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.setPropagatingTagLocked(key, value)
}

// setSpanContextPropagatingTag is a testing helper reachable via go:linkname
// from instrumentation/testutils. It exists to avoid unsafe struct mirroring
// in tests. Panics if ctx has no trace attached (i.e. was not created from a span).
//
//go:linkname setSpanContextPropagatingTag
func setSpanContextPropagatingTag(ctx *SpanContext, k, v string) {
	ctx.trace.setPropagatingTag(k, v)
}

func (t *trace) setTraceSourcePropagatingTag(key string, value internal.TraceSource) {
	t.mu.Lock()
	defer t.mu.Unlock()

	// If there is already a TraceSource value set in the trace
	// we need to add the new value to the bitmask.
	if source := t.propagatingTag(key); source != "" {
		tSource, err := internal.ParseTraceSource(source)
		if err != nil {
			log.Error("failed to parse trace source tag: %s", err.Error()) //errtrack:ignore invalid propagated input on a request path
		}
		tSource |= value
		t.setPropagatingTagLocked(key, tSource.String())
		return
	}
	t.setPropagatingTagLocked(key, value.String())
}

// setPropagatingTagLocked sets the key/value pair as a trace propagating tag.
// Not safe for concurrent use, setPropagatingTag should be used instead in that case.
// +checklocks:t.mu
func (t *trace) setPropagatingTagLocked(key, value string) {
	assert.RWMutexLocked(&t.mu)
	t.copyOnWriteSet(key, value)
	if key == keyDecisionMaker {
		t.dm = parseDecisionMaker(value)
	}
}

// unsetPropagatingTag deletes the key/value pair from the trace's propagated tags.
func (t *trace) unsetPropagatingTag(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.unsetPropagatingTagLocked(key)
}

// +checklocks:t.mu
func (t *trace) unsetPropagatingTagLocked(key string) {
	assert.RWMutexLocked(&t.mu)
	t.copyOnWriteDelete(key)
	if key == keyDecisionMaker {
		t.dm = 0
	}
}

func (t *trace) replacePropagatingTags(tags map[string]string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.propagatingTagsGen.Add(1)
	t.rawTagsCache.Store(nil)
	t.prebuiltDM = false
	if len(tags) == 0 {
		// Typed nil keeps the atomic.Value type consistent across all stores
		// (Store(nil) would panic; a typed nil is a valid same-type value).
		t.propagatingTags.Store(map[string]string(nil))
		t.dm = 0
	} else {
		// Clone so that the stored snapshot is immutable and independent of
		// whatever the caller holds.
		cp := maps.Clone(tags)
		t.propagatingTags.Store(cp)
		if dm, ok := cp[keyDecisionMaker]; ok {
			t.dm = parseDecisionMaker(dm)
		} else {
			t.dm = 0
		}
	}
	t.propagatingTagsGen.Add(1)
}

// setExtractedPropagatingTags installs a freshly-parsed propagating-tags map
// directly (taking ownership without cloning) and caches rawHeader for
// verbatim passthrough when rawValid is true.
func (t *trace) setExtractedPropagatingTags(tags map[string]string, rawHeader string, rawValid bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.propagatingTagsGen.Add(1)
	t.rawTagsCache.Store(nil)
	t.prebuiltDM = false
	if len(tags) == 0 {
		t.propagatingTags.Store(map[string]string(nil))
		t.dm = 0
	} else {
		t.propagatingTags.Store(tags)
		if dm, ok := tags[keyDecisionMaker]; ok {
			t.dm = parseDecisionMaker(dm)
		} else {
			t.dm = 0
		}
		if rawValid {
			t.rawTagsCache.Store(&rawTagsCacheEntry{header: rawHeader})
		}
	}
	t.propagatingTagsGen.Add(1)
}

// cacheRawTagsHeader publishes a marshaled x-datadog-tags header if no
// non-W3C propagating tag mutation occurred since gen was captured.
func (t *trace) cacheRawTagsHeader(gen uint64, header string) {
	if gen&1 != 0 {
		// A writer was mid-mutation when gen was captured; skip caching.
		return
	}
	t.mu.Lock()
	if t.propagatingTagsGen.Load() == gen {
		t.rawTagsCache.Store(&rawTagsCacheEntry{header: header})
	}
	t.mu.Unlock()
}

func (t *trace) propagatingTagsLen() int {
	return len(t.loadPropagatingTags())
}

// propagatingTagsByteLens returns the byte lengths of the propagating tags in
// both the x-datadog-tags header and the tracestate dd= entry in a single pass.
// xTagsLen uses "k1=v1,k2=v2,..." format (excluding tracestate/traceparent keys).
// tracestateLen counts only _dd.p.* tags as (stripped-key + value + 4) bytes,
// matching composeTracestate (";t." prefix + ":" separator = 4 bytes); the fixed
// dd= header is not included.
func (t *trace) propagatingTagsByteLens() (xTagsLen, tracestateLen int) {
	for k, v := range t.loadPropagatingTags() {
		if k == tracestateHeader || k == traceparentHeader {
			continue
		}
		if xTagsLen > 0 {
			xTagsLen++ // comma separator
		}
		xTagsLen += len(k) + 1 + len(v)
		if strings.HasPrefix(k, "_dd.p.") {
			tracestateLen += len(k) - len("_dd.p.") + len(v) + 4
		}
	}
	return
}

// parseDecisionMaker parses the decision maker string (e.g. "-4") into
// its absolute uint32 form for v1 protocol encoding.
func parseDecisionMaker(dm string) uint32 {
	v, err := strconv.ParseInt(dm, 10, 32)
	if err != nil {
		// Not reported to Error Tracking: dm comes directly from an inbound
		// propagation header (_dd.p.dm), so any upstream peer can trigger this
		// on every request. It is invalid external input, not a dd-trace-go
		// defect, and reporting it per-request would let a peer arbitrarily
		// inflate an SDK Error Tracking issue.
		log.Error("failed to convert decision maker to uint32: %s", err.Error()) //errtrack:ignore invalid propagated input on a request path
		return 0
	}
	if v < 0 {
		v = -v
	}
	return uint32(v)
}

func (t *trace) decisionMaker() uint32 {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.dm
}
