// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package tracer

import (
	"slices"
	"sync/atomic"

	"github.com/DataDog/dd-trace-go/v2/internal/appsec"
	illmobs "github.com/DataDog/dd-trace-go/v2/internal/llmobs"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
)

// freeDropKeySet is the whitelist of tag keys a non-recording span keeps:
// exactly what the stats path reads, no more. meta covers the keys the
// agent's NewStatSpanWithConfig reads out of the span meta map, metrics the
// ones it reads out of the metrics map. Peer tags and StatsAdditionalTags
// are dynamic inputs, rebuilt when they change.
type freeDropKeySet struct {
	meta       map[string]struct{}
	metrics    map[string]struct{}
	peerTags   []string
	additional []string
}

// freeDropMetaStatic are the meta keys the stats path reads. The list is
// pinned to newTracerStatSpan, the agent's semantics registry (v0.82.x
// mappings.json), and setPeerService's inputs. It must not grow into
// "all tags": the parity test fails first.
var freeDropMetaStatic = []string{
	// Agent semantics registry: span kind, service source, base service.
	"span.kind", "_dd.svc_src", "_dd.base_service",
	// Status codes, read as meta or metric.
	"http.status_code", "http.response.status_code",
	"rpc.grpc.status_code", "grpc.code", "rpc.grpc.status.code", "grpc.status.code", "rpc.response.status_code",
	// Direct reads in newTracerStatSpan.
	"http.request.method", "http.method", "http.endpoint", "http.route",
	"_dd.origin", "version",
	// peer.service and its derivation inputs in setPeerService.
	"peer.service", "aws_service", "region", "bucketname", "queuename", "topicname", "streamname", "tablename",
	"db.system", "db.name", "db.instance", "db.cassandra.contact.points",
	"messaging.system", "messaging.kafka.bootstrap.servers",
	"rpc.system", "rpc.service",
	"network.destination.name", "peer.hostname", "out.host",
}

// freeDropMetricStatic are the metric keys the stats path reads, plus the
// analytics sample rate that the keep rules read at finish.
var freeDropMetricStatic = []string{
	// Stats eligibility gates.
	"_dd.top_level", "_dd.measured", "_dd.partial_version",
	// Status codes, read as meta or metric.
	"http.status_code", "http.response.status_code",
	"rpc.grpc.status_code", "grpc.code", "rpc.grpc.status.code", "grpc.status.code", "rpc.response.status_code",
	// The analytics sample rate that shouldKeep reads at finish.
	"_dd1.sr.eausr",
}

func buildFreeDropKeySet(peerTags, additional []string) *freeDropKeySet {
	ks := &freeDropKeySet{
		meta:       make(map[string]struct{}, len(freeDropMetaStatic)+len(peerTags)+len(additional)),
		metrics:    make(map[string]struct{}, len(freeDropMetricStatic)),
		peerTags:   peerTags,
		additional: additional,
	}
	for _, k := range freeDropMetaStatic {
		ks.meta[k] = struct{}{}
	}
	// Agent-advertised peer tags and DD_TRACE_STATS_TAGS additional keys are
	// read out of the span meta map.
	for _, k := range peerTags {
		ks.meta[k] = struct{}{}
	}
	for _, k := range additional {
		ks.meta[k] = struct{}{}
	}
	for _, k := range freeDropMetricStatic {
		ks.metrics[k] = struct{}{}
	}
	return ks
}

// freeDropKeysForSpan returns the current key set, rebuilding it when the
// agent-advertised peer tags or the configured additional stats tags changed.
func (t *tracer) freeDropKeysForSpan() *freeDropKeySet {
	peerTags := t.config.agent.load().peerTags
	additional := t.config.internalConfig.StatsAdditionalTags()
	if cur := t.freeDropKeyCache.Load(); cur != nil && slices.Equal(cur.peerTags, peerTags) && slices.Equal(cur.additional, additional) {
		return cur
	}
	next := buildFreeDropKeySet(peerTags, additional)
	t.freeDropKeyCache.Store(next)
	return next
}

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
