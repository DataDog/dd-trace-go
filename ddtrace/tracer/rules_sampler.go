// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	"math"
	"regexp"
	"time"

	"github.com/DataDog/dd-trace-go/v2/internal/locking"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/samplernames"
	"github.com/DataDog/dd-trace-go/v2/internal/samplingrules"
)

// Type aliases and re-exports so that existing callers in ddtrace/tracer and
// external users of the public API continue to work without change.

type SamplingRule = samplingrules.SamplingRule
type SamplingRuleType = samplingrules.SamplingRuleType
type Rule = samplingrules.Rule
type Provenance = samplingrules.Provenance

const (
	SamplingRuleUndefined = samplingrules.SamplingRuleUndefined
	SamplingRuleTrace     = samplingrules.SamplingRuleTrace
	SamplingRuleSpan      = samplingrules.SamplingRuleSpan
	Local                 = samplingrules.Local
	Customer              = samplingrules.Customer
	Dynamic               = samplingrules.Dynamic
)

func TraceSamplingRules(rules ...samplingrules.Rule) []samplingrules.SamplingRule {
	return samplingrules.TraceSamplingRules(rules...)
}

func SpanSamplingRules(rules ...samplingrules.Rule) []samplingrules.SamplingRule {
	return samplingrules.SpanSamplingRules(rules...)
}

// EqualsFalseNegative tests whether two sets of rules are the same.
// The result may be false negative: true guarantees equality.
func EqualsFalseNegative(a, b []SamplingRule) bool {
	return samplingrules.EqualsFalseNegative(a, b)
}

// matchSamplingRule reports whether the span matches all criteria in the rule.
// +checklocksignore — Called from Finish() before s.finish(); span fields read-only at this point.
func matchSamplingRule(sr *SamplingRule, s *Span) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return matchSamplingRuleLocked(sr, s)
}

// matchSamplingRuleLocked is matchSamplingRule for a caller that already holds
// s.mu for reading. It reads the span fields without taking any lock.
func matchSamplingRuleLocked(sr *SamplingRule, s *Span) bool {
	if sr.Service != nil && !sr.Service.MatchString(s.service) {
		return false
	}
	if sr.Name != nil && !sr.Name.MatchString(s.name) {
		return false
	}
	if sr.Resource != nil && !sr.Resource.MatchString(s.resource) {
		return false
	}
	if sr.Tags != nil {
		tagMatchers := make(map[string]func(string) bool, len(sr.Tags))
		for k, regex := range sr.Tags {
			if regex == nil {
				continue
			}
			r := regex
			tagMatchers[k] = func(v string) bool { return r.MatchString(v) }
		}
		if !s.matchTagsForSamplingLocked(tagMatchers) {
			return false
		}
	}
	return true
}

// rulesSampler holds instances of trace sampler and single span sampler configured with a given set of rules.
type rulesSampler struct {
	traces *traceRulesSampler
	spans  *singleSpanRulesSampler
}

// newRulesSampler configures a *rulesSampler instance using the given set of rules.
func newRulesSampler(traceRules, spanRules []SamplingRule, traceSampleRate, rateLimitPerSecond float64) *rulesSampler {
	return &rulesSampler{
		traces: newTraceRulesSampler(traceRules, traceSampleRate, rateLimitPerSecond),
		spans:  newSingleSpanRulesSampler(spanRules),
	}
}

func (r *rulesSampler) SampleTrace(s *Span) bool {
	if s == nil {
		return false
	}
	return r.traces.sampleRules(s)
}

// sampleTraceOf applies trace rules to span s, which belongs to trace t.
// Use it when s came from t, because s may be a root that another trace reuses.
// It returns false when t is flushed.
func (r *rulesSampler) sampleTraceOf(s *Span, t *trace) bool {
	if s == nil || t == nil {
		return false
	}
	return r.traces.sampleRulesFor(s, t)
}

// spanTrace returns the trace of s, or nil when s has no context.
func spanTrace(s *Span) *trace {
	if s == nil || s.context == nil {
		return nil
	}
	return s.context.trace
}

func (r *rulesSampler) SampleTraceGlobalRate(s *Span) bool {
	if s == nil {
		return false
	}
	return r.traces.sampleGlobalRate(s)
}

func (r *rulesSampler) SampleSpan(s *Span) bool {
	if s == nil {
		return false
	}
	return r.spans.apply(s)
}

func (r *rulesSampler) HasSpanRules() bool { return r.spans.enabled() }

func (r *rulesSampler) TraceRateLimit() (float64, bool) { return r.traces.limit() }

// traceRulesSampler applies user-defined rules to traces and enforces a global rate limit.
type traceRulesSampler struct {
	mu         locking.RWMutex
	rules      []SamplingRule // +checklocks:mu
	globalRate float64
	limiter    *samplingrules.RateLimiter
}

func newTraceRulesSampler(rules []SamplingRule, traceSampleRate, rateLimitPerSecond float64) *traceRulesSampler {
	return &traceRulesSampler{
		rules:      rules,
		globalRate: traceSampleRate,
		limiter:    samplingrules.NewRateLimiter(rateLimitPerSecond),
	}
}

func (rs *traceRulesSampler) enabled() bool {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	return len(rs.rules) > 0 || !math.IsNaN(rs.globalRate)
}

func (rs *traceRulesSampler) setGlobalSampleRate(rate float64) bool {
	if rate < 0.0 || rate > 1.0 {
		log.Warn("Ignoring trace sample rate %f: value out of range [0,1]", rate) //errtrack:ignore invalid user configuration
		return false
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if math.IsNaN(rs.globalRate) && math.IsNaN(rate) {
		return false
	}
	if rs.globalRate == rate {
		return false
	}
	rs.globalRate = rate
	return true
}

func (rs *traceRulesSampler) setTraceSampleRules(rules []SamplingRule) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if EqualsFalseNegative(rs.rules, rules) {
		return false
	}
	rs.rules = rules
	return true
}

func (rs *traceRulesSampler) sampleGlobalRate(span *Span) bool {
	if !rs.enabled() {
		return false
	}
	rs.mu.RLock()
	rate := rs.globalRate
	rs.mu.RUnlock()
	if math.IsNaN(rate) {
		return false
	}
	span.applyTraceRuleSampling(spanTrace(span), nil, rate, samplernames.RuleRate, rs.limiter, time.Now())
	return true
}

func (rs *traceRulesSampler) sampleRules(span *Span) bool {
	return rs.sampleRulesFor(span, spanTrace(span))
}

// sampleRulesFor applies trace rules to span, which belongs to trace t. It returns
// false when t is flushed, because the root of t may be reused by another trace.
func (rs *traceRulesSampler) sampleRulesFor(span *Span, t *trace) bool {
	if span == nil {
		return false
	}
	rs.mu.RLock()
	rules := rs.rules
	rs.mu.RUnlock()
	if len(rules) == 0 || t.isFlushed() {
		return false
	}
	var matched *SamplingRule
	// Match under span.mu for reading. The root cannot be released while the
	// lock is held, because releasing a span needs span.mu. The flushed check
	// under the same lock tells us whether the root fields are still valid.
	span.mu.RLock()
	if t.isFlushed() {
		span.mu.RUnlock()
		return false
	}
	for i := range rules {
		if matchSamplingRuleLocked(&rules[i], span) {
			matched = &rules[i]
			break
		}
	}
	span.mu.RUnlock()
	if matched == nil {
		return false
	}
	// Re-check cached decisions under the span and trace mutexes inside
	// applyTraceRuleSampling so concurrent rules cannot interleave.
	sampler := samplernames.RuleRate
	switch matched.Provenance {
	case Customer:
		sampler = samplernames.RemoteUserRule
	case Dynamic:
		sampler = samplernames.RemoteDynamicRule
	}
	span.applyTraceRuleSampling(t, matched, matched.Rate, sampler, rs.limiter, time.Now())
	return true
}

// fixedRate returns the global sample rate when it alone drives rule-based
// trace sampling: it is set and no trace rule can take precedence over it.
func (rs *traceRulesSampler) fixedRate() (float64, bool) {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	if len(rs.rules) > 0 || math.IsNaN(rs.globalRate) {
		return math.NaN(), false
	}
	return rs.globalRate, true
}

func (rs *traceRulesSampler) limit() (float64, bool) {
	if rs.enabled() {
		return rs.limiter.Limit(), true
	}
	return math.NaN(), false
}

// singleSpanRulesSampler applies user-defined rules to individual spans.
type singleSpanRulesSampler struct {
	rules []SamplingRule
}

func newSingleSpanRulesSampler(rules []SamplingRule) *singleSpanRulesSampler {
	return &singleSpanRulesSampler{rules: rules}
}

func (rs *singleSpanRulesSampler) enabled() bool {
	return len(rs.rules) > 0
}

// +checklocksignore — Called on finished spans during trace flushing.
func (rs *singleSpanRulesSampler) apply(span *Span) bool {
	for _, rule := range rs.rules {
		if matchSamplingRule(&rule, span) {
			rate := rule.Rate
			if !sampledByRate(span.spanID, rate) {
				return false
			}
			sampled, rate := rule.AllowOne(nowTime())
			if !sampled {
				return false
			}
			span.applySingleSpanSamplingWithLock(rate, rule.MaxPerSecond)
			return true
		}
	}
	return false
}

// convertRemoteSamplingRules converts RC-received sampling rules into SamplingRule values.
func convertRemoteSamplingRules(rules *[]rcSamplingRule) *[]SamplingRule {
	if rules == nil {
		return nil
	}
	var converted []SamplingRule
	for _, rule := range *rules {
		var tagGlobs map[string]*regexp.Regexp
		var tagStrs map[string]string
		if rule.Tags != nil {
			tagGlobs = make(map[string]*regexp.Regexp, len(rule.Tags))
			tagStrs = make(map[string]string, len(rule.Tags))
			for _, tag := range rule.Tags {
				tagGlobs[tag.Key] = samplingrules.GlobMatch(tag.ValueGlob)
				tagStrs[tag.Key] = tag.ValueGlob
			}
		}
		converted = append(converted, samplingrules.NewRCSamplingRule(
			rule.Service, rule.Name, rule.Resource,
			rule.SampleRate, rule.Provenance,
			tagGlobs, tagStrs,
		))
	}
	return &converted
}
