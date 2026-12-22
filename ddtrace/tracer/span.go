// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

//msgp:ignore spanSnapshot
//go:generate go run github.com/tinylib/msgp -unexported -marshal=false -o=span_msgp.go -tests=false
//go:generate go run ../../scripts/msgp_span_meta_omitempty.go -file span_msgp.go
//go:generate go run ../../scripts/msgp_checklocks_ignore.go -type Span -file span_msgp.go

package tracer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"reflect"
	"runtime"
	"runtime/pprof"
	rt "runtime/trace"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	traceinternal "github.com/DataDog/dd-trace-go/v2/ddtrace/tracer/internal"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/errortrace"
	sharedinternal "github.com/DataDog/dd-trace-go/v2/internal"
	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/env"
	"github.com/DataDog/dd-trace-go/v2/internal/globalconfig"
	illmobs "github.com/DataDog/dd-trace-go/v2/internal/llmobs"
	"github.com/DataDog/dd-trace-go/v2/internal/locking"
	"github.com/DataDog/dd-trace-go/v2/internal/locking/assert"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	iof "github.com/DataDog/dd-trace-go/v2/internal/openfeature"
	"github.com/DataDog/dd-trace-go/v2/internal/samplernames"
	"github.com/DataDog/dd-trace-go/v2/internal/samplingrules"
	"github.com/DataDog/dd-trace-go/v2/internal/stacktrace"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
	telemetrylog "github.com/DataDog/dd-trace-go/v2/internal/telemetry/log"
	"github.com/DataDog/dd-trace-go/v2/internal/traceprof"

	"github.com/tinylib/msgp/msgp"

	"golang.org/x/xerrors"

	"github.com/DataDog/datadog-agent/pkg/obfuscate"
)

type (
	// spanList implements msgp.Encodable on top of a slice of spans.
	spanList []*Span

	// spanLists implements msgp.Decodable on top of a slice of spanList.
	// This type is only used in tests.
	spanLists []spanList
)

var (
	_ msgp.Encodable = (*spanList)(nil)
	_ msgp.Decodable = (*spanLists)(nil)
)

// errorConfig holds customization options for setting error tags.
type errorConfig struct {
	noDebugStack bool
	stackFrames  uint
	stackSkip    uint
}

// AsMap places tags and span properties into a map and returns it.
//
// Note that this is not performant, nor are spans guaranteed to have all of their
// properties set at any time during normal operation! This is used for testing only,
// and should not be used in non-test code, or you may run into performance or other
// issues.
// +checklocksignore — Test-only, not safe for concurrent use.
func (s *Span) AsMap() map[string]any {
	m := make(map[string]any)
	if s == nil {
		return m
	}
	m[ext.SpanName] = s.name
	m[ext.ServiceName] = s.service
	m[ext.ResourceName] = s.resource
	m[ext.SpanType] = s.spanType
	m[ext.MapSpanStart] = s.start
	m[ext.MapSpanDuration] = s.duration
	for k, v := range s.meta.All() {
		m[k] = v
	}
	for k, v := range s.metrics {
		m[k] = v
	}
	maps.Copy(m, s.metaStruct)
	m[ext.MapSpanID] = s.spanID
	m[ext.MapSpanTraceID] = s.traceID
	m[ext.MapSpanParentID] = s.parentID
	m[ext.MapSpanError] = s.error
	if events := s.spanEventsAsJSONString(); events != "" {
		m[ext.MapSpanEvents] = events
	}
	return m
}

// +checklocksignore — Called from AsMap (test-only, not concurrent).
func (s *Span) spanEventsAsJSONString() string {
	if !s.supportsEvents {
		v, _ := s.meta.Get("events")
		return v
	}
	if s.spanEvents == nil {
		return ""
	}
	events, err := json.Marshal(s.spanEvents)
	if err != nil {
		log.Error("failed to marshal span events: %s", err.Error()) //errtrack:ignore unsupported user-provided span event value
		return ""
	}
	return string(events)
}

// Span represents a computation. Callers must call Finish when a Span is
// complete to ensure it's submitted.
type Span struct {
	// guards below fields
	mu locking.RWMutex `msg:"-"`

	// +checklocks:mu
	name string `msg:"name"` // operation name
	// +checklocks:mu
	service string `msg:"service"` // service name (i.e. "grpc.server", "http.request")
	// +checklocks:mu
	resource string `msg:"resource"` // resource name (i.e. "/user?id=123", "SELECT * FROM users")
	// +checklocks:mu
	spanType string `msg:"type"` // protocol associated with the span (i.e. "web", "db", "cache")
	// +checklocks:mu
	start int64 `msg:"start"` // span start time expressed in nanoseconds since epoch
	// +checklocks:mu
	duration int64 `msg:"duration"` // duration of the span expressed in nanoseconds
	// +checklocks:mu
	// meta holds string metadata. Promoted attributes (env, version, component,
	// span.kind) live in meta.attrs and are excluded from meta.m; the custom
	// msgp codec merges both for wire encoding.
	meta traceinternal.SpanMeta `msg:"meta,omitempty"` // arbitrary map of metadata + promoted attrs
	// +checklocks:mu
	metaStruct metaStructMap `msg:"meta_struct,omitempty"` // arbitrary map of metadata with structured values
	// +checklocks:mu
	metrics map[string]float64 `msg:"metrics,omitempty"` // arbitrary map of numeric metrics
	// +checklocks:mu
	spanID uint64 `msg:"span_id"` // identifier of this span
	// +checklocks:mu
	traceID uint64 `msg:"trace_id"` // lower 64-bits of the root span identifier
	// +checklocks:mu
	parentID uint64 `msg:"parent_id"` // identifier of the span's direct parent
	// +checklocks:mu
	error int32 `msg:"error"` // error status of the span; 0 means no errors
	// +checklocks:mu
	spanLinks []SpanLink `msg:"span_links,omitempty"` // links to other spans
	// +checklocks:mu
	spanEvents []spanEvent `msg:"span_events,omitempty"` // events produced related to this span
	// +checklocks:mu
	statSpan *tracerStatSpan `msg:"-"`
	// +checklocks:mu
	ruleDecision samplingrules.Decision `msg:"-"`

	goExecTraced bool         `msg:"-"`
	noDebugStack bool         `msg:"-"` // disables debug stack traces
	context      *SpanContext `msg:"-"` // span propagation context
	// +checklocks:mu
	supportsEvents bool `msg:"-"` // whether the span supports native span events or not

	// +checklocks:mu
	finished bool `msg:"-"` // true if the span has been submitted to a tracer. Can only be read/modified if the trace is locked.
	// +checklocks:mu
	integration string `msg:"-"` // where the span was started from, such as a specific contrib or "manual"
	// +checklocks:mu
	serviceSource string `msg:"-"` // tracks the source of service name override; set to serviceSourceManual when SetTag overrides it
	// +checklocks:mu
	pprofCtxActive context.Context `msg:"-"` // contains pprof.WithLabel labels to tell the profiler more about this span

	// +checklocks:mu
	pprofCtxRestore context.Context `msg:"-"` // contains pprof.WithLabel labels of the parent span (if any) that need to be restored when this span finishes

	// +checklocks:mu
	taskEnd func() // ends execution tracer (runtime/trace) task, if started
}

func (s *Span) clear() {
	// Serialize after finish()'s deferred s.mu.Unlock(). The span may still
	// be inside finish() when the worker receives the chunk, because the
	// channel send happens before the deferred unlock. Acquiring the lock
	// here guarantees finish() has fully completed before we zero the struct.
	s.mu.Lock()
	// s.context is intentionally not nilled: Context() may still be called
	// after Finish(), and spanStart will reassign it on reuse.
	// clear() is called after traceWriter.add() encodes the span, so in-place
	// map clearing is safe — no concurrent encoder holds a reference.
	// TODO: we should cap large maps here.
	s.meta.Reset()
	clear(s.metrics)
	clear(s.metaStruct)
	s.name = ""
	s.service = ""
	s.resource = ""
	s.spanType = ""
	s.start = 0
	s.duration = 0
	s.spanID = 0
	s.traceID = 0
	s.parentID = 0
	s.error = 0
	s.spanLinks = nil
	s.spanEvents = nil
	s.statSpan = nil
	s.ruleDecision.Commit()
	s.goExecTraced = false
	s.noDebugStack = false
	s.finished = false
	s.integration = ""
	s.supportsEvents = false
	s.pprofCtxActive = nil
	s.pprofCtxRestore = nil
	s.taskEnd = nil
	// Always keep this unlock as the last line. If we ever introduce
	// code above that could panic, we should move it as deferred call
	// under s.mu.Lock().
	s.mu.Unlock()
}

// Context yields the SpanContext for this Span. Note that the return
// value of Context() is still valid after a call to Finish(). This is
// called the span context and it is different from Go's context.
func (s *Span) Context() *SpanContext {
	if s == nil {
		return nil
	}
	// Lock-free read: s.context is a single pointer word, only reassigned
	// during construction in spanStart. Taking s.mu.RLock() here would
	// self-deadlock when called transitively from Span.finish() via
	// mocktracer.FinishSpan inside s.context.finish().
	return s.context
}

type spanSnapshot struct {
	env           string
	version       string
	service       string
	serviceSource string
	peerService   string
	pprofCtx      context.Context
}

// +checklocksignore — Initialization time.
func (s *Span) spanSnapshot() spanSnapshot {
	var (
		env, _         = s.meta.Env()
		version, _     = s.meta.Version()
		peerService, _ = s.meta.Get(ext.PeerService)
	)
	return spanSnapshot{
		env:           env,
		version:       version,
		service:       s.service,
		serviceSource: s.serviceSource,
		peerService:   peerService,
		pprofCtx:      s.pprofCtxActive,
	}
}

// getSpanID concurrency safe reads the spanID field.
func (s *Span) getSpanID() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.spanID
}

// getResource concurrency safe reads the resource field.
func (s *Span) getResource() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.resource
}

// getAndRemoveMeta retrieves and removes metadata by key.
// Used by civisibility_tslv.go for test span level tag processing.
func (s *Span) getAndRemoveMeta(key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.meta.Get(key); ok {
		s.meta.Delete(key)
		delete(s.metrics, key)
		return v
	}
	return ""
}

// applyTraceRuleSampling applies trace rule sampling to the span.
// It sets the applied rate metric, evaluates Knuth rate-based sampling,
// applies rate limiting, and sets the appropriate sampling priority.
// If trace sampling is already decided, it reuses the existing decision and limiter rate.
// A nil rule uses the global rate path.
// Returns false if span is already finished, true otherwise.
func (s *Span) applyTraceRuleSampling(rule *SamplingRule, rate float64, sampler samplernames.SamplerName, limiter *samplingrules.RateLimiter, now time.Time, staged bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.finished {
		return false
	}

	if s.context == nil {
		return true
	}
	if s.context.trace == nil {
		s.context.trace = newTrace()
	}
	s.applyTraceRuleSamplingLocked(s.context.trace, rule, rate, sampler, limiter, now, staged)
	return true
}

// +checklocks:s.mu
func (s *Span) applyTraceRuleSamplingLocked(t *trace, rule *SamplingRule, rate float64, sampler samplernames.SamplerName, limiter *samplingrules.RateLimiter, now time.Time, staged bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	reuse := rule != nil && t.matchedSamplingRule == rule
	if t.locked || t.staged || reuse {
		if reuse {
			s.setMetricLocked(keyRulesSamplerAppliedRate, rate)
			delete(s.metrics, keySamplingPriorityRate)
			s.setMetaLocked(keyKnuthSamplingRate, formatKnuthSamplingRate(rate))
			if t.matchedLimiterRateSet {
				s.setMetricLocked(keyRulesSamplerLimiterRate, t.matchedLimiterRate)
			}
		}
		return
	}

	s.setMetricLocked(keyRulesSamplerAppliedRate, rate)
	delete(s.metrics, keySamplingPriorityRate)
	s.setMetaLocked(keyKnuthSamplingRate, formatKnuthSamplingRate(rate))

	var (
		priority       int
		limiterRate    float64
		limiterRateSet bool
		setOtel        bool
	)
	// A staged handoff may select a different rule. Share the root's
	// provisional draw across that handoff, but never refund an ordinary
	// (already committed) evaluation.
	provisional := staged && s.ruleDecision.From(limiter)
	if !provisional {
		s.ruleDecision.Commit()
	}
	if !sampledByRate(s.traceID, rate) {
		if provisional {
			s.ruleDecision.Cancel()
		}
		delete(s.metrics, keyRulesSamplerLimiterRate)
		priority = ext.PriorityUserReject
		setOtel = true
	} else if limiter == nil {
		priority = ext.PriorityUserKeep
		setOtel = true
	} else {
		if provisional {
			limiterRate = s.ruleDecision.EffectiveRate
		} else {
			s.ruleDecision, limiterRate = limiter.Decide(now)
		}
		limiterRateSet = true
		if s.ruleDecision.Allowed {
			priority = ext.PriorityUserKeep
			setOtel = true
		} else {
			// The Knuth rate would have kept this trace; the limiter is what dropped
			// it. That is a non-probability outcome, so erase any threshold rather
			// than encode the configured rate.
			priority = ext.PriorityUserReject
		}
	}

	s.setMetricLocked(keySamplingPriority, float64(priority))
	if t.setSamplingPriorityLocked(priority, sampler) {
		s.context.updated = true
	}
	if setOtel {
		t.setOtelProbabilityLocked(s.traceID, rate)
	} else {
		t.clearOtelProbabilityLocked()
	}
	if limiterRateSet {
		s.setMetricLocked(keyRulesSamplerLimiterRate, limiterRate)
	}
	t.matchedSamplingRule = rule
	t.matchedLimiterRate = limiterRate
	t.matchedLimiterRateSet = limiterRateSet
}

// applySingleSpanSamplingWithLock applies single-span sampling rule to the span with the lock held.
// Used by rules_sampler.go when applying single span sampling rules.
// The maxPerSecond parameter should be 0 if there's no rate limit for the rule.
// Note: This is called on finished spans during trace flushing, so we don't check s.finished.
func (s *Span) applySingleSpanSamplingWithLock(rate, maxPerSecond float64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.metrics, keySamplingPriorityRate)
	s.setMetricLocked(keySpanSamplingMechanism, float64(samplernames.SingleSpan))
	s.setMetricLocked(keySingleSpanSamplingRuleRate, rate)
	if maxPerSecond != 0 {
		s.setMetricLocked(keySingleSpanSamplingMPS, maxPerSecond)
	}
}

// debugInfo returns span information for debugging and logging.
// Used by test code for formatting span information.
func (s *Span) debugInfo() (name string, spanID, traceID uint64, integration string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	name = s.name
	spanID = s.spanID
	traceID = s.traceID
	if v, ok := s.meta.Get(ext.Component); ok {
		integration = v
	} else {
		integration = "manual"
	}
	return
}

// matchTagsForSampling checks if span tags match the sampling rule tag patterns.
// Used by rules_sampler.go for tag-based sampling rule matching.
// Returns true if all tag patterns match, false otherwise.
func (s *Span) matchTagsForSampling(tagPatterns map[string]func(string) bool) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for k, matchFunc := range tagPatterns {
		if v, ok := s.meta.Get(k); ok && matchFunc(v) {
			continue
		}
		if s.metrics != nil {
			if v, ok := s.metrics[k]; ok {
				// sampling on numbers with floating point is not supported,
				// thus 'math.Floor(v) != v'
				if math.Floor(v) == v {
					strVal := strconv.FormatFloat(v, 'g', -1, 64)
					if matchFunc(strVal) {
						continue
					}
				}
			}
		}
		// Tag pattern didn't match in either meta or metrics
		return false
	}
	return true
}

// SetBaggageItem sets a key/value pair as baggage on the span. Baggage items
// are propagated down to descendant spans and injected cross-process. Use with
// care as it adds extra load onto your tracing layer.
func (s *Span) SetBaggageItem(key, val string) {
	if s == nil {
		return
	}
	s.context.setBaggageItem(key, val)
}

// BaggageItem gets the value for a baggage item given its key. Returns the
// empty string if the value isn't found in this Span.
func (s *Span) BaggageItem(key string) string {
	if s == nil {
		return ""
	}
	return s.context.baggageItem(key)
}

// safeStringerValue safely calls v.String(), returning "<nil>" if it panics
// due to a nil pointer receiver. All other panics are re-raised.
func safeStringerValue(v fmt.Stringer, original any) (result string) {
	defer func() {
		if e := recover(); e != nil {
			if rv := reflect.ValueOf(original); rv.Kind() == reflect.Pointer && rv.IsNil() {
				result = "<nil>"
				return
			}
			panic(e)
		}
	}()
	return v.String()
}

// safeErrorMessage returns err.Error(). If Error panics, for example on a
// typed-nil pointer or a struct with a nil field, it returns a placeholder
// naming the error type, so the span lock is not left held and the trace is
// not lost. Unlike safeStringerValue, every panic is recovered on purpose: a
// re-raised panic would skip finishing the span, and the trace would be lost.
//
// The message is cloned because Error may return a view of a buffer the caller
// reuses (for example, a fiber.Error built from a zero-copy request value), and
// the span retains the message until it is encoded.
func safeErrorMessage(err error) (msg string) {
	defer func() {
		if recover() != nil {
			msg = fmt.Sprintf("<error message unavailable: %T.Error panicked>", err)
		}
	}()
	return strings.Clone(err.Error())
}

// safeWrappedTracerError returns the first *errortrace.TracerError in the
// chain of err, or nil. errors.AsType calls the Unwrap and As methods of the
// errors in the chain, so it returns nil when one of them panics.
func safeWrappedTracerError(err error) (traced *errortrace.TracerError) {
	defer func() {
		if recover() != nil {
			traced = nil
		}
	}()
	traced, _ = errors.AsType[*errortrace.TracerError](err)
	return traced
}

var wrapErrorType = reflect.TypeOf(fmt.Errorf("%w", errors.New("")))

// errorType returns the type of the first error in the chain of err that
// fmt.Errorf did not create with a single %w verb.
func errorType(err error) string {
	t := reflect.TypeOf(err)
	if t == nil {
		return ""
	}
	for t == wrapErrorType {
		if rv := reflect.ValueOf(err); rv.Kind() == reflect.Pointer && rv.IsNil() {
			break
		}
		inner := errors.Unwrap(err)
		if inner == nil {
			break
		}
		err, t = inner, reflect.TypeOf(inner)
	}
	return t.String()
}

// safeErrorDetails returns fmt.Sprintf("%+v", err). fmt recovers panics in
// Format, but re-panics when rendering the panic value itself panics. In that
// case it returns a placeholder naming the error type.
func safeErrorDetails(err error) (details string) {
	defer func() {
		if recover() != nil {
			details = fmt.Sprintf("<error details unavailable: %T formatting panicked>", err)
		}
	}()
	return fmt.Sprintf("%+v", err)
}

// safePanicMessage returns the error.message of a recovered panic value v. A
// runtime.Error keeps its own message through safeErrorMessage; any other
// value, other errors included, becomes a fixed "handler panicked", matching
// the message fasthttp records, because a panic value can carry request data
// or credentials that must not reach the span tags. error.type and the stack
// still identify the panic.
func safePanicMessage(v any) string {
	if err, ok := v.(runtime.Error); ok {
		return safeErrorMessage(err)
	}
	return "handler panicked"
}

// SetTag adds a set of key/value metadata to the span.
//
// String keys and values are retained and encoded after SetTag returns, so
// their bytes must not change afterwards. Copy strings that view reused
// buffers (for example, unsafe.String over a request buffer) before passing them.
func (s *Span) SetTag(key string, value any) {
	if s == nil {
		return
	}
	// Resolve the same mapping and service-specific version as at span
	// start before taking the span lock.
	var mainService, version string
	var globalVersion any
	var hasGlobalVersion bool
	if key == ext.KeyServiceSource {
		if override, ok := value.(sharedinternal.ServiceOverride); ok {
			if t, ok := concreteTracerForSpan(getGlobalTracer(), s).(*tracer); ok {
				cfg := t.config.internalConfig.SpanStartSnapshot()
				if override.Name == "" {
					override.Name = cfg.ServiceName
				}
				if mapped, ok := t.config.internalConfig.ServiceMapping(override.Name); ok {
					override.Name, override.Source = mapped, ext.ServiceSourceMapping
				}
				value = override
				if !cfg.UniversalVersion {
					mainService, version = cfg.ServiceName, cfg.Version
					globalVersion, hasGlobalVersion = cfg.GlobalTags[ext.Version]
				}
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	// A live integration override can cross a service boundary after
	// markChildTopLevel ran. Keep the span eligible for stats without
	// changing the top-level classification of an already running span.
	if key == ext.KeyServiceSource && !s.finished {
		if override, ok := value.(sharedinternal.ServiceOverride); ok && override.Name != s.service {
			if s.metrics[keyTopLevel] != 1 {
				s.setMetricLocked(keyMeasured, 1)
			}
			if version != "" {
				if override.Name == mainService {
					s.setMetaLocked(ext.Version, version)
				} else if current, _ := s.meta.Get(ext.Version); s.service == mainService && current == version {
					// The service version masked any global tag applied at start.
					s.meta.Delete(ext.Version)
					s.context.setSpanSnapshotMeta(ext.Version, "")
					if hasGlobalVersion {
						s.setTagLocked(ext.Version, globalVersion)
					}
				}
			}
		}
	}
	s.setTagLocked(key, value)
}

// SetMetaStruct adds a tag with the given key and value to the `meta_struct`
// field of the span if meta_struct export is available and returns true. If
// meta_struct is unavailable (unsupported by the agent or in OTLP export mode)
// or the receiver is nil, nothing is stored in the span and false is returned.
func (s *Span) SetMetaStruct(key string, value msgp.Marshaler) bool {
	if s == nil {
		return false
	}

	tracer, hasTracer := concreteTracerForSpan(getGlobalTracer(), s).(*tracer)
	if !hasTracer || !tracer.metaStructAvailable() {
		return false
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.setMetaStructLocked(key, value)
	return true
}

// setTags sets multiple tags on the span during initialization. It acquires
// the span lock internally and returns early without locking if tags is empty.
func (s *Span) setTags(tags map[string]any) {
	if len(tags) == 0 {
		return
	}
	// An explicit ext.ServiceName wins over a ServiceOverride under
	// ext.KeyServiceSource, so the result does not depend on map order (#5807).
	_, hasService := tags[ext.ServiceName]
	s.mu.Lock()
	for k, v := range tags {
		if k == ext.ServiceName {
			continue
		}
		if hasService && k == ext.KeyServiceSource {
			if _, ok := v.(sharedinternal.ServiceOverride); ok {
				continue
			}
		}
		s.setTagLocked(k, v)
	}
	if service, ok := tags[ext.ServiceName]; ok {
		s.setTagLocked(ext.ServiceName, service)
	}
	s.mu.Unlock()
}

// setTagLocked sets a tag on the span. This method assumes the span lock is already held.
// +checklocks:s.mu
func (s *Span) setTagLocked(key string, value any) {
	assert.RWMutexLocked(&s.mu)

	// We don't lock spans when flushing, so we could have a data race when
	// modifying a span as it's being flushed. This protects us against that
	// race, since spans are marked `finished` before we flush them.
	if s.finished {
		return
	}
	// To avoid dumping the memory address in case value is a pointer, we dereference it.
	// Any pointer value that is a pointer to a pointer will be dumped as a string.
	value = dereference(value)
	switch key {
	case ext.Error:
		if p, ok := value.(sharedinternal.PanicError); ok {
			s.setTagPanicLocked(p.Value, p.NoStack)
			return
		}
		s.setTagErrorLocked(value, errorConfig{
			noDebugStack: s.noDebugStack,
		})
		return
	case ext.ErrorNoStackTrace:
		if se, ok := value.(sharedinternal.StatusError); ok {
			if s.error != 0 {
				return
			}
			s.setTagErrorLocked(se.Err, errorConfig{
				noDebugStack: true,
			})
			if se.ErrorType != "" {
				s.setMetaLocked(ext.ErrorType, se.ErrorType)
			}
			return
		}
		s.setTagErrorLocked(value, errorConfig{
			noDebugStack: true,
		})
		return
	case ext.Component:
		integration, ok := value.(string)
		if ok {
			s.integration = integration
		}
	case ext.KeyServiceSource:
		if so, ok := value.(sharedinternal.ServiceOverride); ok {
			s.service = so.Name
			s.serviceSource = so.Source
			if s.context != nil {
				s.context.setSpanSnapshotService(so.Name, so.Source)
			}
			return
		}
	}
	if v, ok := value.(bool); ok {
		s.setTagBoolLocked(key, v)
		return
	}
	if v, ok := value.(string); ok {
		if key == ext.ResourceName && s.pprofCtxActive != nil && spanResourcePIISafe(s) && hasEndpointLabel(s.pprofCtxActive) {
			// If the user overrides the resource name for the span,
			// update the endpoint label for the runtime profilers.
			//
			// Only spans that already carry an endpoint label are updated:
			// AppSec also populates pprofCtxActive, and endpoint labels must
			// stay tied to endpoint profiling.
			//
			// We don't change s.pprofCtxRestore since that should
			// stay as the original parent span context regardless
			// of what we change at a lower level.
			s.pprofCtxActive = pprof.WithLabels(s.pprofCtxActive, pprof.Labels(traceprof.TraceEndpoint, v))
			pprof.SetGoroutineLabels(s.pprofCtxActive)
			if s.context != nil {
				s.context.setSpanSnapshotPPROFCtx(s.pprofCtxActive)
			}
		}
		s.setMetaLocked(key, v)
		return
	}
	if v, ok := sharedinternal.ToFloat64(value); ok {
		s.setMetricLocked(key, v)
		return
	}
	if v, ok := value.(fmt.Stringer); ok {
		s.setMetaLocked(key, safeStringerValue(v, value))
		return
	}

	if v, ok := value.([]byte); ok {
		s.setMetaLocked(key, string(v))
		return
	}

	if value != nil {
		// Arrays will be translated to dot notation. e.g.
		// {"myarr.0": "foo", "myarr.1": "bar"}
		// which will be displayed as an array in the UI.
		switch reflect.TypeOf(value).Kind() {
		case reflect.Slice:
			slice := reflect.ValueOf(value)
			for i := 0; i < slice.Len(); i++ {
				key := fmt.Sprintf("%s.%d", key, i)
				v := slice.Index(i)
				if num, ok := sharedinternal.ToFloat64(v.Interface()); ok {
					s.setMetricLocked(key, num)
				} else {
					s.setMetaLocked(key, fmt.Sprintf("%v", v))
				}
			}
			return
		}

		// Can be sent as messagepack in `meta_struct` instead of `meta`
		// reserved for internal use only
		if v, ok := value.(sharedinternal.MetaStructValue); ok {
			s.setMetaStructLocked(key, v.Value)
			return
		}

		// Support for v1 shim meta struct values (only _dd.stack uses this)
		if key == "_dd.stack" {
			s.setMetaStructLocked(key, value)
			return
		}

		// Add this trace source tag to propagating tags and to span tags
		// reserved for internal use only
		if v, ok := value.(sharedinternal.TraceSourceTagValue); ok {
			s.context.trace.setTraceSourcePropagatingTag(key, v.Value)
		}
	}

	// not numeric, not a string, not a fmt.Stringer, not a bool, and not an error
	s.setMetaLocked(key, fmt.Sprint(value))
}

// setSamplingPriority locks the span, then updates the sampling priority.
// It also updates the trace's sampling priority.
func (s *Span) setSamplingPriority(priority int, sampler samplernames.SamplerName) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setSamplingPriorityLocked(priority, sampler)
}

// root returns the root span of the span's trace. The return value shouldn't be
// nil as long as the root span is valid and not finished.
func (s *Span) Root() *Span {
	if s == nil {
		return nil
	}
	// Lock-free read for the same reason as Context(): avoids self-deadlock
	// when called transitively from Span.finish() via mocktracer.FinishSpan.
	ctx := s.context
	if ctx == nil {
		return nil
	}
	if ctx.trace == nil {
		return nil
	}
	return ctx.trace.root
}

// SetUser associates user information to the current trace which the
// provided span belongs to. The options can be used to tune which user
// bit of information gets monitored. In case of distributed traces,
// the user id can be propagated across traces using the WithPropagation() option.
// See https://docs.datadoghq.com/security_platform/application_security/setup_and_configure/?tab=set_user#add-user-information-to-traces
func (s *Span) SetUser(id string, opts ...UserMonitoringOption) {
	if s == nil {
		return
	}
	cfg := UserMonitoringConfig{
		Metadata: make(map[string]string),
	}
	for _, fn := range opts {
		fn(&cfg)
	}
	root := s.Root()
	trace := root.context.trace
	root.mu.Lock()
	defer root.mu.Unlock()

	// We don't lock spans when flushing, so we could have a data race when
	// modifying a span as it's being flushed. This protects us against that
	// race, since spans are marked `finished` before we flush them.
	if root.finished {
		return
	}
	if cfg.PropagateID {
		// Delete usr.id from the tags since _dd.p.usr.id takes precedence
		root.meta.Delete(keyUserID)
		idenc := base64.StdEncoding.EncodeToString([]byte(id))
		trace.setPropagatingTag(keyPropagatedUserID, idenc)
		s.context.updated = true
	} else {
		if trace.hasPropagatingTag(keyPropagatedUserID) {
			// Unset the propagated user ID so that a propagated user ID coming from upstream won't be propagated anymore.
			trace.unsetPropagatingTag(keyPropagatedUserID)
			s.context.updated = true
		}
		root.meta.Delete(keyPropagatedUserID)
	}

	usrData := map[string]string{
		keyUserID:        id,
		keyUserLogin:     cfg.Login,
		keyUserEmail:     cfg.Email,
		keyUserName:      cfg.Name,
		keyUserScope:     cfg.Scope,
		keyUserRole:      cfg.Role,
		keyUserSessionID: cfg.SessionID,
	}
	for k, v := range cfg.Metadata {
		usrData["usr."+k] = v
	}
	for k, v := range usrData {
		if v != "" {
			// setMeta is used since the span is already locked
			root.setMetaLocked(k, v)
		}
	}
}

// StartChild starts a new child span with the given operation name and options.
func (s *Span) StartChild(operationName string, opts ...StartSpanOption) *Span {
	if s == nil {
		return nil
	}
	opts = append(opts, ChildOf(s.Context()))
	return getGlobalTracer().StartSpan(operationName, opts...)
}

// setSamplingPriorityLocked updates the sampling priority.
// It also updates the trace's sampling priority.
// s.mu must be held for writing.
// +checklocks:s.mu
func (s *Span) setSamplingPriorityLocked(priority int, sampler samplernames.SamplerName) {
	assert.RWMutexLocked(&s.mu)
	// We don't lock spans when flushing, so we could have a data race when
	// modifying a span as it's being flushed. This protects us against that
	// race, since spans are marked `finished` before we flush them.
	if s.finished {
		return
	}
	s.setMetricLocked(keySamplingPriority, float64(priority))
	s.context.setSamplingPriority(priority, sampler)
}

// forceSetSamplingPriorityLocked updates the sampling priority.
// If the trace is locked, the sampling priority is forced to the given value.
//
// This function is should only be used when applying a manual keep or drop decision.
// s.mu must be held for writing.
// +checklocks:s.mu
func (s *Span) forceSetSamplingPriorityLocked(priority int, sampler samplernames.SamplerName) {
	assert.RWMutexLocked(&s.mu)
	// We don't lock spans when flushing, so we could have a data race when
	// modifying a span as it's being flushed. This protects us against that
	// race, since spans are marked `finished` before we flush them.
	if s.finished {
		return
	}
	// A manual drop during a staged root handoff supersedes the provisional
	// draw. Never refund a decision already propagated by another RPC.
	if root := s.Root(); priority == ext.PriorityUserReject && root != nil {
		if _, staged := s.context.trace.samplingLockedForInjection(false, false); staged {
			// A descendant can force the trace-wide drop. The provisional
			// draw belongs to the root, even when the tag does not.
			if root == s {
				s.cancelRuleDecisionLocked()
			} else {
				root.mu.Lock()
				root.cancelRuleDecisionLocked()
				root.mu.Unlock()
			}
		}
	}
	s.setMetricLocked(keySamplingPriority, float64(priority))
	s.context.forceSetSamplingPriority(priority, sampler)
}

// +checklocks:s.mu
func (s *Span) cancelRuleDecisionLocked() {
	if !s.finished {
		s.ruleDecision.Cancel()
		delete(s.metrics, keyRulesSamplerLimiterRate)
	}
}

// setErrorFlagLocked sets the error flag on the span and adjusts the trace error count.
// s.mu must be held for writing.
// +checklocks:s.mu
func (s *Span) setErrorFlagLocked(yes bool) {
	assert.RWMutexLocked(&s.mu)
	if yes {
		if s.error == 0 {
			// new error
			s.context.errors.Add(1)
		}
		s.error = 1
	} else {
		if s.error > 0 {
			// flip from active to inactive
			s.context.errors.Add(-1)
		}
		s.error = 0
	}
}

// setTagErrorLocked sets the error tag. It accounts for various valid scenarios.
// This method assumes the span lock is already held.
// +checklocks:s.mu
func (s *Span) setTagErrorLocked(value any, cfg errorConfig) {
	assert.RWMutexLocked(&s.mu)
	// We don't lock spans when flushing, so we could have a data race when
	// modifying a span as it's being flushed. This protects us against that
	// race, since spans are marked `finished` before we flush them.
	if s.finished {
		return
	}
	switch v := value.(type) {
	case bool:
		// bool value as per Opentracing spec.
		s.setErrorFlagLocked(v)
	case error:
		// if anyone sets an error value as the tag, be nice here
		// and provide all the benefits.
		s.setErrorFlagLocked(true)
		s.setMetaLocked(ext.ErrorMsg, safeErrorMessage(v))
		s.setMetaLocked(ext.ErrorType, errorType(v))
		if cfg.noDebugStack {
			return
		}
		// A TracerError holds the stack recorded where it was created. It is
		// not a fmt.Formatter, so %+v would print only its message.
		switch err := v.(type) {
		case *errortrace.TracerError:
			s.setMetaLocked(ext.ErrorStack, err.Format())
		case xerrors.Formatter, fmt.Formatter:
			s.setMetaLocked(ext.ErrorStack, safeErrorDetails(v))
		default:
			if traced := safeWrappedTracerError(v); traced != nil {
				s.setMetaLocked(ext.ErrorStack, traced.Format())
			}
		}
		handlingStack := takeStacktrace(cfg.stackFrames, cfg.stackSkip)
		s.setMetaLocked(ext.ErrorHandlingStack, handlingStack)
	case nil:
		// no error
		s.setErrorFlagLocked(false)
	default:
		// in all other cases, let's assume that setting this tag
		// is the result of an error.
		s.setErrorFlagLocked(true)
	}
}

// takeStacktrace takes a stack trace of maximum n entries, skipping the first skip entries.
// If n is 0, the default depth from internal/stacktrace is used.
// Uses the centralized internal/stacktrace implementation while preserving telemetry tracking.
func takeStacktrace(depth uint, skip uint) string {
	telemetry.Count(telemetry.NamespaceTracers, "errorstack.source", []string{"source:takeStacktrace"}).Submit(1)
	now := time.Now()
	defer func() {
		dur := float64(time.Since(now))
		telemetry.Distribution(telemetry.NamespaceTracers, "errorstack.duration", []string{"source:takeStacktrace"}).Submit(dur)
	}()

	// Keep Datadog frames in span error stack traces, but omit this wrapper on top
	// of the stacktrace package's own machinery.
	stack := stacktrace.SkipAndCaptureWithInternalFrames(int(depth), int(skip)+1)
	return stacktrace.Format(stack)
}

// setTagPanicLocked sets the value v of a recovered panic as the span error.
// +checklocks:s.mu
func (s *Span) setTagPanicLocked(v any, noStack bool) {
	assert.RWMutexLocked(&s.mu)
	s.setErrorFlagLocked(true)
	s.setMetaLocked(ext.ErrorMsg, safePanicMessage(v))
	s.setMetaLocked(ext.ErrorType, fmt.Sprintf("%T", v))
	if noStack || s.noDebugStack {
		return
	}
	stack := panicStack()
	s.setMetaLocked(ext.ErrorStack, stack)
	s.setMetaLocked(ext.ErrorHandlingStack, stack)
}

// panicStack returns the stack of the panicking goroutine, starting at the
// function that raised the first panic, or at the caller of RecordPanic
// outside of a panic.
func panicStack() string {
	// A capture keeps only the innermost and outermost frames of a stack
	// deeper than its depth, so the first runtime.gopanic boundary is located
	// before the reported stack is limited.
	stack := stacktrace.SkipAndCaptureWithInternalFrames(1024, 1)
	panicking := false
	for i, f := range slices.Backward(stack) {
		if f.Namespace == "runtime" && f.Function == "gopanic" {
			stack, panicking = stack[i+1:], true
			break
		}
	}
	for len(stack) > 0 && isPanicMachinery(stack[0].Namespace, panicking) {
		stack = stack[1:]
	}
	// Cap the reported stack at the default depth, like takeStacktrace.
	if len(stack) > 32 {
		stack = stack[:32]
	}
	return stacktrace.Format(stack)
}

func isPanicMachinery(pkg string, panicking bool) bool {
	if pkg == "runtime" || strings.HasPrefix(pkg, "internal/runtime/") {
		return true
	}
	return !panicking && (pkg == "github.com/DataDog/dd-trace-go/v2/ddtrace/tracer" ||
		pkg == "github.com/DataDog/dd-trace-go/v2/instrumentation/httptrace")
}

// setMeta sets a string tag during span initialization (before the span is published).
// This method should only be used during span construction in spanStart and StartSpan.
func (s *Span) setMeta(key, v string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setMetaLocked(key, v)
}

// setMetaLocked sets a string tag. This method assumes the span lock is already held.
// +checklocks:s.mu
func (s *Span) setMetaLocked(key, v string) {
	assert.RWMutexLocked(&s.mu)
	s.setMetaInit(key, v)
	if s.context != nil {
		s.context.setSpanSnapshotMeta(key, v)
	}
}

// setMetaInit sets a string tag without acquiring the lock and asserting the lock is held.
// +checklocksignore — Initialization time, span not yet shared.
func (s *Span) setMetaInit(key, v string) {
	delete(s.metrics, key)
	switch key {
	case ext.SpanName:
		s.name = v
	case ext.ServiceName:
		s.service = v
		s.serviceSource = serviceSourceManual
		if s.context != nil {
			s.context.setSpanSnapshotService(v, serviceSourceManual)
		}
	case ext.ResourceName:
		s.resource = v
	case ext.SpanType:
		s.spanType = v
	default:
		s.meta.Set(key, v)
	}
}

// setMetaStructLocked sets structured metadata. This method assumes the span lock is already held.
// +checklocks:s.mu
func (s *Span) setMetaStructLocked(key string, v any) {
	assert.RWMutexLocked(&s.mu)
	if s.metaStruct == nil {
		s.metaStruct = make(metaStructMap, 1)
	}
	if key == stacktrace.SpanKey {
		if current, ok := s.metaStruct[key]; ok {
			merged, err := stacktrace.MergeSpanValues(current, v)
			if err != nil {
				telemetrylog.Warn(
					"failed to merge stack-trace span values",
					slog.Any("error", telemetrylog.NewSafeError(err)),
					slog.String("current_type", fmt.Sprintf("%T", current)),
					slog.String("next_type", fmt.Sprintf("%T", v)),
				)
				return
			}
			v = merged
		}
	}
	s.metaStruct[key] = v
}

// setTagBoolLocked sets a boolean tag on the span. This method assumes the span lock is already held.
// +checklocks:s.mu
func (s *Span) setTagBoolLocked(key string, v bool) {
	assert.RWMutexLocked(&s.mu)
	switch key {
	case ext.AnalyticsEvent:
		if v {
			s.setMetricLocked(ext.EventSampleRate, 1.0)
		} else {
			s.setMetricLocked(ext.EventSampleRate, 0.0)
		}
	case ext.ManualDrop:
		if v {
			s.forceSetSamplingPriorityLocked(ext.PriorityUserReject, samplernames.Manual)
		}
	case ext.ManualKeep:
		if v {
			s.forceSetSamplingPriorityLocked(ext.PriorityUserKeep, samplernames.Manual)
		}
	default:
		if v {
			s.setMetaLocked(key, "true")
		} else {
			s.setMetaLocked(key, "false")
		}
	}
}

// setMetric sets a numeric tag during span initialization (before the span is published).
// This method should only be used during span construction in spanStart and StartSpan.
// +checklocksignore — Initialization time, span not yet shared.
func (s *Span) setMetricInit(key string, v float64) {
	if s.metrics == nil {
		s.metrics = make(map[string]float64, 1)
	}
	s.meta.Delete(key)
	// Note: We don't handle ManualKeep or _sampling_priority_v1shim during init
	// because those require modifying trace-level state which needs locking
	s.metrics[key] = v
}

func (s *Span) setMetric(key string, v float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setMetricLocked(key, v)
}

// setMetricLocked sets a numeric tag, in our case called a metric. This method
// assumes the span lock is already held.
// +checklocks:s.mu
func (s *Span) setMetricLocked(key string, v float64) {
	assert.RWMutexLocked(&s.mu)
	if s.metrics == nil {
		s.metrics = make(map[string]float64, 1)
	}
	s.meta.Delete(key)
	if s.context != nil {
		s.context.setSpanSnapshotMeta(key, "")
	}
	switch key {
	case ext.ManualKeep:
		if v == float64(samplernames.AppSec) {
			// Force the keep: an AppSec attack-detection keep must retain the
			// trace even when the sampling decision was inherited and locked
			// from an upstream drop, mirroring the manual-keep path above.
			s.forceSetSamplingPriorityLocked(ext.PriorityUserKeep, samplernames.AppSec)
		}
	case "_sampling_priority_v1shim":
		// We have this for backward compatibility with the v1 shim.
		s.setSamplingPriorityLocked(int(v), samplernames.Manual)
	default:
		s.metrics[key] = v
	}
}

// AddLink appends the given link to the span's span links.
func (s *Span) AddLink(link SpanLink) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	// We don't lock spans when flushing, so we could have a data race when
	// modifying a span as it's being flushed. This protects us against that
	// race, since spans are marked `finished` before we flush them.
	if s.finished {
		// already finished
		return
	}
	s.spanLinks = append(s.spanLinks, link)
}

// serializeSpanLinksInMeta saves span links as a JSON string under `Span[meta][_dd.span_links]`.
// +checklocks:s.mu
func (s *Span) serializeSpanLinksInMeta() {
	assert.RWMutexLocked(&s.mu)
	if len(s.spanLinks) == 0 {
		return
	}
	spanLinkBytes, err := json.Marshal(s.spanLinks)
	if err != nil {
		log.Debug("Unable to marshal span links. Not adding span links to span meta.")
		return
	}
	s.meta.Set("_dd.span_links", string(spanLinkBytes))
}

// serializeSpanEvents sets the span events from the current span in the correct transport, depending on whether the
// agent supports the native method or not.
// +checklocks:s.mu
func (s *Span) serializeSpanEvents() {
	assert.RWMutexLocked(&s.mu)
	if len(s.spanEvents) == 0 {
		return
	}
	// if span events are natively supported by the agent, there's nothing to do
	// as the events will be already included when the span is serialized.
	if s.supportsEvents {
		return
	}
	// otherwise, we need to serialize them as a string tag and remove them from the struct
	// so they are not sent twice.
	b, err := json.Marshal(s.spanEvents)
	s.spanEvents = nil
	if err != nil {
		log.Debug("Unable to marshal span events; events dropped from span meta\n%s", err.Error())
		return
	}
	s.meta.Set("events", string(b))
}

// spanFinished reports whether s finished. It is used by github.com/DataDog/dd-trace-go/v2/ddtrace/opentelemetry
// via go:linkname, because a borrowed OpenTelemetry span must stop recording when the
// integration that owns it finishes it.
func spanFinished(s *Span) bool {
	if s == nil {
		return true
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.finished
}

// recordFFEEvaluation records a feature flag evaluation for FFE span enrichment.
// Used by github.com/DataDog/dd-trace-go/v2/openfeature via go:linkname.
//
// Feature flag evaluations are collected while a request is in progress and
// copied onto the root span as tags when the span finishes. The temporary
// storage lives in internal/openfeature, but access to it must be coordinated
// with the span lifecycle here.
//
// The OpenFeature hook reaches this function instead of writing to the store
// directly because it cannot safely inspect or synchronize with Span.finished.
// Holding s.mu serializes recording an evaluation with Finish draining the
// stored evaluations. The s.finished check prevents recording evaluations after
// the span has already finished; Finish drains the stored evaluations exactly
// once while holding the same lock.
func recordFFEEvaluation(s *Span, eval *iof.FeatureFlagEvaluation) {
	if s == nil || eval == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.finished {
		return
	}
	iof.AddSpanEnrichment(s, eval)
}

// serializeFFEEvaluations writes the accumulated OpenFeature evaluation tags onto
// the span and removes the pending FFE span enrichment from the temporary store.
// +checklocks:s.mu
func (s *Span) serializeFFEEvaluations() {
	assert.RWMutexLocked(&s.mu)
	enrichment := iof.DrainSpanEnrichment(s)
	if enrichment == nil {
		return
	}
	for tag, value := range enrichment.GetSpanTags() {
		s.meta.Set(tag, value)
	}
}

// Finish closes this Span (but not its children) providing the duration
// of its part of the tracing session.
func (s *Span) Finish(opts ...FinishOption) {
	if s == nil {
		return
	}

	t := now()
	if len(opts) > 0 {
		cfg := FinishConfig{
			NoDebugStack: s.noDebugStack,
		}
		for _, fn := range opts {
			if fn == nil {
				continue
			}
			fn(&cfg)
		}
		if !cfg.FinishTime.IsZero() {
			t = cfg.FinishTime.UnixNano()
		}
		if cfg.Error != nil {
			s.mu.Lock()
			s.setTagErrorLocked(cfg.Error, errorConfig{
				noDebugStack: cfg.NoDebugStack,
				stackFrames:  cfg.StackFrames,
				stackSkip:    cfg.SkipStackFrames,
			})
			s.mu.Unlock()
		}
	}

	if s.goExecTraced && rt.IsEnabled() {
		// Only tag spans as traced if they both started & ended with
		// execution tracing enabled. This is technically not sufficient
		// for spans which could straddle the boundary between two
		// execution traces, but there's really nothing we can do in
		// those cases since execution tracing tasks aren't recorded in
		// traces if they started before the trace.
		s.SetTag("go_execution_traced", "yes")
	} else if s.goExecTraced {
		// If the span started with tracing enabled, but tracing wasn't
		// enabled when the span finished, we still have some data to
		// show. If tracing wasn't enabled when the span started, we
		// won't have data in the execution trace to identify it so
		// there's nothign we can show.
		s.SetTag("go_execution_traced", "partial")
	}

	if s.Root() == s {
		if tr, ok := concreteTracerForSpan(getGlobalTracer(), s).(*tracer); ok && tr.rulesSampling.traces.enabled() {
			if !s.context.trace.isLocked() && !s.context.trace.forcedKeep() {
				tr.rulesSampling.SampleTrace(s)
			}
		}
	}

	s.finish(t)
}

// SetOperationName sets or changes the operation name.
func (s *Span) SetOperationName(operationName string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	// We don't lock spans when flushing, so we could have a data race when
	// modifying a span as it's being flushed. This protects us against that
	// race, since spans are marked `finished` before we flush them.
	if s.finished {
		// already finished
		return
	}
	s.name = operationName
}

// enrichServiceSource writes the _dd.svc_src meta tag at finish time.
// No tag is written when the span's service matches the global DD_SERVICE (no override)
// or when no source was determined.
// +checklocks:s.mu
func (s *Span) enrichServiceSource() {
	if s.serviceSource == "" || s.service == globalconfig.ServiceName() {
		return
	}
	s.meta.Set(ext.KeyServiceSource, s.serviceSource)
}

func (s *Span) finish(finishTime int64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// We don't lock spans when flushing, so we could have a data race when
	// modifying a span as it's being flushed. This protects us against that
	// race, since spans are marked `finished` before we flush them.
	if s.finished {
		// already finished
		return
	}

	s.ruleDecision.Commit()
	s.serializeSpanLinksInMeta()
	s.serializeSpanEvents()
	s.serializeFFEEvaluations()
	s.enrichServiceSource()

	if s.duration == 0 {
		s.duration = finishTime - s.start
	}
	if s.duration < 0 {
		s.duration = 0
	}
	if s.taskEnd != nil {
		s.taskEnd()
	}

	keep := true
	tracer, hasTracer := concreteTracerForTrace(getGlobalTracer(), s.context.trace, s.spanType).(*tracer)
	if hasTracer {
		if !tracer.config.internalConfig.TracingEnabled() {
			// The tracer drops the span, but the span is finished.
			s.finished = true
			return
		}
		if tracer.config.canDropP0s() {
			// the agent supports dropping p0's in the client
			keep = shouldKeep(s)
		}
		if tracer.config.internalConfig.DebugAbandonedSpans() {
			// the tracer supports debugging abandoned spans
			tracer.submitAbandonedSpan(s, true)
		}
		tracer.spansFinished.Inc(s.integration)
	}
	if keep {
		// a single kept span keeps the whole trace.
		s.context.trace.keep()
	}
	if log.DebugEnabled() {
		// avoid allocating the ...interface{} argument if debug logging is disabled
		log.Debug("Finished Span: %v, Operation: %s, Resource: %s, Tags: %v, %v", //nolint:gocritic // Debug logging needs full span representation
			s, s.name, s.resource, &s.meta, s.metrics)
	}
	// Call context.finish() which handles trace-level bookkeeping and may modify
	// this span (to set trace-level tags).
	// Lock ordering is span.mu -> trace.mu.
	s.context.finish(s)

	if s.pprofCtxRestore != nil {
		// Restore the labels of the parent span so any CPU samples after this
		// point are attributed correctly.
		pprof.SetGoroutineLabels(s.pprofCtxRestore)
	}
}

// textNonParsable specifies the text that will be assigned to resources for which the resource
// can not be parsed due to an obfuscation error.
const textNonParsable = "Non-parsable SQL query"

// obfuscatedResource returns the obfuscated version of the given resource. It is
// obfuscated using the given obfuscator for the given span type typ.
func obfuscatedResource(o *obfuscate.Obfuscator, typ, resource string) string {
	if o == nil {
		return resource
	}
	switch typ {
	case "sql", "cassandra":
		oq, err := o.ObfuscateSQLString(resource)
		if err != nil {
			log.Error("Error obfuscating stats group resource %q: %v", resource, err.Error()) //errtrack:ignore unparseable user-provided resource
			return textNonParsable
		}
		return oq.Query
	case "redis", "valkey":
		return o.QuantizeRedisString(resource)
	default:
		return resource
	}
}

// shouldKeep reports whether the trace should be kept.
// a single span being kept implies the whole trace being kept.
// s.mu must be held for reading.
// +checklocksread:s.mu
func shouldKeep(s *Span) bool {
	assert.RWMutexRLocked(&s.mu)
	if p, ok := s.context.SamplingPriority(); ok && p > 0 {
		// positive sampling priorities stay
		return true
	}
	if s.context.errors.Load() > 0 {
		// traces with any span containing an error get kept
		return true
	}
	if v, ok := s.metrics[ext.EventSampleRate]; ok {
		return sampledByRate(s.traceID, v)
	}
	return false
}

// shouldComputeStats mentions whether this span needs to have stats computed for.
// s.mu must be held for reading.
// +checklocksread:s.mu
func shouldComputeStats(s *Span) bool {
	assert.RWMutexRLocked(&s.mu)
	if v, ok := s.metrics[keyMeasured]; ok && v == 1 {
		return true
	}
	if v, ok := s.metrics[keyTopLevel]; ok && v == 1 {
		return true
	}
	return false
}

// String returns a human readable representation of the span. Not for
// production, just debugging.
func (s *Span) String() string {
	if s == nil {
		return "<nil>"
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	lines := []string{
		"Name: " + s.name,
		"Service: " + s.service,
		"Resource: " + s.resource,
		fmt.Sprintf("TraceID: %d", s.traceID),
		"TraceID128: " + s.context.TraceID(),
		fmt.Sprintf("SpanID: %d", s.spanID),
		fmt.Sprintf("ParentID: %d", s.parentID),
		fmt.Sprintf("Start: %s", time.Unix(0, s.start)),
		fmt.Sprintf("Duration: %s", time.Duration(s.duration)),
		fmt.Sprintf("Error: %d", s.error),
		"Type: " + s.spanType,
		"Tags:",
	}
	for k, v := range s.meta.All() {
		lines = append(lines, fmt.Sprintf("\t%s:%s", k, v))
	}
	for key, val := range s.metrics {
		lines = append(lines, fmt.Sprintf("\t%s:%f", key, val))
	}
	return strings.Join(lines, "\n")
}

// Format implements fmt.Formatter.
// +checklocksignore — Reads only immutable fields (spanID, traceID, parentID) set during init.
func (s *Span) Format(f fmt.State, c rune) {
	if s == nil {
		fmt.Fprint(f, "<nil>")
		return
	}
	switch c {
	case 's':
		fmt.Fprint(f, s.String())
	case 'v':
		if svc := globalconfig.ServiceName(); svc != "" {
			fmt.Fprintf(f, "dd.service=%s ", svc)
		}
		if tr := concreteTracerForSpanContext(getGlobalTracer(), s.context); tr != nil {
			tc := tr.TracerConf()
			if tc.EnvTag != "" {
				fmt.Fprintf(f, "dd.env=%s ", tc.EnvTag)
			} else if env := env.Get("DD_ENV"); env != "" { //configaudit:ignore — intentional: read env directly when tracer has stopped and TracerConf is empty
				fmt.Fprintf(f, "dd.env=%s ", env)
			}
			if tc.VersionTag != "" {
				fmt.Fprintf(f, "dd.version=%s ", tc.VersionTag)
			} else if v := env.Get("DD_VERSION"); v != "" { //configaudit:ignore — intentional: read env directly when tracer has stopped and TracerConf is empty
				fmt.Fprintf(f, "dd.version=%s ", v)
			}
		}
		var traceID string
		if sharedinternal.BoolEnv("DD_TRACE_128_BIT_TRACEID_LOGGING_ENABLED", true) && s.context.traceID.HasUpper() {
			traceID = s.context.TraceID()
		} else {
			traceID = strconv.FormatUint(s.traceID, 10)
		}
		fmt.Fprintf(f, `dd.trace_id=%q `, traceID)
		fmt.Fprintf(f, `dd.span_id="%d" `, s.spanID)
		fmt.Fprintf(f, `dd.parent_id="%d"`, s.parentID)
	default:
		fmt.Fprintf(f, "%%!%c(tracer.Span=%v)", c, s)
	}
}

// AddEvent attaches a new event to the current span.
func (s *Span) AddEvent(name string, opts ...SpanEventOption) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	// We don't lock spans when flushing, so we could have a data race when
	// modifying a span as it's being flushed. This protects us against that
	// race, since spans are marked `finished` before we flush them.
	if s.finished {
		return
	}
	cfg := SpanEventConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.Time.IsZero() {
		cfg.Time = time.Now()
	}
	event := spanEvent{
		Name:         name,
		TimeUnixNano: uint64(cfg.Time.UnixNano()),
	}
	if s.supportsEvents {
		event.Attributes = toSpanEventAttributeMsg(cfg.Attributes)
	} else {
		event.RawAttributes = cfg.Attributes
	}
	s.spanEvents = append(s.spanEvents, event)
}

func setLLMObsPropagatingTags(ctx context.Context, spanCtx *SpanContext) {
	// Only record which LLMObs context requests injected from spanCtx carry. The
	// _dd.p.llmobs_* tags are written at injection (setLLMObsTagsForInjection):
	// trace-wide tags written here would let a finished or concurrent LLMObs span
	// leave its parent behind for other requests of the trace.
	if llmSpan, ok := illmobs.ActiveLLMSpanFromContext(ctx); ok {
		spanCtx.setLLMObsSpan(llmSpan)
	} else if p, ok := illmobs.PropagatedLLMSpanFromContext(ctx); ok {
		spanCtx.setLLMObsPropagated(p, false)
	}
}

// setPropagatingParentAgentTags writes the parent-agent attribution tags onto the trace's
// propagating tag set. Tags are trace-scoped so they are always explicitly set or unset,
// preventing stale values from a sibling from leaking to downstream services.
func setPropagatingParentAgentTags(spanCtx *SpanContext, parentAgentSpanID, name string) {
	if parentAgentSpanID == "" {
		spanCtx.trace.unsetPropagatingTag(keyPropagatedLLMObsParentAgentSpanID)
		spanCtx.trace.unsetPropagatingTag(keyPropagatedLLMObsParentAgentName)
	} else {
		// Span ID is always propagated; id-only attribution is still useful to the backend.
		spanCtx.trace.setPropagatingTag(keyPropagatedLLMObsParentAgentSpanID, parentAgentSpanID)
		if name == "" || !illmobs.AgentNameWireSafe(name) {
			spanCtx.trace.unsetPropagatingTag(keyPropagatedLLMObsParentAgentName)
			return
		}
		// Only propagate the name when it fits within the x-datadog-tags and W3C tracestate budgets.
		if fitsPropagatingTagBudget(spanCtx, keyPropagatedLLMObsParentAgentName, name) {
			spanCtx.trace.setPropagatingTag(keyPropagatedLLMObsParentAgentName, name)
		} else {
			spanCtx.trace.unsetPropagatingTag(keyPropagatedLLMObsParentAgentName)
			log.Debug("LLMObs: parent agent name dropped from propagation — x-datadog-tags budget exceeded (name=%q)", name)
		}
	}
}

// fitsPropagatingTagBudget reports whether setting key to value keeps the
// propagating tags within the x-datadog-tags and W3C tracestate budgets. Over
// either budget, the encoder drops every propagating tag, not only this one.
func fitsPropagatingTagBudget(spanCtx *SpanContext, key, value string) bool {
	used, tsUsed := spanCtx.trace.propagatingTagsByteLens()
	// _dd.p.tid is stamped during Inject, after this check — reserve its space on 128-bit traces.
	if spanCtx.traceID.HasUpper() && spanCtx.trace.propagatingTag(keyTraceID128) == "" {
		used += 27
		tsUsed += 23
	}
	var xTagsLen int
	if prior := spanCtx.trace.propagatingTag(key); prior != "" {
		xTagsLen = used - len(prior) + len(value)
		tsUsed -= len(key) - len("_dd.p.") + len(prior) + 4
	} else {
		xTagsLen = used + len(key) + len(value) + 2
	}
	tracestateLen := len(key) - len("_dd.p.") + len(value) + 4
	return xTagsLen <= internalconfig.Get().MaxTagsHeaderLen() &&
		tsUsed+tracestateLen+tracestateHeaderReserve <= tracestateDDMaxSize
}

// used in internal/civisibility/integrations/manual_api_common.go using linkname
func getMeta(s *Span, key string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.meta.Get(key)
}

// used in internal/civisibility/integrations/manual_api_common.go using linkname
func getMetric(s *Span, key string) (float64, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	val, ok := s.metrics[key]
	return val, ok
}

const (
	keySamplingPriority     = "_sampling_priority_v1"
	keySamplingPriorityRate = "_dd.agent_psr"
	keyDecisionMaker        = "_dd.p.dm"
	keyOrigin               = "_dd.origin"
	keyReparentID           = "_dd.parent_id"
	// keyHostname can be used to override the agent's hostname detection when using `WithHostname`.
	// which is set via auto-detection.
	keyHostname                = "_dd.hostname"
	keyRulesSamplerAppliedRate = "_dd.rule_psr"
	keyRulesSamplerLimiterRate = "_dd.limit_psr"
	keyMeasured                = "_dd.measured"
	// keyTopLevel is the key of top level metric indicating if a span is top level.
	// A top level span is a local root (parent span of the local trace) or the first span of each service.
	keyTopLevel = "_dd.top_level"
	// keyPropagationError holds any error from propagated trace tags (if any)
	keyPropagationError = "_dd.propagation_error"
	// keySpanSamplingMechanism specifies the sampling mechanism by which an individual span was sampled
	keySpanSamplingMechanism = "_dd.span_sampling.mechanism"
	// keySingleSpanSamplingRuleRate specifies the configured sampling probability for the single span sampling rule.
	keySingleSpanSamplingRuleRate = "_dd.span_sampling.rule_rate"
	// keySingleSpanSamplingMPS specifies the configured limit for the single span sampling rule
	// that the span matched. If there is no configured limit, then this tag is omitted.
	keySingleSpanSamplingMPS = "_dd.span_sampling.max_per_second"
	// keyPropagatedUserID holds the propagated user identifier, if user id propagation is enabled.
	keyPropagatedUserID = "_dd.p.usr.id"
	// keyPropagatedTraceSource holds a 2 character hexadecimal string representation of the product responsible
	// for the span creation.
	keyPropagatedTraceSource = "_dd.p.ts"
	// keyTraceID128 is the lowercase, hex encoded upper 64 bits of a 128-bit trace id, if present.
	keyTraceID128 = "_dd.p.tid"
	// keySpanAttributeSchemaVersion holds the selected DD_TRACE_SPAN_ATTRIBUTE_SCHEMA version.
	keySpanAttributeSchemaVersion = "_dd.trace_span_attribute_schema"
	// keyPeerServiceSource indicates the precursor tag that was used as the value of peer.service.
	keyPeerServiceSource = "_dd.peer.service.source"
	// keyPeerServiceRemappedFrom indicates the previous value for peer.service, in case remapping happened.
	keyPeerServiceRemappedFrom = "_dd.peer.service.remapped_from"
	// keyBaseService contains the globally configured tracer service name. It is only set for spans that override it.
	keyBaseService = "_dd.base_service"
	// keyProcessTags contains a list of process tags to identify the service.
	keyProcessTags = "_dd.tags.process"
	// keySDKOTLPExport declares whether traces were exported over OTLP ("true", as a resource
	// attribute) or the native Datadog encoding ("false": on the first span of each chunk, and
	// as a v1 payload attribute).
	keySDKOTLPExport = "_dd.sdk.otlp_export"
	// keyKnuthSamplingRate holds the propagated Knuth-based sampling rate applied by agent or trace sampling rules.
	// Value is a string with up to 6 decimal digits and is forwarded unchanged.
	keyKnuthSamplingRate = "_dd.p.ksr"
	// keyPropagatedLLMObsParentID contains the propagated llmobs span ID.
	keyPropagatedLLMObsParentID = "_dd.p.llmobs_parent_id"
	// keyPropagatedLLMObsMLAPP contains the propagated ML App.
	keyPropagatedLLMObsMLAPP = "_dd.p.llmobs_ml_app"
	// keyPropagatedLLMObsTraceID contains the propagated llmobs trace ID.
	keyPropagatedLLMObsTraceID = "_dd.p.llmobs_trace_id"
	// keyPropagatedLLMObsSessionID contains the propagated llmobs session ID.
	keyPropagatedLLMObsSessionID = "_dd.p.llmobs_sid"
	// keyPropagatedLLMObsParentAgentSpanID contains the propagated parent-agent span ID.
	// The wire key uses the abbreviated form "pagent" per the cross-SDK propagation protocol.
	keyPropagatedLLMObsParentAgentSpanID = "_dd.p.llmobs_pagent_span_id"
	// keyPropagatedLLMObsParentAgentName contains the propagated parent-agent name.
	keyPropagatedLLMObsParentAgentName = "_dd.p.llmobs_pagent_name"
	// keyPropagatedLLMObsSampleRate and keyPropagatedLLMObsSamplingDecision carry the
	// LLMObs sampling values that dd-trace-py decides. This tracer only forwards them.
	keyPropagatedLLMObsSampleRate       = "_dd.p.llmobs_sr"
	keyPropagatedLLMObsSamplingDecision = "_dd.p.llmobs_sd"

	// serviceSourceManual is the service source value used when the service name is set manually via SetTag.
	serviceSourceManual = "m"
)

// The following set of tags is used for user monitoring and set through calls to span.SetUser().
const (
	keyUserID        = "usr.id"
	keyUserLogin     = "usr.login"
	keyUserEmail     = "usr.email"
	keyUserName      = "usr.name"
	keyUserRole      = "usr.role"
	keyUserScope     = "usr.scope"
	keyUserSessionID = "usr.session_id"
)
