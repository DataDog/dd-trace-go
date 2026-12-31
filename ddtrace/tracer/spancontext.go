// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/DataDog/dd-trace-go/v2/ddtrace"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/internal/tracerstats"
	traceinternal "github.com/DataDog/dd-trace-go/v2/ddtrace/tracer/internal"
	sharedinternal "github.com/DataDog/dd-trace-go/v2/internal"
	"github.com/DataDog/dd-trace-go/v2/internal/appsec"
	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/locking"
	"github.com/DataDog/dd-trace-go/v2/internal/locking/assert"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/processtags"
	"github.com/DataDog/dd-trace-go/v2/internal/samplernames"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
)

const TraceIDZero string = "00000000000000000000000000000000"

// traceID128BitEnabled caches DD_TRACE_128_BIT_TRACEID_GENERATION_ENABLED
// at init time so that newSpanContext avoids calling BoolEnv on every span.
// It is re-set by newConfig on every tracer start so that restarts pick up
// any changed value. The init here ensures it is correct even when using
// mocktracer (which does not call newConfig).
var traceID128BitEnabled atomic.Bool

func init() {
	traceID128BitEnabled.Store(sharedinternal.BoolEnv("DD_TRACE_128_BIT_TRACEID_GENERATION_ENABLED", true)) //configaudit:ignore — intentional: atomic cache for hot path; re-seeded from internalConfig on tracer.Start
}

var _ ddtrace.SpanContext = (*SpanContext)(nil)

// traceID in big endian, i.e. <upper><lower>
type traceID struct {
	value      [16]byte
	hexEncoded string
}

// HexEncoded returns the 32-character hex representation of the 128-bit trace
// ID. It returns the value cached by cacheHex when the traceID was finalized at
// construction (the extraction paths, and AppSec spans via newSpanContext),
// and otherwise encodes without writing. That non-caching fallback is required
// for concurrency: HexEncoded is called from Inject on a SpanContext that may
// be shared across goroutines, so writing t.hexEncoded here would race.
func (t *traceID) HexEncoded() string {
	if t.hexEncoded != "" {
		return t.hexEncoded
	}
	return hex.EncodeToString(t.value[:])
}

func (t *traceID) Lower() uint64 {
	return binary.BigEndian.Uint64(t.value[8:])
}

func (t *traceID) Upper() uint64 {
	return binary.BigEndian.Uint64(t.value[:8])
}

func (t *traceID) SetLower(i uint64) {
	binary.BigEndian.PutUint64(t.value[8:], i)
	t.hexEncoded = ""
}

func (t *traceID) SetUpper(i uint64) {
	binary.BigEndian.PutUint64(t.value[:8], i)
	t.hexEncoded = ""
}

func (t *traceID) set(v [16]byte) {
	t.value = v
	t.hexEncoded = ""
}

func (t *traceID) SetUpperFromHex(s string) error {
	u, err := strconv.ParseUint(s, 16, 64)
	if err != nil {
		return fmt.Errorf("malformed %q: %s", s, err)
	}
	t.SetUpper(u)
	return nil
}

func (t *traceID) Empty() bool {
	return t.value == [16]byte{}
}

func (t *traceID) HasUpper() bool {
	for ix := range t.value[:8] {
		if t.value[ix] != 0 {
			return true
		}
	}
	return false
}

type upperHexEntry struct {
	sec uint32
	hex string
}

// upperHexCache caches the 16-char hex string for the most recent unix second
// of locally-generated 128-bit trace IDs (<32-bit unix seconds><32 bits zero>).
var upperHexCache atomic.Pointer[upperHexEntry]

// UpperHex returns the upper 64 bits of the trace ID as 16 hexadecimal characters.
// It reuses the full encoding when available. Otherwise, IDs with the local timestamp
// format share a cache keyed by Unix seconds. Other IDs use the full encoding.
func (t *traceID) UpperHex() string {
	if t.hexEncoded != "" {
		return t.hexEncoded[:16]
	}
	// Fast path for locally-generated 128-bit trace IDs whose upper 64 bits
	// have 32-bit unix seconds followed by 32 zero bits.
	if t.value[4] == 0 && t.value[5] == 0 && t.value[6] == 0 && t.value[7] == 0 {
		sec := binary.BigEndian.Uint32(t.value[:4])
		if cached := upperHexCache.Load(); cached != nil && cached.sec == sec {
			return cached.hex
		}
		h := hex.EncodeToString(t.value[:8])
		upperHexCache.Store(&upperHexEntry{sec: sec, hex: h})
		return h
	}
	return t.HexEncoded()[:16]
}

// cacheHex populates the hexEncoded cache. It must be called at traceID
// construction finalization, before the enclosing SpanContext is shared with
// other goroutines. After cacheHex returns, HexEncoded becomes a pure read
// and is safe under concurrent access.
func (t *traceID) cacheHex() {
	t.hexEncoded = hex.EncodeToString(t.value[:])
}

// SpanContext represents a span state that can propagate to descendant spans
// and across process boundaries. It contains all the information needed to
// spawn a direct descendant of the span that it belongs to. It can be used
// to create distributed tracing by propagating it using the provided interfaces.
type SpanContext struct {
	updated bool // updated is tracking changes for priority / origin / x-datadog-tags

	// the below group should propagate only locally
	isRemote bool
	// when true, indicates this context only propagates baggage items and should not be used for distributed tracing fields
	// +checklocks:mu
	baggageOnly bool
	errors      atomic.Int32 // number of spans with errors in this trace
	// atomic int for quick checking presence of baggage. 0 indicates no baggage, otherwise baggage exists.
	hasBaggage uint32 // +checkatomic
	// bridgeState is the state of a borrowed OpenTelemetry view of the span: 0 open, 1 pinned,
	// 2 released to the span pool, 3 pinned with Ok status. It is in the padding after hasBaggage.
	bridgeState atomic.Uint32

	trace *trace // reference to the trace that this span belongs too

	// The 16-character hex string of the last seen Datadog Span ID
	// this value will be added as the _dd.parent_id tag to spans
	// created from this spanContext.
	// This value is extracted from the `p` sub-key within the tracestate.
	// The backend will use the _dd.parent_id tag to reparent spans in
	// distributed traces if they were missing their parent span.
	// Missing parent span could occur when a W3C-compliant tracer
	// propagated this context, but didn't send any spans to Datadog.
	reparentID string

	// the below group should propagate cross-process

	traceID traceID
	spanID  uint64

	// guards below fields
	mu locking.RWMutex
	// +checklocks:mu
	baggage map[string]string
	// +checklocks:mu
	// spanSnapshot stores mirrored data from the span that hosts this context.
	spanSnapshot spanSnapshot
	// e.g. "synthetics"
	// +checklocks:mu
	origin string

	// links to related spans in separate|external|disconnected traces
	// +checklocks:mu
	spanLinks []SpanLink

	// bridgeOwner is the span of this context. Only builds made with Orchestrion or otelc set it. The
	// OpenTelemetry bridge uses it to get the span from the context snapshot. Unlike spanSnapshot,
	// it keeps the whole span alive as long as the context lives.
	bridgeOwner *Span
}

// Private interface for span contexts that can propagate sampling decisions.
type spanContextWithSamplingDecision interface {
	SamplingDecision() uint32
	Priority() *float64
}

// Private interface for converting v1 span contexts to v2 ones.
type spanContextV1Adapter interface {
	spanContextWithSamplingDecision
	Origin() string
	PropagatingTags() map[string]string
	Tags() map[string]string
}

// spanContextWithTracestate is implemented by span contexts from other
// tracers that carry a W3C tracestate, such as OpenTelemetry span contexts.
type spanContextWithTracestate interface {
	Tracestate() string
}

// FromGenericCtx converts a ddtrace.SpanContext to a *SpanContext, which can be used
// to start child spans. If c has no trace ID (all 128 bits are zero), the result
// carries only c's baggage, and spans started from it begin a new trace.
func FromGenericCtx(c ddtrace.SpanContext) *SpanContext {
	var sc SpanContext
	sc.traceID.set(c.TraceIDBytes())
	sc.spanID = c.SpanID()
	sc.baggage = make(map[string]string) // +checklocksignore - Initialization time, not shared yet.
	c.ForeachBaggageItem(func(k, v string) bool {
		sc.hasBaggage = 1 // +checklocksignore - Initialization time, not shared yet.
		sc.baggage[k] = v // +checklocksignore - Initialization time, not shared yet.
		return true
	})

	// A context without a trace ID (for example the v1 shim's NoopSpanContext,
	// returned when SpanFromContext finds no span) has no trace to continue.
	// Treat it like an extracted baggage-only context: keep the baggage, but
	// start a new trace instead of creating children with trace ID 0, which
	// the Agent drops (reason:trace_id_zero). Check all 128 bits: an ID with
	// only upper bits set is still a valid W3C/OTel trace ID and must be
	// continued.
	if sc.traceID.Empty() {
		sc.baggageOnly = true // +checklocksignore - Initialization time, not shared yet.
		return &sc
	}

	ctxSpl, ok := c.(spanContextWithSamplingDecision)
	if !ok {
		sc.traceID.cacheHex()
		return &sc
	}

	// Translate the external sampling decision into DD trace semantics.
	//
	// Two separate mechanisms are at play:
	//
	//   - samplingDecision (decisionNone/Keep/Drop): controls whether the trace
	//     payload is sent to the agent (willSend) and whether keep()/drop() can
	//     modify it. Both keep() and drop() use atomic Compare-And-Swap (CAS)
	//     from decisionNone only — they atomically check that the current value
	//     is decisionNone before writing, so whichever goroutine calls first
	//     wins and subsequent calls are no-ops. This lets error spans "rescue"
	//     a trace: if keep() runs before drop(), the trace is sent.
	//
	//   - sampling priority (P0/P1) + lock: the numeric priority sent to the
	//     agent. Locking prevents the DD sampler from overriding it via
	//     resampling.
	//
	// For keep decisions (OTel sampled=true): propagate decisionKeep directly
	// so the trace is guaranteed to be sent.
	//
	// For drop decisions (OTel sampled=false): set priority to P0 and lock it
	// (so the DD sampler won't override the OTel decision), but leave
	// samplingDecision as decisionNone. This preserves the CAS semantics: if
	// an error span finishes, keep() can still CAS(decisionNone -> decisionKeep)
	// and rescue the trace. If no span rescues it, drop() will
	// CAS(decisionNone -> decisionDrop) and the trace is dropped normally.
	// This matches native DD tracer behavior where P0 traces are not
	// hard-dropped client-side.
	if sDecision := samplingDecision(ctxSpl.SamplingDecision()); sDecision != decisionNone {
		sc.trace = newTrace()
		if sDecision == decisionKeep {
			sc.trace.samplingDecision = sDecision // +checklocksignore - Initialization time, not shared yet.
		}
		// For decisionDrop we intentionally leave samplingDecision as
		// decisionNone (the newTrace default). The priority below still
		// records the OTel intent (P0), and locking prevents resampling.

		if p := ctxSpl.Priority(); p != nil {
			sc.setSamplingPriority(int(*p), samplernames.Unknown)
			// Restore the Datadog sampling priority, decision maker, origin and
			// propagating tags from the dd= tracestate member, as the W3C
			// propagator does, before locking the priority.
			if ts, ok := c.(spanContextWithTracestate); ok {
				parseTracestate(&sc, ts.Tracestate())
			}
			sc.trace.setLocked(true)
		}
	}

	ctx, ok := c.(spanContextV1Adapter)
	if !ok {
		sc.traceID.cacheHex()
		return &sc
	}

	sc.origin = ctx.Origin() // +checklocksignore - Initialization time, not shared yet.
	if sc.trace == nil {
		sc.trace = newTrace()
	}
	sc.trace.tags = ctx.Tags()                    // +checklocksignore - Initialization time, not shared yet.
	if pt := ctx.PropagatingTags(); len(pt) > 0 { // +checklocksignore - Initialization time, not shared yet.
		// Clone the map so that the atomic.Value snapshot is immutable and
		// independent of whatever the adapter holds internally.
		cp := maps.Clone(pt)
		sc.trace.propagatingTags.Store(cp)
		if dm, ok := cp[keyDecisionMaker]; ok {
			sc.trace.dm = parseDecisionMaker(dm) // +checklocksignore - Initialization time, not shared yet.
		}
	}
	sc.traceID.cacheHex()
	return &sc
}

// newSpanContext creates a new SpanContext to serve as context for the given
// span. If the provided parent is not nil, the context will inherit the trace,
// baggage and other values from it. This method also pushes the span into the
// new context's trace and as a result, it should not be called multiple times
// for the same span.
// +checklocksignore — Initialization time, context not yet shared.
func newSpanContext(span *Span, parent *SpanContext) *SpanContext {
	return initSpanContext(&SpanContext{}, nil, span, parent)
}

// initSpanContext initializes ctx (allocating one if nil) and optionally uses
// preallocated tr when a new trace is needed.
// +checklocksignore — Initialization time, context not yet shared.
func initSpanContext(context *SpanContext, preTrace *trace, span *Span, parent *SpanContext) *SpanContext {
	if context == nil {
		context = &SpanContext{}
	}
	context.spanID = span.spanID

	context.traceID.SetLower(span.traceID)
	if parent != nil {
		if !parent.baggageOnly { // +checklocksignore - Read-only after init.
			context.traceID.SetUpper(parent.traceID.Upper())
			context.trace = parent.trace
			context.origin = parent.origin // +checklocksignore - Initialization time, not shared yet. Parent origin is read-only after init.
			context.errors.Store(parent.errors.Load())
			inheritLLMObsSpan(context, parent)
		}
		parent.ForeachBaggageItem(func(k, v string) bool {
			context.setBaggageItem(k, v)
			return true
		})
	}
	// We generate a new upper trace ID when the trace is brand new (no parent)
	// or when the parent is baggage only, since baggage only parents should
	// not propagate their trace IDs
	if (parent == nil || parent.baggageOnly) && traceID128BitEnabled.Load() { // +checklocksignore - Read-only after init.
		// add 128 bit trace id, if enabled, formatted as big-endian:
		// <32-bit unix seconds> <32 bits of zero> <64 random bits>
		id128 := time.Duration(span.start) / time.Second
		// casting from int64 -> uint32 should be safe since the start time won't be
		// negative, and the seconds should fit within 32-bits for the foreseeable future.
		// (We only want 32 bits of time, then the rest is zero)
		tUp := uint64(uint32(id128)) << 32 // We need the time at the upper 32 bits of the uint
		context.traceID.SetUpper(tUp)
	}
	// Reuse a matching parent's cache so the trace pays one hex allocation.
	if parent != nil && context.traceID.value == parent.traceID.value {
		context.traceID.hexEncoded = parent.traceID.hexEncoded
	}
	// AppSec correlates security events with profiles through the "trace id"
	// pprof label, which needs the hex form. Finalize the cache here, while the
	// context is still private to this goroutine: StartSpan hands the span to
	// the sampler (and any custom Sampler may publish it) before it applies the
	// pprof labels, so a lazy write from that later point would race with
	// readers such as TraceID and Inject.
	if context.traceID.hexEncoded == "" && appsec.Enabled() {
		context.traceID.cacheHex()
	}
	if context.trace == nil {
		if preTrace != nil {
			initTrace(preTrace)
			context.trace = preTrace
		} else {
			context.trace = newTrace()
		}
	}
	// The first span in the trace is the root. Spans that start concurrently
	// from the same extracted context race here, so elect a single root with a
	// compare-and-swap. Only the winner gets the flag, so only one span can own
	// the root release.
	if context.trace.root.Load() == nil && context.trace.root.CompareAndSwap(nil, span) {
		span.isTraceRoot = true
	}
	// put span in context's trace
	context.trace.push(span)
	// The span snapshot is populated by tracer.StartSpan after all
	// env/version/service-mapping mutations, so we skip the intermediate
	// write here. Direct callers of newSpanContext (tests) do not read
	// the snapshot before populating it.
	// setting context.updated to false here is necessary to distinguish
	// between initializing properties of the span (priority)
	// and updating them after extracting context through propagators
	context.updated = false
	// Brand-new traces outside AppSec stay uncached: caching every StartSpan
	// would allocate for spans that are never propagated, and HexEncoded's
	// fallback is read-only. See HexEncoded and cacheHex for the full contract.
	return context
}

func (c *SpanContext) getSpanSnapshot() spanSnapshot {
	if c == nil {
		return spanSnapshot{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.spanSnapshot
}

func (c *SpanContext) setSpanSnapshot(data spanSnapshot) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.spanSnapshot = data
}

func (c *SpanContext) setSpanSnapshotService(service, source string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.spanSnapshot.service = service
	c.spanSnapshot.serviceSource = source
}

func (c *SpanContext) setSpanSnapshotPPROFCtx(ctx context.Context) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.spanSnapshot.pprofCtx = ctx
}

func (c *SpanContext) setSpanSnapshotMeta(key, value string) {
	if c == nil {
		return
	}
	switch key {
	case ext.PeerService, ext.Environment, ext.Version:
	default:
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setSpanSnapshotMetaLocked(key, value)
}

// +checklocks:c.mu
func (c *SpanContext) setSpanSnapshotMetaLocked(key, value string) {
	assert.RWMutexLocked(&c.mu)
	switch key {
	case ext.PeerService:
		c.spanSnapshot.peerService = value
	case ext.Environment:
		c.spanSnapshot.env = value
	case ext.Version:
		c.spanSnapshot.version = value
	}
}

// SpanID implements ddtrace.SpanContext.
func (c *SpanContext) SpanID() uint64 {
	if c == nil {
		return 0
	}
	return c.spanID
}

// TraceID implements ddtrace.SpanContext.
func (c *SpanContext) TraceID() string {
	if c == nil || c.traceID.Empty() {
		return TraceIDZero
	}
	return c.traceID.HexEncoded()
}

// TraceIDBytes implements ddtrace.SpanContext.
func (c *SpanContext) TraceIDBytes() [16]byte {
	if c == nil {
		return [16]byte{}
	}
	return c.traceID.value
}

// TraceIDLower implements ddtrace.SpanContext.
func (c *SpanContext) TraceIDLower() uint64 {
	if c == nil {
		return 0
	}
	return c.traceID.Lower()
}

// TraceIDUpper implements ddtrace.SpanContext.
func (c *SpanContext) TraceIDUpper() uint64 {
	if c == nil {
		return 0
	}
	return c.traceID.Upper()
}

// SpanLinks implements ddtrace.SpanContext
func (c *SpanContext) SpanLinks() []SpanLink {
	cp := make([]SpanLink, len(c.spanLinks)) // +checklocksignore - Read-only after init.
	copy(cp, c.spanLinks)                    // +checklocksignore - Read-only after init.
	return cp
}

// foreachBaggageItemLocked iterates over baggage items.
// c.mu must be held for reading.
// +checklocksread:c.mu
func (c *SpanContext) foreachBaggageItemLocked(handler func(k, v string) bool) {
	assert.RWMutexRLocked(&c.mu)
	for k, v := range c.baggage {
		if !handler(k, v) {
			break
		}
	}
}

// ForeachBaggageItem implements ddtrace.SpanContext.
func (c *SpanContext) ForeachBaggageItem(handler func(k, v string) bool) {
	if c == nil {
		return
	}
	if atomic.LoadUint32(&c.hasBaggage) == 0 {
		return
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	c.foreachBaggageItemLocked(handler)
}

// sets the sampling priority and decision maker (based on `sampler`).
func (c *SpanContext) setSamplingPriority(p int, sampler samplernames.SamplerName) {
	if c.trace == nil {
		c.trace = newTrace()
	}
	if c.trace.setSamplingPriority(p, sampler) {
		// the trace's sampling priority or sampler was updated: mark this as updated
		c.updated = true
	}
}

// forceSetSamplingPriority sets (and forces if the trace is locked) the sampling priority and decision maker (based on `sampler`).
func (c *SpanContext) forceSetSamplingPriority(p int, sampler samplernames.SamplerName) {
	if c.trace == nil {
		c.trace = newTrace()
	}
	if c.trace.forceSetSamplingPriority(p, sampler) {
		// the trace's sampling priority or sampler was updated: mark this as updated
		c.updated = true
	}
}

func (c *SpanContext) SamplingPriority() (p int, ok bool) {
	if c == nil || c.trace == nil {
		return 0, false
	}
	return c.trace.samplingPriority()
}

// setBaggageItemLocked sets a baggage item.
// c.mu must be held for writing.
// +checklocks:c.mu
func (c *SpanContext) setBaggageItemLocked(key, val string) {
	assert.RWMutexLocked(&c.mu)
	if c.baggage == nil {
		atomic.StoreUint32(&c.hasBaggage, 1)
		c.baggage = make(map[string]string, 1)
	}
	c.baggage[key] = val
}

func (c *SpanContext) setBaggageItem(key, val string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setBaggageItemLocked(key, val)
}

// setOTBaggageItem stores a baggage item extracted from a legacy OpenTracing
// "ot-baggage-<key>" HTTP header. <key> is derived from a case-insensitive
// header name, so it must be lowercased here to match how it was matched.
// This is deliberately not folded into setBaggageItem itself, which is also
// used by the public Span.SetBaggageItem API (arbitrary user-chosen keys) and
// by the case-sensitive W3C "baggage" header extractor (opaque token keys) —
// neither of those should have their keys silently normalized.
func (c *SpanContext) setOTBaggageItem(key, val string) {
	c.setBaggageItem(strings.ToLower(key), val)
}

// baggageItemLocked retrieves a baggage item.
// c.mu must be held for reading.
// +checklocksread:c.mu
func (c *SpanContext) baggageItemLocked(key string) string {
	assert.RWMutexRLocked(&c.mu)
	return c.baggage[key]
}

// baggageCountLocked returns the number of baggage items.
// c.mu must be held for reading.
// +checklocksread:c.mu
func (c *SpanContext) baggageCountLocked() int {
	assert.RWMutexRLocked(&c.mu)
	return len(c.baggage)
}

func (c *SpanContext) baggageItem(key string) string {
	if atomic.LoadUint32(&c.hasBaggage) == 0 {
		return ""
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.baggageItemLocked(key)
}

// finish marks this span as finished in the trace.
// The span must be locked by the caller.
func (c *SpanContext) finish(s *Span) {
	c.trace.finishedOneLocked(s)
}

// safeDebugString returns a safe string representation of the SpanContext for debug logging.
// It excludes potentially sensitive data like baggage contents while preserving useful debugging information.
func (c *SpanContext) safeDebugString() string {
	if c == nil {
		return "<nil>"
	}

	hasBaggage := atomic.LoadUint32(&c.hasBaggage) != 0
	var baggageCount int
	if hasBaggage {
		c.mu.RLock()
		baggageCount = c.baggageCountLocked()
		c.mu.RUnlock()
	}

	origin := c.origin           // +checklocksignore - Read-only after init.
	baggageOnly := c.baggageOnly // +checklocksignore - Read-only after init.
	return fmt.Sprintf("SpanContext{traceID=%s, spanID=%d, hasBaggage=%t, baggageCount=%d, origin=%q, updated=%t, isRemote=%t, baggageOnly=%t}",
		c.TraceID(), c.SpanID(), hasBaggage, baggageCount, origin, c.updated, c.isRemote, baggageOnly)
}

// samplingDecision is the decision to send a trace to the agent or not.
type samplingDecision uint32

const (
	// decisionNone is the default state of a trace.
	// If no decision is made about the trace, the trace won't be sent to the agent.
	decisionNone samplingDecision = iota
	// decisionDrop prevents the trace from being sent to the agent.
	decisionDrop
	// decisionKeep ensures the trace will be sent to the agent.
	decisionKeep
)

// trace contains shared context information about a trace, such as sampling
// priority, the root reference and a buffer of the spans which are part of the
// trace, if these exist.
type trace struct {
	// guards below fields
	mu locking.RWMutex
	// all the spans that are part of this trace
	// +checklocks:mu
	spans []*Span
	// inline backing array for the initial span slice to avoid a separate heap allocation
	// +checklocks:mu
	initialSpans [defaultTraceStartSize]*Span
	// trace level tags
	// +checklocks:mu
	tags map[string]string
	// trace level tags that will be propagated across service boundaries
	// holds map[string]string; readers are lock-free (atomic.Value); writers hold mu and use copy-on-write
	propagatingTags atomic.Value
	// the number of finished spans
	// +checklocks:mu
	finished int
	// signifies that the span buffer is full
	// +checklocks:mu
	full bool
	// sampling priority — accessed atomically to allow lock-free reads
	// from the span creation hot path (SamplingPriority).
	// Writes still happen under mu (because they also touch propagatingTags).
	// +checkatomic
	priority atomic.Pointer[float64]
	// last trace sampling rule applied to this trace
	// +checklocks:mu
	matchedSamplingRule *SamplingRule
	// limiter rate cached when matchedSamplingRule was evaluated
	// +checklocks:mu
	matchedLimiterRate float64
	// reports whether matchedLimiterRate was set by the rate limiter
	// +checklocks:mu
	matchedLimiterRateSet bool
	// specifies if the sampling priority can be altered
	// +checklocks:mu
	locked bool
	// dm is the numeric form of _dd.p.dm for v1 protocol encoding.
	// It is the absolute value of the parsed integer (e.g., "-4" → 4).
	// +checklocks:mu
	dm uint32
	// samplingDecision indicates whether to send the trace to the agent.
	samplingDecision samplingDecision // +checkatomic

	// llmobs is the LLMObs context of this local trace. It is allocated only for
	// traces that carry one, so other traces and every span pay nothing.
	llmobs atomic.Pointer[traceLLMObs]

	// root specifies the root of the trace, if known; it is nil when a span
	// context is extracted from a carrier, at which point there are no spans in
	// the trace yet.
	// newSpanContext sets it once with a compare-and-swap. Spans can start
	// concurrently from the same extracted context, so only one of them may
	// win and become the root.
	root atomic.Pointer[Span]

	// rootFlushed is set when partial flushing sends the local root before the
	// trace completes. The root must stay out of the pool while unfinished spans
	// still refer to it through trace.root.
	// +checklocks:mu
	rootFlushed bool
	// rootPendingChunks counts the partial chunk and the full chunk that share
	// a partial-flushed root. Both chunks carry deferredRoot = t; the second
	// chunk processed by the worker publishes the root snapshot and releases
	// t.root. Dropped chunks skip the decrement so the root stays unpooled.
	rootPendingChunks atomic.Int32

	// flushed is set by the worker, right before it releases the root for reuse.
	// Late writers must stop before they touch the root.
	// +checklocks:mu
	flushed bool
	// rootCopy holds the root values that late readers use after flushed is set.
	// It is written with flushed under mu.
	// +checklocks:mu
	rootCopy rootSnapshot

	// filterReject is set when the local root finishes and is consumed when a
	// chunk containing that root is assembled.
	// +checklocks:mu
	filterReject bool

	// otel holds the OpenTelemetry consistent probability sampling state, or nil
	// when the trace carries none. See otelTraceState.
	// +checklocks:mu
	otel *otelTraceState

	// finalChunk holds the chunk submitted on the first full flush of this trace,
	// avoiding a separate heap allocation for &chunk{...}. If late child spans
	// trigger a second full flush after finalChunkUsed is set, a fresh chunk is
	// allocated so the worker's read of finalChunk never races.
	// +checklocks:mu
	finalChunk chunk
	// +checklocks:mu
	finalChunkUsed bool
	// prebuiltDM reports whether propagatingTags currently holds a shared
	// prebuilt decision-maker snapshot that must be copied before mutation.
	// +checklocks:mu
	prebuiltDM bool
}

// otelTraceState is the OpenTelemetry consistent probability sampling state
// (OTEP 235) carried in the `ot=` tracestate list-member: the 56-bit randomness
// (rv) and rejection threshold (th). A nil field means that value is absent; th
// can be present without rv, which is how an upstream OTel default-sampling
// decision arrives. hasUpstreamDecision marks that an inbound `ot=` carried a
// sampling decision (rv and/or th) that DD must honor: such values are forwarded
// verbatim and never re-derived locally. It is NOT set for an `ot=` that carries
// only unknown sub-keys, since those describe no sampling decision.
type otelTraceState struct {
	rv, th *uint64
	// unknown holds inbound `ot=` sub-keys other than rv/th (';'-joined), forwarded
	// verbatim so DD stays transparent to sub-keys OTel may add later. Only ever set
	// from an inbound `ot=`.
	unknown             string
	hasUpstreamDecision bool
}

// setOtelUpstream records rv/th (and any unknown sub-keys) parsed from an inbound
// `ot=` member. rv/th carry an upstream sampling decision that is forwarded
// unchanged on inject and never re-derived locally; an `ot=` with only unknown
// sub-keys carries no decision, so DD still derives its own (rv, th) alongside it.
// Note: keep/drop is driven by the W3C sampled flag (parseTraceparent), which for
// a compliant sender already equals (rv >= th); we trust that flag and do not
// validate the inbound pair against it.
func (t *trace) setOtelUpstream(rv uint64, rvOK bool, th uint64, thOK bool, unknown string) {
	if !rvOK && !thOK && unknown == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.otel == nil {
		t.otel = &otelTraceState{}
	}
	if rvOK {
		t.otel.rv = &rv
	}
	if thOK {
		t.otel.th = &th
	}
	t.otel.unknown = unknown
	// rv/th are a decision to honor; unknown-only sub-keys are not.
	t.otel.hasUpstreamDecision = rvOK || thOK
}

// setOtelProbability records the (rv, th) pair for a genuine DD probability
// decision at the given rate. It is a no-op when an upstream sampling decision
// was inherited (DD honors it) or when rate is 0 (a rejection with no
// representable threshold, so nothing is emitted).
func (t *trace) setOtelProbability(traceIDLower uint64, rate float64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.setOtelProbabilityLocked(traceIDLower, rate)
}

// +checklocks:t.mu
func (t *trace) setOtelProbabilityLocked(traceIDLower uint64, rate float64) {
	if rate <= 0 {
		// A rate-0 decision is a drop with no representable threshold. Clear any
		// previously derived local (rv, th) so a re-sample (e.g. a trace rule with
		// sample_rate:0 applied after an earlier agent-rate decision) can't leave a
		// stale threshold to be injected. Upstream-decided values are preserved.
		t.clearOtelProbabilityLocked()
		return
	}
	if t.otel == nil {
		t.otel = &otelTraceState{}
	} else if t.otel.hasUpstreamDecision {
		return
	}
	rv := deriveOtelRV(traceIDLower)
	th := deriveOtelTH(rate)
	// DD decides keep/drop on the full 64-bit hash, but rv/th carry only 56 bits.
	// On the rare boundary trace IDs where that truncation would flip a
	// downstream reader's (rv >= th) decision, nudge rv (never th) so it
	// reproduces DD's exact keep/drop. rv moves by at most one step.
	if sampledByRate(traceIDLower, rate) {
		if rv < th {
			rv = th
		}
	} else if th > 0 && rv >= th { // th == 0 (rate ~= 1) has no drop to represent
		rv = th - 1
	}
	t.otel.rv = &rv
	t.otel.th = &th
}

// clearOtelProbability erases a locally-derived (rv, th) pair for a
// non-probability decision (force-keep or a rate-limiter-caused drop). Values
// from an upstream decision are left untouched so an upstream rv is still forwarded.
func (t *trace) clearOtelProbability() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.clearOtelProbabilityLocked()
}

// +checklocks:t.mu
func (t *trace) clearOtelProbabilityLocked() {
	if t.otel == nil || t.otel.hasUpstreamDecision {
		return
	}
	t.otel.rv = nil
	t.otel.th = nil
}

// otelTracestate returns the resolved OTel sampling state for injection under a
// single lock: rv/th for the sampling decision (a nil rv or th must not be
// emitted) and any inherited non-rv/th sub-keys to re-emit verbatim (empty when
// none were inherited).
func (t *trace) otelTracestate() (rv, th *uint64, unknown string) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if t.otel == nil {
		return nil, nil, ""
	}
	return t.otel.rv, t.otel.th, t.otel.unknown
}

const defaultTraceStartSize = 10

var (
	// traceStartSize is the initial size of our trace buffer,
	// by default we allocate for a handful of spans within the trace,
	// reasonable as span is actually way bigger, and avoids re-allocating
	// over and over. Could be fine-tuned at runtime.
	traceStartSize = defaultTraceStartSize
	traceMaxSize   = internalconfig.TraceMaxSize // +checklocksignore — package-level config knob, read under t.mu in trace.push; only ever mutated by tests, never concurrently with a running trace.
)

// samplingPriorityCache holds pre-allocated pointers for the four standard
// sampling priority values defined in ddtrace/ext/priority.go:
//
//	index 0 → -1 (ext.PriorityUserReject)
//	index 1 →  0 (ext.PriorityAutoReject)
//	index 2 →  1 (ext.PriorityAutoKeep)
//	index 3 →  2 (ext.PriorityUserKeep)
//
// Caching these avoids a heap allocation on every call to
// setSamplingPriorityLockedWithForce, which is on the hot path.
var samplingPriorityCache = func() [4]*float64 {
	var c [4]*float64
	for i := range c {
		v := float64(i - 1) // -1, 0, 1, 2
		c[i] = &v
	}
	return c
}()

// samplingPriorityPtr returns a *float64 for p without allocating for the
// standard priority values (ext.PriorityUserReject through ext.PriorityUserKeep);
// for any other value it allocates a new one.
func samplingPriorityPtr(p int) *float64 {
	if p >= -1 && p <= 2 {
		return samplingPriorityCache[p+1]
	}
	v := float64(p)
	return &v
}

// initTrace initializes a freshly zeroed trace's span slice.
// +checklocksignore — Initialization time, trace not yet shared.
func initTrace(t *trace) {
	if traceStartSize <= len(t.initialSpans) {
		t.spans = t.initialSpans[:0:traceStartSize]
	} else {
		t.spans = make([]*Span, 0, traceStartSize)
	}
}

// newTrace creates a new trace using the given callback which will be called
// upon completion of the trace.
// +checklocksignore — Initialization time, trace not yet shared.
func newTrace() *trace {
	t := &trace{}
	initTrace(t)
	return t
}

// samplingPriority returns the sampling priority of the trace, if set.
// This is safe to call without holding t.mu because priority is an atomic pointer.
func (t *trace) samplingPriority() (p int, ok bool) {
	priority := t.priority.Load() // +checklocksignore
	if priority == nil {
		return 0, false
	}
	return int(*priority), true
}

// setSamplingPriority sets the sampling priority and the decision maker
// and returns true if it was modified.
func (t *trace) setSamplingPriority(p int, sampler samplernames.SamplerName) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.setSamplingPriorityLocked(p, sampler)
}

// forceSetSamplingPriority forces the sampling priority and the decision maker
// and returns true if it was modified.
func (t *trace) forceSetSamplingPriority(p int, sampler samplernames.SamplerName) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.setSamplingPriorityLockedWithForce(p, sampler, true)
}

func (t *trace) keep() {
	atomic.CompareAndSwapUint32((*uint32)(&t.samplingDecision), uint32(decisionNone), uint32(decisionKeep))
}

func (t *trace) drop() {
	atomic.CompareAndSwapUint32((*uint32)(&t.samplingDecision), uint32(decisionNone), uint32(decisionDrop))
}

func (t *trace) setTag(key, value string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.setTagLocked(key, value)
}

// +checklocks:t.mu
func (t *trace) setTagLocked(key, value string) {
	assert.RWMutexLocked(&t.mu)
	if t.tags == nil {
		t.tags = make(map[string]string, 1)
	}
	t.tags[key] = value
}

// setSamplingPriority sets the sampling priority and the decision maker
// and returns true if it was modified.
//
// The force parameter is used to bypass the locked sampling decision check
// when setting the sampling priority. This is used to apply a manual keep or drop decision.
// +checklocks:t.mu
func (t *trace) setSamplingPriorityLockedWithForce(p int, sampler samplernames.SamplerName, force bool) bool {
	assert.RWMutexLocked(&t.mu)
	if t.locked && !force {
		return false
	}

	// A manual or AppSec force-keep is not a probability decision, so erase the
	// OTel threshold rather than encode a fabricated rate. An upstream rv is still
	// forwarded (it describes upstream's randomness); a locally-derived rv has no
	// meaning without its threshold, so it is dropped too.
	if t.otel != nil && (sampler == samplernames.Manual || sampler == samplernames.AppSec) {
		t.otel.th = nil
		if !t.otel.hasUpstreamDecision {
			t.otel.rv = nil
		}
	}

	old := t.priority.Load() // +checklocksignore
	updatedPriority := old == nil || *old != float64(p)

	t.priority.Store(samplingPriorityPtr(p)) // +checklocksignore
	curDM := t.propagatingTag(keyDecisionMaker)
	existed := curDM != ""
	if p > 0 && sampler != samplernames.Unknown {
		// We have a positive priority and the sampling mechanism isn't set.
		// Send nothing when sampler is `Unknown` for RFC compliance.
		// If a global sampling rate is set, it was always applied first. And this call can be
		// triggered again by applying a rule sampler. The sampling priority will be the same, but
		// the decision maker will be different. So we compare the decision makers as well.
		// Note that once global rate sampling is deprecated, we no longer need to compare
		// the DMs. Sampling priority is sufficient to distinguish a change in DM.
		dm := sampler.DecisionMaker()
		updatedDM := !existed || dm != curDM
		if updatedDM {
			t.setPropagatingTagLocked(keyDecisionMaker, dm)
			return true
		}
	}
	if p <= 0 && existed {
		t.unsetPropagatingTagLocked(keyDecisionMaker)
	}

	return updatedPriority
}

// +checklocks:t.mu
func (t *trace) setSamplingPriorityLocked(p int, sampler samplernames.SamplerName) bool {
	assert.RWMutexLocked(&t.mu)
	return t.setSamplingPriorityLockedWithForce(p, sampler, false)
}

func (t *trace) isLocked() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.locked
}

func (t *trace) setLocked(locked bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.locked = locked
}

// isFlushed reports whether the trace was fully flushed. A nil trace is never flushed.
func (t *trace) isFlushed() bool {
	if t == nil {
		return false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.flushed
}

// push pushes a new span into the trace. If the buffer is full, it returns
// a errBufferFull error.
// +checklocksignore — Reads sp.metrics during initialization; span not yet shared.
func (t *trace) push(sp *Span) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.full {
		return
	}
	tr := getGlobalTracer()
	if len(t.spans) >= traceMaxSize {
		// capacity is reached, we will not be able to complete this trace.
		t.full = true
		t.spans = nil // allow our spans to be collected by GC.
		// Preserve initialSpans if an earlier full flush transferred its
		// ownership to finalChunk. The worker or drop path clears it instead.
		if !t.finalChunkUsed {
			clear(t.initialSpans[:]) // drop inline references to spans.
		}
		t.closeLLMObsSpans()
		log.Error("trace buffer full (%d spans), dropping trace", traceMaxSize) //errtrack:ignore per-span capacity limit
		if tr != nil {
			tracerstats.Signal(tracerstats.TracesDropped, 1)
		}
		return
	}
	if v, ok := sp.metrics[keySamplingPriority]; ok {
		t.setSamplingPriorityLocked(int(v), samplernames.Unknown)
	}
	wasInline := !t.finalChunkUsed && len(t.spans) > 0 && len(t.spans) == cap(t.spans) && &t.spans[0] == &t.initialSpans[0]
	t.spans = append(t.spans, sp)
	if wasInline {
		clear(t.initialSpans[:])
	}
	if tr != nil {
		tracerstats.Signal(tracerstats.SpanStarted, 1)
	}
}

// setTraceTagsLocked sets all "trace level" tags on the provided span
// t must already be read-locked (t.mu.RLock held by caller).
// +checklocksread:t.mu
// +checklocks:s.mu
func (t *trace) setTraceTagsLocked(s *Span) {
	assert.RWMutexRLocked(&t.mu)
	assert.RWMutexLocked(&s.mu)
	for k, v := range t.tags {
		s.setMetaLocked(k, v)
	}
	for k, v := range t.loadPropagatingTags() {
		s.setMetaLocked(k, v)
	}
	updateTracerGitMetadataTags(s)
	if s.context != nil && s.context.traceID.HasUpper() {
		s.setMetaLocked(keyTraceID128, s.context.traceID.UpperHex())
	}
	if pTags := processtags.GlobalTags().String(); pTags != "" {
		s.setMetaLocked(keyProcessTags, pTags)
	}
	// OTLP exports declare keySDKOTLPExport=true on the resource instead.
	// otlpExportMode is set once at startup, only when the OTLP trace writer is selected.
	if tr, ok := getGlobalTracer().(*tracer); ok && !tr.otlpExportMode {
		s.setMetaLocked(keySDKOTLPExport, "false")
	}
}

// updateTracerGitMetadataTags updates the tracer git metadata tags on the given span.
// +checklocks:s.mu
func updateTracerGitMetadataTags(s *Span) {
	assert.RWMutexLocked(&s.mu)
	gitMetadataTags := sharedinternal.GetGitMetadataTags()
	for ix := range sharedinternal.TracerGitMetadataKeys {
		pair := sharedinternal.TracerGitMetadataKeys[ix]
		src, dst := pair[0], pair[1]
		if v := gitMetadataTags[src]; v != "" {
			s.setMetaLocked(dst, v)
		}
	}
}

// finishedOneLocked acknowledges that another span in the trace has finished, and checks
// if the trace is complete, in which case it calls the onFinish function. It uses
// the given priority, if non-nil, to mark the root span. This also will trigger a partial flush
// if enabled and the total number of finished spans is greater than or equal to the partial flush limit.
//
// Lock ordering: span.mu -> trace.mu. The caller holds s.mu. This function acquires t.mu.
// Invariant: The caller MUST hold s.mu.
// +checklocksignore — Caller holds s.mu (cross-struct lock; checklocks can't verify through SpanContext.finish indirection).
func (t *trace) finishedOneLocked(s *Span) {
	assert.RWMutexLocked(&s.mu)

	t.mu.Lock()
	if t.full {
		// capacity has been reached, the buffer is no longer tracking
		// all the spans in the trace, so the below conditions will not
		// be accurate and would trigger a pre-mature flush, exposing us
		// to a race condition where spans can be modified while flushing.
		//
		// TODO(partialFlush): should we do a partial flush in this scenario?
		if tr, ok := concreteTracerForLockedTrace(getGlobalTracer(), t, s.spanType).(*tracer); ok {
			tr.computeOversizedSpanStats(s)
		}
		t.mu.Unlock()
		return
	}
	if s.finished {
		t.mu.Unlock()
		return
	}
	s.finished = true
	t.finished++

	tr := concreteTracerForLockedTrace(getGlobalTracer(), t, s.spanType)
	if tr == nil {
		t.mu.Unlock()
		return
	}
	tc := tr.TracerConf()
	setPeerService(s, tc)

	// attach the _dd.base_service tag only when the globally configured service name is different from the
	// span service name.
	if s.service != "" && tc.ServiceTag != "" && !strings.EqualFold(s.service, tc.ServiceTag) {
		s.setMetaLocked(keyBaseService, tc.ServiceTag)
	}
	priority := t.priority.Load()
	if s.isTraceRoot && priority != nil {
		// after the root has finished we lock down the priority;
		// we won't be able to make changes to a span after finishing
		// without causing a race condition.
		s.setMetricLocked(keySamplingPriority, *priority)
		t.locked = true
	}
	if len(t.spans) > 0 && s == t.spans[0] {
		// first span in chunk finished, lock down the tags
		//
		// TODO(barbayar): make sure this doesn't happen in vain when switching to
		// the new wire format. We won't need to set the tags on the first span
		// in the chunk there.
		t.setTraceTagsLocked(s)
	}
	if realTracer, ok := tr.(*tracer); ok {
		realTracer.computeSpanStats(t, s)
	} else {
		s.statSpan = nil
	}

	// This is here to support the mocktracer. It would be nice to be able to not do this.
	// We need to track when any single span is finished.
	if mtr, ok := tr.(interface{ FinishSpan(*Span) }); ok {
		mtr.FinishSpan(s)
	}

	// Full flush: all spans finished
	if len(t.spans) == t.finished {
		spans := t.spans
		spansToRelease := spans
		// When partial flushing already sent the root, both chunks share
		// ownership through deferredRoot so the root is released only after
		// both chunks finish processing. Otherwise, this chunk publishes and
		// releases the root when it contains the trace root.
		var publishRoot, deferredRoot *trace
		if t.rootFlushed {
			t.rootFlushed = false
			deferredRoot = t
		} else if hasTraceRoot(spans) {
			publishRoot = t
		}
		willSend := decisionKeep == samplingDecision(atomic.LoadUint32((*uint32)(&t.samplingDecision)))
		// t.filterReject is guarded by t.mu, so capture it before unlocking below.
		// The root has finished by full flush, so its decision is set.
		filterRejected := t.filterReject
		// A context kept after the root finished can start and finish more spans,
		// each in its own full flush, so their LLMObs entries are removed here too.
		t.forgetLLMObsSpans(spans)
		t.spans = nil
		t.finished = 0 // important, because a buffer can be used for several flushes
		var ch *chunk
		if !t.finalChunkUsed {
			t.finalChunkUsed = true
			t.finalChunk = chunk{spans: spans, willSend: willSend, spansToRelease: spansToRelease, filterRejected: filterRejected, publishRoot: publishRoot, deferredRoot: deferredRoot}
			ch = &t.finalChunk
		} else {
			ch = &chunk{spans: spans, willSend: willSend, spansToRelease: spansToRelease, filterRejected: filterRejected, publishRoot: publishRoot, deferredRoot: deferredRoot}
		}
		t.mu.Unlock()
		submitChunkWithTracer(tr, ch)
		return
	}

	doPartialFlush := tc.PartialFlush && t.finished >= tc.PartialFlushMinSpans
	if !doPartialFlush {
		t.mu.Unlock()
		// The trace hasn't completed and partial flushing will not occur
		return
	}

	// --- Partial flush path ---
	log.Debug("Partial flush triggered with %d finished spans", t.finished)
	telemetry.Count(telemetry.NamespaceTracers, "trace_partial_flush.count", []string{"reason:large_trace"}).Submit(1)

	// Partition spans in-place: finished spans go to finishedSpans, unfinished
	// spans are compacted to the front of t.spans. This avoids a separate
	// leftoverSpans allocation on every partial flush trigger.
	originalFirst := t.spans[0]
	finishedSpans := make([]*Span, 0, t.finished)
	leftIdx := 0
	for _, s2 := range t.spans {
		if s2.finished {
			finishedSpans = append(finishedSpans, s2)
		} else {
			t.spans[leftIdx] = s2
			leftIdx++
		}
	}

	telemetry.Distribution(telemetry.NamespaceTracers, "trace_partial_flush.spans_closed", nil).Submit(float64(len(finishedSpans)))
	telemetry.Distribution(telemetry.NamespaceTracers, "trace_partial_flush.spans_remaining", nil).Submit(float64(leftIdx))

	// #incident-46344 -- the first span in the chunk (fSpan) may differ from the
	// span being finished; the chunk-level metrics and tags are set on it below.
	// See the locking note before that update for the span.mu/fSpan.mu ordering.
	fSpan := finishedSpans[0]
	finishingSpanIsFirstInChunk := s == fSpan
	needsFirstSpanTags := s != originalFirst
	willSend := decisionKeep == samplingDecision(atomic.LoadUint32((*uint32)(&t.samplingDecision)))
	spansToRelease := finishedSpans
	var deferredRoot *trace
	if t.root.Load() != nil {
		for i, s2 := range finishedSpans {
			if s2.isTraceRoot {
				t.rootFlushed = true
				t.rootPendingChunks.Store(2)
				deferredRoot = t
				// Allocate a non-nil slice even when len(finishedSpans) == 1 so
				// chunk.releasableSpans() does not fall back to c.spans and
				// release the root early.
				spansToRelease = make([]*Span, 0, len(finishedSpans)-1)
				spansToRelease = append(spansToRelease, finishedSpans[:i]...)
				spansToRelease = append(spansToRelease, finishedSpans[i+1:]...)
				break
			}
		}
	}
	// t.filterReject stays false until the root finishes, so this passes pre-root
	// partial-flush chunks through unfiltered and applies the root's decision once
	// it is known — same as the full-flush path above.
	filterRejected := t.filterReject

	t.forgetLLMObsSpans(finishedSpans)

	// Update trace state and release lock BEFORE acquiring fSpan lock
	// Clear the tail so the GC can collect the flushed spans; without this the
	// backing array retains pointers past len(t.spans) and keeps them alive.
	clear(t.spans[leftIdx:])
	t.spans = t.spans[:leftIdx]
	t.finished = 0 // important, because a buffer can be used for several flushes
	t.mu.Unlock()

	// Set sampling priority and trace-level tags on the first span in the chunk.
	//
	// When fSpan != s, fSpan is a different span of the same lock class as s.
	// We must not hold s.mu while locking fSpan.mu: nesting two Span.mu in
	// inconsistent order across goroutines is a deadlock cycle (and fSpan may
	// still be inside its own finish() -> tracer.submit, reading its meta/metrics
	// under fSpan.mu, so the lock is load-bearing, not vestigial). Release s.mu
	// around the fSpan update, then re-lock it before submitChunkWithTracer: the
	// re-lock is required because Span.clear() acquires s.mu to serialize after
	// finish()'s deferred unlock, and the channel send inside the submit must
	// happen while s.mu is still held.
	//
	// When fSpan == s, the caller's s.mu is already held and is the right lock.
	if !finishingSpanIsFirstInChunk {
		s.mu.Unlock()
		fSpan.mu.Lock()
	}
	if priority != nil {
		fSpan.setMetricLocked(keySamplingPriority, *priority)
	}
	if needsFirstSpanTags {
		t.mu.RLock()
		t.setTraceTagsLocked(fSpan)
		t.mu.RUnlock()
		// recompute stats after trace tags propagation
		if realTracer, ok := tr.(*tracer); ok && fSpan.statSpan != nil {
			fSpan.statSpan, _ = realTracer.stats.newTracerStatSpan(fSpan, realTracer.obfuscator)
		}
	}
	if !finishingSpanIsFirstInChunk {
		fSpan.mu.Unlock()
		s.mu.Lock()
	}

	submitChunkWithTracer(tr, &chunk{spans: finishedSpans, willSend: willSend, spansToRelease: spansToRelease, filterRejected: filterRejected, deferredRoot: deferredRoot})
}

// submitChunkWithTracer submits a finished chunk when tr is backed by the real tracer.
func submitChunkWithTracer(tr Tracer, c *chunk) {
	if t, ok := tr.(*tracer); ok {
		t.submitChunk(c)
		return
	}
	c.clear()
}

// setPeerService sets the peer.service, _dd.peer.service.source, and _dd.peer.service.remapped_from
// tags as applicable for the given span.
// s.mu must be held for writing.
// +checklocks:s.mu
func setPeerService(s *Span, tc TracerConf) {
	assert.RWMutexLocked(&s.mu)
	// val() is used: only specific non-empty values ("client", "producer") qualify as
	// outbound requests, so an unset and an explicitly-empty spanKind are both correctly
	// treated as non-outbound.
	spanKind, _ := s.meta.Get(ext.SpanKind)
	isOutboundRequest := spanKind == ext.SpanKindClient || spanKind == ext.SpanKindProducer

	if s.meta.Has(ext.PeerService) { // peer.service already set on the span
		s.setMetaLocked(keyPeerServiceSource, ext.PeerService)
	} else if isServerless(tc) {
		// Set peerService only in outbound Lambda requests
		if isOutboundRequest {
			if ps := deriveAWSPeerService(&s.meta); ps != "" {
				s.setMetaLocked(ext.PeerService, ps)
				s.setMetaLocked(keyPeerServiceSource, ext.PeerService)
			} else {
				log.Debug("Unable to set peer.service tag for serverless span %q", s.name)
			}
		}
	} else { // no peer.service currently set
		shouldSetDefaultPeerService := isOutboundRequest && tc.PeerServiceDefaults
		if !shouldSetDefaultPeerService {
			return
		}
		source := setPeerServiceFromSource(s)
		if source == "" {
			log.Debug("No source tag value could be found for span %q, peer.service not set", s.name)
			return
		}
		s.setMetaLocked(keyPeerServiceSource, source)
	}
	// Overwrite existing peer.service value if remapped by the user
	if len(tc.PeerServiceMappings) > 0 {
		ps, _ := s.meta.Get(ext.PeerService)
		if to, ok := tc.PeerServiceMappings[ps]; ok {
			s.setMetaLocked(keyPeerServiceRemappedFrom, ps)
			s.setMetaLocked(ext.PeerService, to)
		}
	}
}

/*
checks if we are in a serverless environment

TODO add checks for Azure functions and other serverless environments
*/
func isServerless(tc TracerConf) bool {
	return tc.isLambdaFunction
}

/*
deriveAWSPeerService returns the host name of the
outbound aws service call based on the span metadata,
or an empty string if it cannot be determined.

The mapping is as follows:
  - eventbridge: events.<region>.amazonaws.com
  - sqs:         sqs.<region>.amazonaws.com
  - sns:         sns.<region>.amazonaws.com
  - kinesis:     kinesis.<region>.amazonaws.com
  - dynamodb:    dynamodb.<region>.amazonaws.com
  - s3:          <bucket>.s3.<region>.amazonaws.com (if Bucket param present)
    s3.<region>.amazonaws.com          (otherwise)
*/
func deriveAWSPeerService(sm *traceinternal.SpanMeta) string {
	service, ok := sm.Get(ext.AWSService)
	if !ok {
		return ""
	}
	region, ok := sm.Get(ext.AWSRegion)
	if !ok {
		return ""
	}

	s := strings.ToLower(service)
	switch s {
	case "s3":
		if bucket, ok := sm.Get(ext.S3BucketName); ok {
			return bucket + ".s3." + region + ".amazonaws.com"
		}
		return "s3." + region + ".amazonaws.com"
	case "eventbridge":
		return "events." + region + ".amazonaws.com"
	case "sqs", "sns", "dynamodb", "kinesis":
		return s + "." + region + ".amazonaws.com"
	}
	return ""
}

// hasMetaKeyLocked checks if a key exists in the span's meta map.
// s.mu must be held for reading.
// +checklocks:s.mu
func (s *Span) hasMetaKeyLocked(tag string) bool {
	assert.RWMutexLocked(&s.mu)
	return s.meta.Has(tag)
}

// setPeerServiceFromSource sets peer.service from the sources determined
// by the tags on the span. It returns the source tag name that it used for
// the peer.service value, or the empty string if no valid source tag was available.
// s.mu must be held for writing.
// +checklocks:s.mu
func setPeerServiceFromSource(s *Span) string {
	assert.RWMutexLocked(&s.mu)
	var sources []string
	useTargetHost := true
	dbSys, _ := s.meta.Get(ext.DBSystem)
	switch {
	// order of the cases and their sources matters here. These are in priority order (highest to lowest)
	case s.hasMetaKeyLocked("aws_service"):
		sources = []string{
			"queuename",
			"topicname",
			"streamname",
			"tablename",
			"bucketname",
		}
	case dbSys == ext.DBSystemCassandra:
		sources = []string{
			ext.CassandraContactPoints,
		}
		useTargetHost = false
	case s.hasMetaKeyLocked(ext.DBSystem):
		sources = []string{
			ext.DBName,
			ext.DBInstance,
		}
	case s.hasMetaKeyLocked(ext.MessagingSystem):
		sources = []string{
			ext.KafkaBootstrapServers,
		}
	case s.hasMetaKeyLocked(ext.RPCSystem):
		sources = []string{
			ext.RPCService,
		}
	}
	// network destination tags will be used as fallback unless there are higher priority sources already set.
	if useTargetHost {
		sources = append(sources, []string{
			ext.NetworkDestinationName,
			ext.PeerHostname,
			ext.TargetHost,
		}...)
	}
	for _, source := range sources {
		if val, ok := s.meta.Get(source); ok {
			s.setMetaLocked(ext.PeerService, val)
			return source
		}
	}
	return ""
}

const hexEncodingDigits = "0123456789abcdef"

// hexEncodePadded writes u as lowercase hex, left-padded with '0' up to padding
// digits, ending at the last byte of buf, and returns the index of the first
// digit. len(buf) must be at least max(padding, number of hex digits of u).
func hexEncodePadded(buf []byte, u uint64, padding int) int {
	// Because printing is easier right-to-left: format u into buf, ending at buf[i].
	i := len(buf)
	// Always write at least one digit, so that u == 0 is encoded as "0".
	for {
		i--
		buf[i] = hexEncodingDigits[u&0xF]
		u >>= 4
		if u == 0 {
			break
		}
	}
	for i > 0 && padding > len(buf)-i {
		i--
		buf[i] = '0'
	}
	return i
}

// spanIDHexEncoded returns the hex encoded string of the given span ID `u`
// with the given padding.
//
// Code is borrowed from `fmt.fmtInteger` in the standard library.
func spanIDHexEncoded(u uint64, padding int) string {
	// The allocated intbuf with a capacity of 68 bytes
	// is large enough for integer formatting.
	var intbuf [68]byte
	buf := intbuf[0:]
	if padding > 68 {
		buf = make([]byte, padding)
	}
	return string(buf[hexEncodePadded(buf, u, padding):])
}
