// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

// Lock order for root snapshots and late readers/writers:
//   - span.mu -> trace.mu (in finish, sampleRulesFor, and applyTraceRuleSampling)
//   - root.mu -> trace.mu (in readRootSnapshot and SetUser)
//   - publishRootSnapshot runs on the worker with no trace lock held, and unlocks
//     root.mu before it locks trace.mu.

// rootSnapshot holds the root span values that late readers need. The trace
// copies them before the root is released for reuse. Late readers then never
// read a struct that another span may have reused.
type rootSnapshot struct {
	service  string
	resource string
	spanType string
	piiSafe  bool
}

// snapshotLocked reads the root values. The caller must hold s.mu.
// +checklocksread:s.mu
func (s *Span) snapshotLocked() rootSnapshot {
	return rootSnapshot{
		service:  s.service,
		resource: s.resource,
		spanType: s.spanType,
		piiSafe:  spanResourcePIISafe(s),
	}
}

// rootSnapshotOf returns the values of root, the root of trace t. A late reader
// must use it instead of reading root directly, because root may be released
// at any time. While t is not flushed, root is alive and is read under root.mu.
// After t is flushed, the copy taken before the release is returned.
func rootSnapshotOf(root *Span, t *trace) rootSnapshot {
	return readRootSnapshot(root, t, true)
}

// rootStartSnapshotOf is rootSnapshotOf for readers that run while a span
// starts, such as the endpoint profiler and CI Visibility routing. Spans can
// start concurrently from the same extracted context, so the root may still be
// in StartSpan. StartSpan sets the root service without root.mu after the root
// is published, so a live read leaves service empty. The resource and span type
// are set before the root is published, and later writes hold root.mu.
func rootStartSnapshotOf(root *Span, t *trace) rootSnapshot {
	return readRootSnapshot(root, t, false)
}

// readRootSnapshot reads the root values, live under root.mu or from the
// published copy. It skips the live service read unless withService is true.
func readRootSnapshot(root *Span, t *trace, withService bool) rootSnapshot {
	if root == nil {
		return rootSnapshot{}
	}
	if snap, flushed := t.flushedRootSnapshot(); flushed {
		return snap
	}
	root.mu.RLock()
	defer root.mu.RUnlock()
	if snap, flushed := t.flushedRootSnapshot(); flushed {
		return snap
	}
	snap := rootSnapshot{
		resource: root.resource,
		spanType: root.spanType,
		piiSafe:  spanResourcePIISafe(root),
	}
	if withService {
		snap.service = root.service
	}
	return snap
}

// flushedRootSnapshot returns the root copy and whether t is flushed.
func (t *trace) flushedRootSnapshot() (rootSnapshot, bool) {
	if t == nil {
		return rootSnapshot{}, false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.rootCopy, t.flushed
}

// publishRootSnapshot copies the root values into t and marks t flushed. The
// copy and the flag are set under the same lock, so a reader never sees the
// flag without the copy. Call it before the root is released for reuse.
func (t *trace) publishRootSnapshot() {
	if t.isFlushed() {
		return
	}
	root := t.root.Load()
	if root == nil {
		return
	}
	root.mu.RLock()
	snap := root.snapshotLocked()
	root.mu.RUnlock()
	t.mu.Lock()
	if !t.flushed {
		t.rootCopy = snap
		t.flushed = true
	}
	t.mu.Unlock()
}

// hasTraceRoot reports whether any span in spans is the local root of its trace.
func hasTraceRoot(spans []*Span) bool {
	for _, s := range spans {
		if s != nil && s.isTraceRoot {
			return true
		}
	}
	return false
}
