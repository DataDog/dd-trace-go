// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package tracer

import (
	"sync/atomic"

	"github.com/DataDog/dd-trace-go/v2/internal/appsec"
	illmobs "github.com/DataDog/dd-trace-go/v2/internal/llmobs"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
)

// freeDropEligible reports whether a child span starting under parent could be
// non-recording: its trace's drop is already final, and nothing downstream
// needs the full span. The root never qualifies (it is built before the
// sampling decision exists, and rules, trace filters, and trace-level tags
// read it). Free drop additionally disengages whenever client-side P0 dropping
// is off, because the agent then needs every span.
//
// The exclusion set is deliberate: AppSec can force-keep from any span and
// writes child meta_structs, single-span sampling rules read full spans of
// dropped traces in the worker, LLMObs and CI Visibility consume child spans
// out of band, the abandoned-spans debugger is a debug mode, and OTLP export
// keeps everything by design. Each is cheaper to exclude than to replay.
func (t *tracer) freeDropEligible(parent *SpanContext) bool {
	if !t.config.canDropP0s() {
		return false
	}
	if appsec.Enabled() ||
		t.rulesSampling.HasSpanRules() ||
		illmobs.Enabled() ||
		t.config.internalConfig.CIVisibilityEnabled() ||
		t.config.internalConfig.DebugAbandonedSpans() ||
		t.otlpExportMode {
		return false
	}
	tr := parent.trace
	if tr == nil || tr.isRescuing() {
		return false
	}
	if tr.loadSamplingDecision() == decisionDrop {
		// A hard drop is irreversible: keep() can no longer CAS out of it.
		return true
	}
	p, ok := parent.SamplingPriority()
	if !ok || p > 0 {
		return false
	}
	// A P0 trace is only safe when its priority cannot flip at root finish or
	// Inject: the trace is locked, or no trace sampling rules exist to resample.
	return tr.isLocked() || !t.rulesSampling.traces.enabled()
}

// countFreeDropEligibility reports, via telemetry, whether a child span
// starting under parent would be eligible for free drop. Dry run only: the
// span is constructed exactly as before.
func (t *tracer) countFreeDropEligibility(parent *SpanContext) {
	tag := "eligible:false"
	if t.freeDropEligible(parent) {
		tag = "eligible:true"
	}
	telemetry.Count(telemetry.NamespaceTracers, "free_drop.child_spans", []string{tag}).Submit(1)
}

// isRescuing reports whether a span of this trace has been upgraded back to
// recording, in which case later children must start recording.
func (t *trace) isRescuing() bool {
	return t.rescuing.Load() != 0
}

// loadSamplingDecision reads the trace's sampling decision atomically.
func (t *trace) loadSamplingDecision() samplingDecision {
	return samplingDecision(atomic.LoadUint32((*uint32)(&t.samplingDecision)))
}
