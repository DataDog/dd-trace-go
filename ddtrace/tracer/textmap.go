// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"maps"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/internal"
	"github.com/DataDog/dd-trace-go/v2/internal/env"
	illmobs "github.com/DataDog/dd-trace-go/v2/internal/llmobs"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/samplernames"
)

// HTTPHeadersCarrier wraps an http.Header as a TextMapWriter and TextMapReader, allowing
// it to be used using the provided Propagator implementation.
type HTTPHeadersCarrier http.Header

var _ TextMapWriter = (*HTTPHeadersCarrier)(nil)
var _ TextMapReader = (*HTTPHeadersCarrier)(nil)

// Set implements TextMapWriter.
func (c HTTPHeadersCarrier) Set(key, val string) {
	http.Header(c).Set(key, val)
}

// ForeachKey implements TextMapReader.
func (c HTTPHeadersCarrier) ForeachKey(handler func(key, val string) error) error {
	for k, vals := range c {
		for _, v := range vals {
			if err := handler(k, v); err != nil {
				return err
			}
		}
	}
	return nil
}

// TextMapCarrier allows the use of a regular map[string]string as both TextMapWriter
// and TextMapReader, making it compatible with the provided Propagator.
type TextMapCarrier map[string]string

var _ TextMapWriter = (*TextMapCarrier)(nil)
var _ TextMapReader = (*TextMapCarrier)(nil)

// Set implements TextMapWriter.
func (c TextMapCarrier) Set(key, val string) {
	c[key] = val
}

// ForeachKey conforms to the TextMapReader interface.
func (c TextMapCarrier) ForeachKey(handler func(key, val string) error) error {
	for k, v := range c {
		if err := handler(k, v); err != nil {
			return err
		}
	}
	return nil
}

const (
	// envPropagationBehaviorExtract specifies how to handle incoming trace
	// context. Allowed values:
	// - "continue" (default): Continue the trace from incoming headers.
	//   Baggage is propagated.
	// - "restart": Start a new trace with a new trace ID and sampling
	//   decision. The incoming context is referenced via a span link.
	//   Baggage is propagated.
	// - "ignore": Start a new trace with a new trace ID and sampling
	//   decision. No span links are created. Baggage is dropped.
	envPropagationBehaviorExtract = "DD_TRACE_PROPAGATION_BEHAVIOR_EXTRACT"

	propagationBehaviorExtractContinue = "continue"
	propagationBehaviorExtractRestart  = "restart"
	propagationBehaviorExtractIgnore   = "ignore"

	envPropagationExtractFirst = "DD_TRACE_PROPAGATION_EXTRACT_FIRST"
	envPropagationStyleInject  = "DD_TRACE_PROPAGATION_STYLE_INJECT"
	envPropagationStyleExtract = "DD_TRACE_PROPAGATION_STYLE_EXTRACT"
	envPropagationStyle        = "DD_TRACE_PROPAGATION_STYLE"
)

const (
	// DefaultBaggageHeaderPrefix specifies the prefix that will be used in
	// HTTP headers or text maps to prefix baggage keys.
	DefaultBaggageHeaderPrefix = "ot-baggage-"

	// DefaultTraceIDHeader specifies the key that will be used in HTTP headers
	// or text maps to store the trace ID.
	DefaultTraceIDHeader = "x-datadog-trace-id"

	// DefaultParentIDHeader specifies the key that will be used in HTTP headers
	// or text maps to store the parent ID.
	DefaultParentIDHeader = "x-datadog-parent-id"

	// DefaultPriorityHeader specifies the key that will be used in HTTP headers
	// or text maps to store the sampling priority value.
	DefaultPriorityHeader = "x-datadog-sampling-priority"

	// DefaultBaggageHeader specifies the key that will be used in HTTP headers
	// or text maps to store the baggage value.
	DefaultBaggageHeader = "baggage"
)

// originHeader specifies the name of the header indicating the origin of the trace.
// It is used with the Synthetics product and usually has the value "synthetics".
const originHeader = "x-datadog-origin"

// traceTagsHeader holds the propagated trace tags
const traceTagsHeader = "x-datadog-tags"

// PropagatorConfig defines the configuration for initializing a propagator.
type PropagatorConfig struct {
	// BaggagePrefix specifies the prefix that will be used to store baggage
	// items in a map. It defaults to DefaultBaggageHeaderPrefix.
	BaggagePrefix string

	// TraceHeader specifies the map key that will be used to store the trace ID.
	// It defaults to DefaultTraceIDHeader.
	TraceHeader string

	// ParentHeader specifies the map key that will be used to store the parent ID.
	// It defaults to DefaultParentIDHeader.
	ParentHeader string

	// PriorityHeader specifies the map key that will be used to store the sampling priority.
	// It defaults to DefaultPriorityHeader.
	PriorityHeader string

	// MaxTagsHeaderLen specifies the maximum length of trace tags header value.
	// It defaults to defaultMaxTagsHeaderLen, a value of 0 disables propagation of tags.
	MaxTagsHeaderLen int

	// B3 specifies if B3 headers should be added for trace propagation.
	// See https://github.com/openzipkin/b3-propagation
	B3 bool

	// BaggageHeader specifies the map key that will be used to store the baggage key-value pairs.
	// It defaults to DefaultBaggageHeader.
	BaggageHeader string

	// InjectStyle specifies the propagation style(s) used for injection,
	// as a comma-separated list (e.g. "datadog,tracecontext").
	InjectStyle string

	// ExtractStyle specifies the propagation style(s) used for extraction,
	// as a comma-separated list (e.g. "datadog,tracecontext").
	ExtractStyle string

	// BehaviorExtract controls what happens when an incoming trace context is
	// found: "continue" (default), "restart", or "ignore".
	BehaviorExtract string

	// ExtractFirst, when true, stops extraction after the first successful
	// extractor rather than trying all of them.
	// A nil pointer means the value is unset.
	ExtractFirst *bool
}

// NewPropagator returns a new propagator which uses TextMap to inject
// and extract values. It propagates trace and span IDs and baggage.
// To use the defaults, nil may be provided in place of the config.
func NewPropagator(cfg *PropagatorConfig, propagators ...Propagator) Propagator {
	if cfg == nil {
		cfg = new(PropagatorConfig)
	}
	if cfg.BaggagePrefix == "" {
		cfg.BaggagePrefix = DefaultBaggageHeaderPrefix
	}
	if cfg.TraceHeader == "" {
		cfg.TraceHeader = DefaultTraceIDHeader
	}
	if cfg.ParentHeader == "" {
		cfg.ParentHeader = DefaultParentIDHeader
	}
	if cfg.PriorityHeader == "" {
		cfg.PriorityHeader = DefaultPriorityHeader
	}
	if cfg.BaggageHeader == "" {
		cfg.BaggageHeader = DefaultBaggageHeader
	}
	cp := new(chainedPropagator)
	// For each propagation setting, the PropagatorConfig field takes precedence
	// over its corresponding DD_TRACE_PROPAGATION_* environment variable.
	// When NewPropagator is called directly (not via tracer.Start), these fields
	// are typically zero and the environment variable is used. When called by the
	// tracer, they are pre-populated from the tracer's configuration.
	if cfg.ExtractFirst != nil {
		cp.onlyExtractFirst = *cfg.ExtractFirst
	} else {
		cp.onlyExtractFirst = internal.BoolEnv(envPropagationExtractFirst, false)
	}
	if cfg.BehaviorExtract == "" {
		cfg.BehaviorExtract = env.Get(envPropagationBehaviorExtract)
	}
	switch cfg.BehaviorExtract {
	case propagationBehaviorExtractContinue, propagationBehaviorExtractRestart, propagationBehaviorExtractIgnore:
		// valid
	default:
		if cfg.BehaviorExtract != "" {
			log.Warn("unrecognized propagation behavior: %s. Defaulting to continue", cfg.BehaviorExtract) //errtrack:ignore invalid user configuration
		}
		cfg.BehaviorExtract = propagationBehaviorExtractContinue
	}
	cp.propagationBehaviorExtract = cfg.BehaviorExtract
	if len(propagators) > 0 {
		cp.injectors = propagators
		cp.extractors = propagators
		cp.initSinglePass()
		return cp
	}
	if cfg.InjectStyle == "" {
		cfg.InjectStyle = env.Get(envPropagationStyleInject)
	}
	if cfg.ExtractStyle == "" {
		cfg.ExtractStyle = env.Get(envPropagationStyleExtract)
	}
	cp.injectors, cp.injectorNames = getPropagators(cfg, cfg.InjectStyle)
	cp.extractors, cp.extractorsNames = getPropagators(cfg, cfg.ExtractStyle)
	cp.initSinglePass()
	return cp
}

// chainedPropagator implements Propagator and applies a list of injectors and extractors.
// When injecting, all injectors are called to propagate the span context.
// When extracting, it tries each extractor, selecting the first successful one.
type chainedPropagator struct {
	injectors                  []Propagator
	extractors                 []Propagator
	injectorNames              string
	extractorsNames            string
	onlyExtractFirst           bool   // value of DD_TRACE_PROPAGATION_EXTRACT_FIRST
	propagationBehaviorExtract string // value of DD_TRACE_PROPAGATION_BEHAVIOR_EXTRACT

	// Single-pass extraction fast-path metadata computed once in NewPropagator.
	// singlePass is true when all extractors are distinct built-in TextMap
	// extractors (*propagator, *propagatorW3c, *propagatorBaggage) and at least
	// one trace-context extractor is present.
	singlePass       bool
	ddProp           *propagator
	hasW3C           bool
	hasBaggage       bool
	defaultDDHeaders bool
}

func (p *chainedPropagator) initSinglePass() {
	var (
		ddProp     *propagator
		hasW3C     bool
		hasBaggage bool
	)
	for _, e := range p.extractors {
		switch v := e.(type) {
		case *propagator:
			if ddProp != nil {
				return
			}
			ddProp = v
		case *propagatorW3c:
			if hasW3C {
				return
			}
			hasW3C = true
		case *propagatorBaggage:
			if hasBaggage {
				return
			}
			hasBaggage = true
		default:
			return
		}
	}
	if ddProp == nil && !hasW3C {
		// Baggage-only (or empty) already uses the O(1) lookupBaggageHeader fast path.
		return
	}
	p.singlePass = true
	p.ddProp = ddProp
	p.hasW3C = hasW3C
	p.hasBaggage = hasBaggage
	if ddProp != nil && ddProp.cfg != nil {
		cfg := ddProp.cfg
		p.defaultDDHeaders = cfg.TraceHeader == DefaultTraceIDHeader &&
			cfg.ParentHeader == DefaultParentIDHeader &&
			cfg.PriorityHeader == DefaultPriorityHeader &&
			cfg.BaggagePrefix == DefaultBaggageHeaderPrefix
	}
}

// getPropagators returns a list of propagators based on ps, which is a comma seperated
// list of propagators. If the list doesn't contain any valid values, the
// default propagator will be returned. Any invalid values in the list will log
// a warning and be ignored.
func getPropagators(cfg *PropagatorConfig, ps string) ([]Propagator, string) {
	dd := &propagator{cfg}
	defaultPs := []Propagator{dd, &propagatorW3c{}, &propagatorBaggage{}}
	defaultPsName := "datadog,tracecontext,baggage"
	if cfg.B3 {
		defaultPs = append(defaultPs, &propagatorB3{})
		defaultPsName += ",b3"
	}
	if ps == "" {
		if prop := getDDorOtelConfig("propagationStyle"); prop != "" {
			ps = prop // use the generic DD_TRACE_PROPAGATION_STYLE if set
		} else {
			return defaultPs, defaultPsName // no env set, so use default from configuration
		}
	}
	ps = strings.ToLower(ps)
	if ps == "none" {
		return nil, ""
	}
	var list []Propagator
	var listNames []string
	if cfg.B3 {
		list = append(list, &propagatorB3{})
		listNames = append(listNames, "b3")
	}
	for v := range strings.SplitSeq(ps, ",") {
		switch v := strings.ToLower(v); v {
		case "datadog":
			list = append(list, dd)
			listNames = append(listNames, v)
		case "tracecontext":
			list = append(list, &propagatorW3c{})
			listNames = append(listNames, v)
		case "baggage":
			list = append(list, &propagatorBaggage{})
			listNames = append(listNames, v)
		case "b3", "b3multi":
			if !cfg.B3 {
				// propagatorB3 hasn't already been added, add a new one.
				list = append(list, &propagatorB3{})
				listNames = append(listNames, v)
			}
		case "b3 single header":
			list = append(list, &propagatorB3SingleHeader{})
			listNames = append(listNames, v)
		case "none":
			log.Warn("Propagator \"none\" has no effect when combined with other propagators. " +
				"To disable the propagator, set to `none`") //errtrack:ignore conflicting user configuration
		default:
			log.Warn("unrecognized propagator: %s\n", v) //errtrack:ignore invalid user configuration
		}
	}
	if len(list) == 0 {
		return defaultPs, defaultPsName // no valid propagators, so return default
	}
	return list, strings.Join(listNames, ",")
}

// Inject defines the Propagator to propagate SpanContext data
// out of the current process. The implementation propagates the
// TraceID and the current active SpanID, as well as the Span baggage.
func (p *chainedPropagator) Inject(spanCtx *SpanContext, carrier any) error {
	if spanCtx == nil {
		return ErrInvalidSpanContext
	}
	setLLMObsTagsForInjection(spanCtx)
	for _, v := range p.injectors {
		err := v.Inject(spanCtx, carrier)
		if err != nil {
			return err
		}
	}
	return nil
}

// Extract implements Propagator. This method will attempt to extract a span context
// based on the precedence order of the propagators. Generally, the first valid
// trace context that could be extracted will be returned. However, the W3C tracestate
// header value will always be extracted and stored in the local trace context even if
// a previous propagator has succeeded so long as the trace-ids match.
// Furthermore, if we have already successfully extracted a trace context and a
// subsequent trace context has conflicting trace information, such information will
// be relayed in the returned SpanContext with a SpanLink.
//
// When DD_TRACE_PROPAGATION_BEHAVIOR_EXTRACT=ignore, this method returns nil, nil.
// Callers should treat a nil context with no error as equivalent to no incoming
// trace context being present.
func (p *chainedPropagator) Extract(carrier any) (*SpanContext, error) {
	if p.propagationBehaviorExtract == propagationBehaviorExtractIgnore {
		return nil, nil
	}

	incomingCtx, producer, err := p.extractIncomingSpanContext(carrier)
	if err != nil {
		return nil, err
	}

	// "restart" propagation behavior starts a new trace with a new trace ID
	// and sampling decision. The incoming context is referenced via a span
	// link. Baggage is propagated.
	//
	// If incomingCtx is nil or baggage-only (no upstream trace context), there
	// is no trace to link to, so fall through to continue behavior.
	if p.propagationBehaviorExtract == propagationBehaviorExtractRestart && incomingCtx != nil && !incomingCtx.baggageOnly { // +checklocksignore - Initialization time, freshly extracted ctx not yet shared.
		ctx := &SpanContext{
			baggageOnly: true, // signals spanStart to generate new traceID/spanID
		}

		link := SpanLink{
			TraceID:     incomingCtx.TraceIDLower(),
			TraceIDHigh: incomingCtx.TraceIDUpper(),
			SpanID:      incomingCtx.SpanID(),
			Attributes: map[string]string{
				"reason":          "propagation_behavior_extract",
				"context_headers": getPropagatorName(producer),
			},
		}
		if trace := incomingCtx.trace; trace != nil {
			if prio := trace.priority.Load(); prio != nil && uint32(*prio) > 0 { // +checklocksignore - Initialization time, freshly extracted trace not yet shared.
				link.Flags = 1
			} else {
				link.Flags = 0
			}
			link.Tracestate = trace.propagatingTag(tracestateHeader)
		}
		ctx.spanLinks = []SpanLink{link}

		// incomingCtx.baggage is already fully populated here: extractIncomingSpanContext
		// extracts baggage unconditionally, independent of onlyExtractFirst and of the
		// trace-context extractor loop.
		if baggage := incomingCtx.baggage; len(baggage) > 0 { // +checklocksignore - Initialization time, freshly extracted ctx not yet shared.
			ctx.baggage = maps.Clone(baggage) // +checklocksignore - Initialization time, not shared yet.
			atomic.StoreUint32(&ctx.hasBaggage, 1)
		}
		if illmobs.Enabled() {
			deleteLLMObsBaggage(ctx)
		}

		return ctx, nil
	}

	// A baggage-only context under "restart" has no trace to restart, but its
	// LLMObs context must still not be continued.
	if p.propagationBehaviorExtract == propagationBehaviorExtractRestart && incomingCtx != nil && illmobs.Enabled() {
		deleteLLMObsBaggage(incomingCtx)
	}

	// "continue" continues the trace from the incoming context. Baggage is
	// propagated.
	return incomingCtx, nil
}

// extractBaggage runs only the baggage propagator against the carrier and
// returns the extracted items. Baggage is orthogonal to trace-context
// propagation, so extractIncomingSpanContext calls this once, up front,
// independent of extractor order and of onlyExtractFirst.
func (p *chainedPropagator) extractBaggage(carrier any) map[string]string {
	for _, v := range p.extractors {
		if _, isBaggage := v.(*propagatorBaggage); !isBaggage {
			continue
		}
		if baggageCtx, err := v.Extract(carrier); err == nil && baggageCtx != nil {
			return baggageCtx.baggage // +checklocksignore - Initialization time, freshly extracted ctx not yet shared.
		}
		break // there is only one baggage propagator
	}
	return nil
}

// extractIncomingSpanContext walks the configured extractors and returns the
// first successfully extracted span context, along with the propagator that
// produced it. When multiple propagators read the same trace-id only the
// propagator that created the ctx is returned, not subsequent ones that
// enriched it.
func (p *chainedPropagator) extractIncomingSpanContext(carrier any) (*SpanContext, Propagator, error) {
	if p.singlePass {
		if reader, ok := carrier.(TextMapReader); ok {
			return p.extractIncomingSpanContextSinglePass(reader)
		}
	}
	// Baggage is orthogonal to trace-context propagation: extract it once, up
	// front, so it survives regardless of extractor order or of onlyExtractFirst
	// short-circuiting the loop below.
	pendingBaggage := p.extractBaggage(carrier)

	var ctx *SpanContext
	var producer Propagator // propagator that produced ctx
	var links []SpanLink

	for _, v := range p.extractors {
		if _, isBaggage := v.(*propagatorBaggage); isBaggage {
			continue // already handled by extractBaggage above
		}

		// If incomingCtx is nil, no extraction has run yet
		firstExtraction := (ctx == nil)
		extractedCtx, err := v.Extract(carrier)

		if firstExtraction {
			// Hard errors always bail immediately, regardless of onlyExtractFirst.
			// ErrSpanContextNotFound falls through to try the next extractor either
			// way: onlyExtractFirst only stops the loop once a context is actually
			// found below, it does not skip failed extractors (see PR #2339).
			if err != nil && err != ErrSpanContextNotFound {
				return nil, nil, err
			}
			if extractedCtx != nil {
				ctx, producer = extractedCtx, v
				if p.onlyExtractFirst {
					break
				}
			}
		} else { // A trace context was already extracted by a previous propagator
			// When trace IDs match, merge W3C tracestate and resolve parent ID conflicts.
			// When trace IDs differ, create span links to preserve the terminated context.
			if extractedCtx.TraceID() == ctx.TraceID() {
				if pW3C, ok := v.(*propagatorW3c); ok {
					pW3C.propagateTracestate(ctx, extractedCtx)
					// W3C and Datadog headers may specify different parent span IDs.
					// Prefer W3C's span ID for parenting, and record the Datadog span ID as reparentID.
					if extractedCtx.SpanID() != ctx.SpanID() {
						var ddCtx *SpanContext
						if ddp := getDatadogPropagator(p); ddp != nil {
							if ddSpanCtx, err := ddp.Extract(carrier); err == nil {
								ddCtx = ddSpanCtx
							}
						}
						overrideDatadogParentID(ctx, extractedCtx, ddCtx)
					}
				}
			} else if extractedCtx != nil { // Trace IDs do not match - create span links
				link := SpanLink{TraceID: extractedCtx.TraceIDLower(), SpanID: extractedCtx.SpanID(), TraceIDHigh: extractedCtx.TraceIDUpper(), Attributes: map[string]string{"reason": "terminated_context", "context_headers": getPropagatorName(v)}}
				if trace := extractedCtx.trace; trace != nil {
					if p := trace.priority.Load(); p != nil && uint32(*p) > 0 { // +checklocksignore - Initialization time, freshly extracted trace not yet shared.
						link.Flags = 1
					} else {
						link.Flags = 0
					}
					link.Tracestate = extractedCtx.trace.propagatingTag(tracestateHeader)
				}
				links = append(links, link)
			}
		}
	}

	if ctx == nil {
		if len(pendingBaggage) > 0 {
			ctx := &SpanContext{
				baggage:     pendingBaggage, // +checklocksignore - Initialization time, not shared yet.
				baggageOnly: true,           // +checklocksignore - Initialization time, not shared yet.
			}
			atomic.StoreUint32(&ctx.hasBaggage, 1)
			return ctx, nil, nil
		}
		// 0 successful extractions
		return nil, nil, ErrSpanContextNotFound
	}
	if len(pendingBaggage) > 0 {
		if ctx.baggage == nil { // +checklocksignore - Initialization time, freshly extracted ctx not yet shared.
			// Common case: no OT "ot-baggage-<key>" headers were extracted, so
			// pendingBaggage can be taken directly instead of copied into a new map.
			ctx.baggage = pendingBaggage // +checklocksignore - Initialization time, freshly extracted ctx not yet shared.
		} else {
			// ctx.baggage already holds OT-baggage items; merge, don't replace.
			maps.Copy(ctx.baggage, pendingBaggage) // +checklocksignore - Initialization time, freshly extracted ctx not yet shared.
		}
		atomic.StoreUint32(&ctx.hasBaggage, 1)
	}

	if len(links) > 0 {
		ctx.spanLinks = links // +checklocksignore - Initialization time, freshly extracted ctx not yet shared.
	}
	if log.DebugEnabled() { // safeDebugString is not cheap; avoid it when debug logging is off.
		log.Debug("Extracted span context: %s", ctx.safeDebugString())
	}
	return ctx, producer, nil
}

// singlePassExtractScratch collects header values for Datadog, W3C tracecontext,
// and W3C baggage extractors in a single pass over the carrier. For built-in
// carriers (TextMapCarrier, HTTPHeadersCarrier) it stays on the stack and avoids
// ForeachKey closure allocations entirely.
type singlePassExtractScratch struct {
	dd              datadogExtractScratch
	w3c             w3cExtractScratch
	baggageHeader   string
	otBaggage       map[string]string
	otBaggageBytes  int
	otBaggageWarned bool
}

func (s *singlePassExtractScratch) visitDefault(p *chainedPropagator, k, v string) {
	switch len(k) {
	case baggageKeyLen: // 7: "baggage"
		if p.hasBaggage && strings.EqualFold(k, "baggage") {
			s.baggageHeader = v
		}
		return
	case len(tracestateHeader): // 10: "tracestate"
		if p.hasW3C && s.w3c.err == nil && strings.EqualFold(k, tracestateHeader) {
			s.w3c.stateHeader = v
		}
		return
	case len(traceparentHeader): // 11: "traceparent" (or empty "ot-baggage-")
		if p.hasW3C && s.w3c.err == nil && strings.EqualFold(k, traceparentHeader) {
			if s.w3c.parentHeader != "" {
				s.w3c.err = ErrSpanContextCorrupted
			} else {
				s.w3c.parentHeader = v
			}
			return
		}
	case len(traceTagsHeader): // 14: "x-datadog-tags"
		if p.ddProp != nil && s.dd.err == nil && strings.EqualFold(k, traceTagsHeader) {
			s.dd.addTagsHeader(v)
			return
		}
	case len(originHeader): // 16: "x-datadog-origin"
		if p.ddProp != nil && s.dd.err == nil && strings.EqualFold(k, originHeader) {
			s.dd.origin = v
			return
		}
	case len(DefaultTraceIDHeader): // 18: "x-datadog-trace-id"
		if p.ddProp != nil && s.dd.err == nil && strings.EqualFold(k, DefaultTraceIDHeader) {
			lowerTid, err := parseUint64(v)
			if err != nil {
				s.dd.err = ErrSpanContextCorrupted
			} else {
				s.dd.traceID.SetLower(lowerTid)
			}
			return
		}
	case len(DefaultParentIDHeader): // 19: "x-datadog-parent-id"
		if p.ddProp != nil && s.dd.err == nil && strings.EqualFold(k, DefaultParentIDHeader) {
			spanID, err := parseUint64(v)
			if err != nil {
				s.dd.err = ErrSpanContextCorrupted
			} else {
				s.dd.spanID = spanID
			}
			return
		}
	case len(DefaultPriorityHeader): // 27: "x-datadog-sampling-priority"
		if p.ddProp != nil && s.dd.err == nil && strings.EqualFold(k, DefaultPriorityHeader) {
			priority, err := strconv.Atoi(v)
			if err != nil {
				s.dd.err = ErrSpanContextCorrupted
			} else {
				s.dd.priority = priority
				s.dd.hasPriority = true
			}
			return
		}
	}
	if (p.ddProp != nil && s.dd.err == nil || p.hasW3C && s.w3c.err == nil) &&
		len(k) >= len(DefaultBaggageHeaderPrefix) && (k[0] == 'o' || k[0] == 'O') {
		if after, ok := cutPrefixFold(k, DefaultBaggageHeaderPrefix); ok {
			s.otBaggage, s.otBaggageBytes, s.otBaggageWarned = addOTBaggageItem(
				s.otBaggage, s.otBaggageBytes, s.otBaggageWarned, strings.ToLower(after), v,
			)
		}
	}
}

func (s *singlePassExtractScratch) visitCustom(p *chainedPropagator, k, v string) {
	if p.hasBaggage && len(k) == baggageKeyLen && strings.EqualFold(k, "baggage") {
		s.baggageHeader = v
	}
	if p.ddProp != nil && s.dd.err == nil {
		s.dd.visit(p.ddProp.cfg, k, v)
	}
	if p.hasW3C && s.w3c.err == nil {
		s.w3c.visit(k, v)
	}
}

// scanSinglePassReader isolates the ForeachKey closure for non-built-in
// TextMapReader implementations so the scratch value in
// extractIncomingSpanContextSinglePass does not escape on TextMapCarrier or
// HTTPHeadersCarrier.
func (p *chainedPropagator) scanSinglePassReader(reader TextMapReader, useDefault bool) (singlePassExtractScratch, error) {
	var s singlePassExtractScratch
	err := reader.ForeachKey(func(k, v string) error {
		if useDefault {
			s.visitDefault(p, k, v)
		} else {
			s.visitCustom(p, k, v)
		}
		return nil
	})
	return s, err
}

func (p *chainedPropagator) extractIncomingSpanContextSinglePass(reader TextMapReader) (*SpanContext, Propagator, error) {
	useDefault := p.ddProp == nil || p.defaultDDHeaders
	var s singlePassExtractScratch
	switch c := reader.(type) {
	case TextMapCarrier:
		if useDefault {
			for k, v := range c {
				s.visitDefault(p, k, v)
			}
		} else {
			for k, v := range c {
				s.visitCustom(p, k, v)
			}
		}
	case HTTPHeadersCarrier:
		if useDefault {
			for k, vals := range c {
				for _, v := range vals {
					s.visitDefault(p, k, v)
				}
			}
		} else {
			for k, vals := range c {
				for _, v := range vals {
					s.visitCustom(p, k, v)
				}
			}
		}
	default:
		var err error
		s, err = p.scanSinglePassReader(reader, useDefault)
		if err != nil {
			return nil, nil, err
		}
	}

	var pendingBaggage map[string]string
	if p.hasBaggage && s.baggageHeader != "" {
		pendingBaggage = parseBaggageHeader(s.baggageHeader)
	}

	var (
		ctx         *SpanContext
		producer    Propagator
		links       []SpanLink
		ddCtx       *SpanContext
		ddFinalized bool
	)

	for _, v := range p.extractors {
		var (
			extractedCtx *SpanContext
			err          error
		)
		switch prop := v.(type) {
		case *propagatorBaggage:
			continue
		case *propagator:
			extractedCtx, err = s.dd.finalize(prop.cfg, s.otBaggage)
			ddCtx = extractedCtx
			ddFinalized = true
		case *propagatorW3c:
			extractedCtx, err = s.w3c.finalize(s.otBaggage)
		}

		firstExtraction := ctx == nil
		if firstExtraction {
			if err != nil && err != ErrSpanContextNotFound {
				return nil, nil, err
			}
			if extractedCtx != nil {
				ctx, producer = extractedCtx, v
				if p.onlyExtractFirst {
					break
				}
			}
		} else {
			if extractedCtx.TraceID() == ctx.TraceID() {
				if pW3C, ok := v.(*propagatorW3c); ok {
					pW3C.propagateTracestate(ctx, extractedCtx)
					if extractedCtx.SpanID() != ctx.SpanID() {
						if p.ddProp != nil && !ddFinalized {
							ddCtx, _ = s.dd.finalize(p.ddProp.cfg, s.otBaggage)
							ddFinalized = true
						}
						overrideDatadogParentID(ctx, extractedCtx, ddCtx)
					}
				}
			} else if extractedCtx != nil {
				link := SpanLink{TraceID: extractedCtx.TraceIDLower(), SpanID: extractedCtx.SpanID(), TraceIDHigh: extractedCtx.TraceIDUpper(), Attributes: map[string]string{"reason": "terminated_context", "context_headers": getPropagatorName(v)}}
				if trace := extractedCtx.trace; trace != nil {
					if prio := trace.priority.Load(); prio != nil && uint32(*prio) > 0 { // +checklocksignore - Initialization time, freshly extracted trace not yet shared.
						link.Flags = 1
					} else {
						link.Flags = 0
					}
					link.Tracestate = extractedCtx.trace.propagatingTag(tracestateHeader)
				}
				links = append(links, link)
			}
		}
	}

	if ctx == nil {
		if len(pendingBaggage) > 0 {
			ctx := &SpanContext{
				baggage:     pendingBaggage, // +checklocksignore - Initialization time, not shared yet.
				baggageOnly: true,           // +checklocksignore - Initialization time, not shared yet.
			}
			atomic.StoreUint32(&ctx.hasBaggage, 1)
			return ctx, nil, nil
		}
		return nil, nil, ErrSpanContextNotFound
	}
	if len(pendingBaggage) > 0 {
		if ctx.baggage == nil { // +checklocksignore - Initialization time, freshly extracted ctx not yet shared.
			ctx.baggage = pendingBaggage // +checklocksignore - Initialization time, freshly extracted ctx not yet shared.
		} else {
			maps.Copy(ctx.baggage, pendingBaggage) // +checklocksignore - Initialization time, freshly extracted ctx not yet shared.
		}
		atomic.StoreUint32(&ctx.hasBaggage, 1)
	}
	if len(links) > 0 {
		ctx.spanLinks = links // +checklocksignore - Initialization time, freshly extracted ctx not yet shared.
	}
	if log.DebugEnabled() {
		log.Debug("Extracted span context: %s", ctx.safeDebugString())
	}
	return ctx, producer, nil
}

// cutPrefixFold reports whether s starts with prefix, ignoring case, and if so
// returns s with the prefix removed. Unlike strings.ToLower+CutPrefix, it never
// allocates a lowercased copy of s.
func cutPrefixFold(s, prefix string) (string, bool) {
	if len(s) < len(prefix) {
		return "", false // required: keeps the s[:len(prefix)] slice below from panicking
	}
	if !strings.EqualFold(s[:len(prefix)], prefix) {
		return "", false
	}
	return s[len(prefix):], true
}

func getPropagatorName(p Propagator) string {
	switch p.(type) {
	case *propagator:
		return "datadog"
	case *propagatorB3:
		return "b3multi"
	case *propagatorB3SingleHeader:
		return "b3"
	case *propagatorW3c:
		return "tracecontext"
	case *propagatorBaggage:
		return "baggage"
	default:
		return ""
	}
}

// propagateTracestate will add the tracestate propagating tag to the given
// *spanContext. The W3C trace context will be extracted from the provided
// carrier. The trace id of this W3C trace context must match the trace id
// provided by the given *spanContext. If it matches, then the tracestate
// will be re-composed based on the composition of the given *spanContext,
// but will include the non-DD vendors in the W3C trace context's tracestate.
func (p *propagatorW3c) propagateTracestate(ctx *SpanContext, w3cCtx *SpanContext) {
	if w3cCtx == nil {
		return // It's not valid, so ignore it.
	}
	if ctx.TraceID() != w3cCtx.TraceID() {
		return // The trace-ids must match.
	}
	if w3cCtx.trace == nil {
		return // this shouldn't happen, since it should have a propagating tag already
	}
	if ctx.trace == nil {
		ctx.trace = newTrace()
	}
	// Get the tracestate header from extracted w3C context, and propagate
	// it to the span context that will be returned.
	// Note: Other trace context fields like sampling priority, propagated tags,
	// and origin will remain unchanged.
	ts := w3cCtx.trace.propagatingTag(tracestateHeader)
	// On the dual-header path (both Datadog and W3C headers, same trace ID) the
	// Datadog context wins extraction and carries no ot= of its own, while the
	// inbound OTel sampling decision was parsed onto the W3C context. Carry it
	// over so composeTracestate re-emits it; otherwise it strips the inbound ot=
	// from the raw tracestate and the threshold is lost.
	if crv, cth, _ := ctx.trace.otelTracestate(); crv == nil && cth == nil {
		wrv, wth, wunknown := w3cCtx.trace.otelTracestate()
		var rv, th uint64
		if wrv != nil {
			rv = *wrv
		}
		if wth != nil {
			th = *wth
		}
		ctx.trace.setOtelUpstream(rv, wrv != nil, th, wth != nil, wunknown)
	}
	priority, _ := ctx.SamplingPriority()
	setPropagatingTag(ctx, tracestateHeader, composeTracestate(ctx, priority, ts))
	ctx.isRemote = (w3cCtx.isRemote)
}

// propagator implements Propagator and injects/extracts span contexts
// using datadog headers. Only TextMap carriers are supported.
type propagator struct {
	cfg *PropagatorConfig
}

func (p *propagator) Inject(spanCtx *SpanContext, carrier any) error {
	if spanCtx == nil {
		return ErrInvalidSpanContext
	}
	switch c := carrier.(type) {
	case TextMapWriter:
		return p.injectTextMap(spanCtx, c)
	default:
		return ErrInvalidCarrier
	}
}

func (p *propagator) injectTextMap(spanCtx *SpanContext, writer TextMapWriter) error {
	ctx := spanCtx
	if ctx.traceID.Empty() || ctx.spanID == 0 {
		return ErrInvalidSpanContext
	}
	// propagate the TraceID and the current active SpanID
	// traceID.Upper is immutable after span creation, so check before writing:
	// the read of propagatingTag is lock-free, and skipping the write avoids
	// the CoW allocation on every Inject call.
	if ctx.traceID.HasUpper() {
		upper := ctx.traceID.UpperHex()
		if ctx.trace == nil || ctx.trace.propagatingTag(keyTraceID128) != upper {
			setPropagatingTag(ctx, keyTraceID128, upper)
		}
	} else if ctx.trace != nil && ctx.trace.hasPropagatingTag(keyTraceID128) {
		ctx.trace.unsetPropagatingTag(keyTraceID128)
	}
	writer.Set(p.cfg.TraceHeader, strconv.FormatUint(ctx.traceID.Lower(), 10))
	writer.Set(p.cfg.ParentHeader, strconv.FormatUint(ctx.spanID, 10))
	if sp, ok := ctx.SamplingPriority(); ok {
		writer.Set(p.cfg.PriorityHeader, strconv.Itoa(sp))
	}
	if ctx.origin != "" { // +checklocksignore - Read-only after init.
		writer.Set(originHeader, ctx.origin) // +checklocksignore - Read-only after init.
	}
	baggageItems, baggageBytes := 0, 0
	ctx.ForeachBaggageItem(func(k, v string) bool {
		// Cap at baggageMaxItems/baggageMaxBytes the same way
		// propagatorBaggage.injectTextMap already does for the "baggage"
		// header -- this prefix path had no such limit.
		if baggageItemCapped(baggageItems) {
			return false
		}
		// Percent-encode as propagatorBaggage.injectTextMap does for the
		// "baggage" header, so a decoded control byte (e.g. a CRLF from
		// percent-decoded baggage) can't reach the header name/value
		// verbatim and poison the request. Keys use the legacy safe set
		// because this extractor percent-decodes keys.
		ek, ev := encodeLegacyKey(k), encodeValue(v)
		// The header name carries p.cfg.BaggagePrefix on top of the encoded
		// key, so it must count toward the byte cap too -- otherwise the
		// actual emitted bytes (prefix + key + value, times up to
		// baggageMaxItems headers) can exceed baggageMaxBytes even though
		// this check passes.
		addBytes := len(p.cfg.BaggagePrefix) + len(ek) + len(ev)
		if baggageByteCapped(baggageBytes, addBytes) {
			return false
		}
		writer.Set(p.cfg.BaggagePrefix+ek, ev)
		baggageBytes += addBytes
		baggageItems++
		return true
	})
	if p.cfg.MaxTagsHeaderLen <= 0 {
		return nil
	}
	if s := p.marshalPropagatingTags(ctx); len(s) > 0 {
		writer.Set(traceTagsHeader, s)
	}
	return nil
}

// marshalPropagatingTags marshals all propagating tags included in ctx to a comma separated string
func (p *propagator) marshalPropagatingTags(ctx *SpanContext) string {
	if ctx.trace == nil {
		return ""
	}
	if cached := ctx.trace.rawTagsCache.Load(); cached != nil && len(cached.header) <= p.cfg.MaxTagsHeaderLen {
		return cached.header
	}

	gen := ctx.trace.propagatingTagsGen.Load()
	tags := ctx.trace.loadPropagatingTags()
	if len(tags) == 0 {
		ctx.trace.cacheRawTagsHeader(gen, "")
		return ""
	}

	estLen := 0
	for k, v := range tags {
		if k == tracestateHeader || k == traceparentHeader {
			continue
		}
		if estLen > 0 {
			estLen++
		}
		estLen += len(k) + 1 + len(v)
	}
	var sb strings.Builder
	if estLen > 0 {
		sb.Grow(min(estLen, p.cfg.MaxTagsHeaderLen+2))
	}

	var properr string
	for k, v := range tags {
		if k == tracestateHeader || k == traceparentHeader {
			continue // don't propagate W3C headers with the DD propagator
		}
		if err := isValidPropagatableTag(k, v); err != nil {
			log.Warn("Won't propagate tag %q: %s", k, err.Error()) //errtrack:ignore invalid tag on a request path
			properr = "encoding_error"
			continue
		}
		if tagLen := sb.Len() + len(k) + len(v); tagLen > p.cfg.MaxTagsHeaderLen {
			sb.Reset()
			log.Warn("Won't propagate tag %q: %q length is (%d) which exceeds the maximum len of (%d).", k, v, tagLen, p.cfg.MaxTagsHeaderLen) //errtrack:ignore oversized tag on a request path
			properr = "inject_max_size"
			break
		}
		if sb.Len() > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(k)
		sb.WriteByte('=')
		sb.WriteString(v)
	}
	if properr != "" {
		ctx.trace.setTag(keyPropagationError, properr)
		return sb.String()
	}
	res := sb.String()
	ctx.trace.cacheRawTagsHeader(gen, res)
	return res
}

func (p *propagator) Extract(carrier any) (*SpanContext, error) {
	switch c := carrier.(type) {
	case TextMapReader:
		return p.extractTextMap(c)
	default:
		return nil, ErrInvalidCarrier
	}
}

// baggageItemCapped reports whether items already accepted has reached
// baggageMaxItems. Shared by the ot-baggage-<key> extractors and injector so
// the cap isn't hand-rolled at each call site.
func baggageItemCapped(items int) bool {
	return items >= baggageMaxItems
}

// baggageByteCapped reports whether accepting addBytes more bytes on top of
// bytes already accepted would exceed baggageMaxBytes.
func baggageByteCapped(bytes, addBytes int) bool {
	return bytes+addBytes > baggageMaxBytes
}

// addOTBaggageItem stores a baggage item received under the legacy
// ot-baggage-<key> header prefix, enforcing the same baggageMaxItems/
// baggageMaxBytes limits that propagatorBaggage already enforces for the
// W3C "baggage" header, and percent-decoding key/val the same way
// propagatorBaggage.extractTextMap decodes the "baggage" header -- undoing
// the percent-encoding the injector above applies, so an inject/extract
// hop through this legacy prefix path is lossless. baggageBytes is the
// running total of accepted (still-encoded) key+value bytes, and warned
// tracks whether a limit has already been logged; both, and the (possibly
// newly allocated) map, are returned for the caller to store back into its
// scratch value. A carrier with thousands of ot-baggage-* headers past the
// limit would otherwise log a warning per header.
func addOTBaggageItem(baggage map[string]string, baggageBytes int, warned bool, key, val string) (map[string]string, int, bool) {
	if baggageItemCapped(len(baggage)) {
		if !warned {
			log.Warn("baggage item count exceeded limit (%d), dropping remaining ot-baggage-* items", baggageMaxItems) //errtrack:ignore request baggage exceeds a documented limit
		}
		return baggage, baggageBytes, true
	}
	if baggageByteCapped(baggageBytes, len(key)+len(val)) {
		if !warned {
			log.Warn("baggage byte limit exceeded (%d), dropping remaining ot-baggage-* items", baggageMaxBytes) //errtrack:ignore request baggage exceeds a documented limit
		}
		return baggage, baggageBytes, true
	}
	if baggage == nil {
		baggage = make(map[string]string, 1)
	}
	baggage[decodeBaggageField(key)] = decodeBaggageField(val)
	return baggage, baggageBytes + len(key) + len(val), warned
}

// decodeBaggageField percent-decodes a baggage key or value. A literal '+'
// stays a plus sign because the baggage grammar treats '+' as a token
// character, not a space (issue #5181). A bad escape sequence keeps the
// whole field raw, even when valid sequences are present, because
// url.PathUnescape is all-or-nothing. A foreign tracer can send a value
// that is not percent-encoded. Decoding such a value to "" corrupts it.
//
// The other tracers handle a bad escape differently: dd-trace-py decodes
// the valid sequences and keeps the invalid ones, and
// go.opentelemetry.io/otel/baggage rejects the whole member. Go keeps the
// wire text intact.
func decodeBaggageField(s string) string {
	if d, err := url.PathUnescape(s); err == nil {
		return d
	}
	return s
}

// datadogExtractScratch holds the fields extracted from incoming Datadog
// headers before a *SpanContext or *trace is allocated. For TextMapCarrier and
// HTTPHeadersCarrier it stays on the stack so requests without Datadog headers
// incur zero heap allocations.
type datadogExtractScratch struct {
	traceID            traceID
	spanID             uint64
	origin             string
	priority           int
	hasPriority        bool
	tagsHeader         string
	extraTagsHeaders   []string
	hasTagsHeader      bool
	err                error
	baggage            map[string]string
	baggageBytes       int
	baggageLimitWarned bool
}

func (s *datadogExtractScratch) addTagsHeader(v string) {
	if !s.hasTagsHeader {
		s.tagsHeader = v
		s.hasTagsHeader = true
		return
	}
	s.extraTagsHeaders = append(s.extraTagsHeaders, v)
}

func (s *datadogExtractScratch) visit(cfg *PropagatorConfig, k, v string) {
	switch {
	case len(k) == len(cfg.TraceHeader) && strings.EqualFold(k, cfg.TraceHeader):
		lowerTid, err := parseUint64(v)
		if err != nil {
			s.err = ErrSpanContextCorrupted
			return
		}
		s.traceID.SetLower(lowerTid)
	case len(k) == len(cfg.ParentHeader) && strings.EqualFold(k, cfg.ParentHeader):
		spanID, err := parseUint64(v)
		if err != nil {
			s.err = ErrSpanContextCorrupted
			return
		}
		s.spanID = spanID
	case len(k) == len(cfg.PriorityHeader) && strings.EqualFold(k, cfg.PriorityHeader):
		priority, err := strconv.Atoi(v)
		if err != nil {
			s.err = ErrSpanContextCorrupted
			return
		}
		s.priority = priority
		s.hasPriority = true
	case len(k) == len(originHeader) && strings.EqualFold(k, originHeader):
		s.origin = v
	case len(k) == len(traceTagsHeader) && strings.EqualFold(k, traceTagsHeader):
		s.addTagsHeader(v)
	default:
		if after, ok := cutPrefixFold(k, cfg.BaggagePrefix); ok {
			s.baggage, s.baggageBytes, s.baggageLimitWarned = addOTBaggageItem(s.baggage, s.baggageBytes, s.baggageLimitWarned, strings.ToLower(after), v)
		}
	}
}

func (s *datadogExtractScratch) finalize(cfg *PropagatorConfig, sharedOTBaggage map[string]string) (*SpanContext, error) {
	if s.err != nil {
		return nil, s.err
	}
	if s.spanID == 0 && s.origin != "synthetics" {
		return nil, ErrSpanContextNotFound
	}
	if !s.hasTagsHeader && s.traceID.Empty() {
		return nil, ErrSpanContextNotFound
	}
	var tr *trace
	var updated bool
	if s.hasTagsHeader {
		tr = unmarshalPropagatingTagsIntoTrace(tr, s.tagsHeader, cfg.MaxTagsHeaderLen)
		for _, extra := range s.extraTagsHeaders {
			tr = unmarshalPropagatingTagsIntoTrace(tr, extra, cfg.MaxTagsHeaderLen)
		}
	}
	if s.hasPriority {
		if tr == nil {
			tr = newTrace()
		}
		if tr.setSamplingPriority(s.priority, samplernames.Unknown) {
			updated = true
		}
	}
	if tr != nil {
		if tid := tr.propagatingTag(keyTraceID128); tid != "" {
			if err := validateTID(tid); err != nil {
				log.Debug("Invalid hex traceID: %s", err.Error())
				tr.unsetPropagatingTag(keyTraceID128)
			} else if err := s.traceID.SetUpperFromHex(tid); err != nil {
				log.Debug("Attempted to set an invalid hex traceID: %s", err.Error())
				tr.unsetPropagatingTag(keyTraceID128)
			}
		}
	}
	if s.traceID.Empty() {
		return nil, ErrSpanContextNotFound
	}
	s.traceID.cacheHex()
	ctx := &SpanContext{
		traceID: s.traceID,
		spanID:  s.spanID,
		origin:  s.origin, // +checklocksignore - Initialization time, freshly extracted ctx not yet shared.
		trace:   tr,
		updated: updated,
	}
	baggage := s.baggage
	if baggage == nil {
		baggage = sharedOTBaggage
	}
	if len(baggage) > 0 {
		ctx.baggage = baggage // +checklocksignore - Initialization time, freshly extracted ctx not yet shared.
		atomic.StoreUint32(&ctx.hasBaggage, 1)
	}
	return ctx, nil
}

func (p *propagator) scanReader(reader TextMapReader) (datadogExtractScratch, error) {
	var s datadogExtractScratch
	err := reader.ForeachKey(func(k, v string) error {
		s.visit(p.cfg, k, v)
		return s.err
	})
	return s, err
}

// extractTextMap parses the incoming Datadog headers into a stack-allocated
// scratch value and only allocates a *trace and *SpanContext once extraction
// has actually succeeded.
func (p *propagator) extractTextMap(reader TextMapReader) (*SpanContext, error) {
	var s datadogExtractScratch
	switch c := reader.(type) {
	case TextMapCarrier:
		for k, v := range c {
			s.visit(p.cfg, k, v)
			if s.err != nil {
				return nil, s.err
			}
		}
	case HTTPHeadersCarrier:
		for k, vals := range c {
			for _, v := range vals {
				s.visit(p.cfg, k, v)
				if s.err != nil {
					return nil, s.err
				}
			}
		}
	default:
		var err error
		s, err = p.scanReader(reader)
		if err != nil {
			return nil, err
		}
	}
	return s.finalize(p.cfg, nil)
}

func validateTID(tid string) error {
	if len(tid) != 16 {
		return fmt.Errorf("invalid length: %q", tid)
	}
	if !isValidID(tid) {
		return fmt.Errorf("malformed: %q", tid)
	}
	return nil
}

// getDatadogPropagator returns the Datadog Propagator
func getDatadogPropagator(cp *chainedPropagator) *propagator {
	for _, e := range cp.extractors {
		p, isDatadog := (e).(*propagator)
		if isDatadog {
			return p
		}
	}
	return nil
}

// overrideDatadogParentID overrides a context's:
// 1. span ID with the span ID extracted from W3C tracecontext headers; and
// 2. reparent ID with either:
//   - the reparent ID from W3C tracecontext headers (if set), or
//   - the span ID from Datadog headers (as fallback).
//
// reparent ID is the last known Datadog parent span ID, used by Datadog's
// backend to fix broken parent-child relationships when non-Datadog tracers
// in the path don't report spans to Datadog.
//
// SpanContexts are passed by reference to avoid copying lock information in
// the SpanContext type.
func overrideDatadogParentID(ctx, w3cCtx, ddCtx *SpanContext) {
	if ctx == nil || w3cCtx == nil || ddCtx == nil {
		return
	}
	// Read ddCtx.SpanID() before updating ctx.spanID so ddCtx may safely alias ctx.
	ddSpanID := ddCtx.SpanID()
	ctx.spanID = w3cCtx.spanID
	if w3cCtx.reparentID != "" {
		ctx.reparentID = w3cCtx.reparentID
	} else {
		ctx.reparentID = spanIDHexEncoded(ddSpanID, 16)
	}
}

// unmarshalPropagatingTags unmarshals tags from v into ctx, dropping the
// entire header if its length exceeds maxLen. A non-positive maxLen disables
// extraction (mirroring the inject side).
func unmarshalPropagatingTags(ctx *SpanContext, v string, maxLen int) {
	ctx.trace = unmarshalPropagatingTagsIntoTrace(ctx.trace, v, maxLen)
}

// unmarshalPropagatingTagsIntoTrace is the *trace-only counterpart of
// unmarshalPropagatingTags. It exists so extractors can accumulate propagating
// tags on a standalone *trace (created lazily via newTrace when t is nil)
// before a SpanContext is allocated, avoiding a premature SpanContext heap
// escape while a header is still being parsed. It returns the (possibly newly
// created) trace so callers can assign it back once extraction succeeds.
func unmarshalPropagatingTagsIntoTrace(t *trace, v string, maxLen int) *trace {
	if t == nil {
		t = newTrace()
	}
	if maxLen <= 0 {
		return t
	}
	if len(v) > maxLen {
		log.Warn("Did not extract %s, size limit exceeded: %d. Incoming tags will not be propagated further.", traceTagsHeader, maxLen) //errtrack:ignore incoming request tags exceed a documented limit
		t.setTag(keyPropagationError, "extract_max_size")
		return t
	}
	tags, verbatimValid, err := parsePropagatableTraceTagsWithValidity(v)
	if err != nil {
		log.Warn("Did not extract %q: %s. Incoming tags will not be propagated further.", traceTagsHeader, err.Error()) //errtrack:ignore invalid propagated input on a request path
		t.setTag(keyPropagationError, "decoding_error")
	}
	t.setExtractedPropagatingTags(tags, v, verbatimValid)
	return t
}

// setPropagatingTag adds the key value pair to the map of propagating tags on the trace,
// creating the map if one is not initialized.
func setPropagatingTag(ctx *SpanContext, k, v string) {
	if ctx.trace == nil {
		// extractors initialize a new spanContext, so the trace might be nil
		ctx.trace = newTrace()
	}
	ctx.trace.setPropagatingTag(k, v)
}

// setPropagatingTagUnsafe is like setPropagatingTag but writes directly into
// the map without copy-on-write. Caller must guarantee the trace is not yet
// shared with other goroutines (i.e. during extraction, before SpanContext is
// returned to the caller).
func setPropagatingTagUnsafe(ctx *SpanContext, k, v string) {
	if ctx.trace == nil {
		ctx.trace = newTrace()
	}
	ctx.trace.setPropagatingTagUnsafe(k, v)
}

const (
	b3TraceIDHeader = "x-b3-traceid"
	b3SpanIDHeader  = "x-b3-spanid"
	b3SampledHeader = "x-b3-sampled"
	b3SingleHeader  = "b3"
)

// propagatorB3 implements Propagator and injects/extracts span contexts
// using B3 headers. Only TextMap carriers are supported.
type propagatorB3 struct{}

func (p *propagatorB3) Inject(spanCtx *SpanContext, carrier any) error {
	if spanCtx == nil {
		return ErrInvalidSpanContext
	}
	switch c := carrier.(type) {
	case TextMapWriter:
		return p.injectTextMap(spanCtx, c)
	default:
		return ErrInvalidCarrier
	}
}

func (*propagatorB3) injectTextMap(spanCtx *SpanContext, writer TextMapWriter) error {
	if spanCtx == nil {
		return ErrInvalidSpanContext
	}
	ctx := spanCtx
	if ctx.traceID.Empty() || ctx.spanID == 0 {
		return ErrInvalidSpanContext
	}
	if !ctx.traceID.HasUpper() { // 64-bit trace id
		writer.Set(b3TraceIDHeader, fmt.Sprintf("%016x", ctx.traceID.Lower()))
	} else { // 128-bit trace id
		writer.Set(b3TraceIDHeader, ctx.TraceID())
	}
	writer.Set(b3SpanIDHeader, fmt.Sprintf("%016x", ctx.spanID))
	if p, ok := ctx.SamplingPriority(); ok {
		if p >= ext.PriorityAutoKeep {
			writer.Set(b3SampledHeader, "1")
		} else {
			writer.Set(b3SampledHeader, "0")
		}
	}
	return nil
}

func (p *propagatorB3) Extract(carrier any) (*SpanContext, error) {
	switch c := carrier.(type) {
	case TextMapReader:
		return p.extractTextMap(c)
	default:
		return nil, ErrInvalidCarrier
	}
}

func (*propagatorB3) extractTextMap(reader TextMapReader) (*SpanContext, error) {
	var ctx SpanContext
	err := reader.ForeachKey(func(k, v string) error {
		var err error
		switch {
		case strings.EqualFold(k, b3TraceIDHeader):
			if err := extractTraceID128(&ctx, v); err != nil {
				return nil
			}
		case strings.EqualFold(k, b3SpanIDHeader):
			ctx.spanID, err = strconv.ParseUint(v, 16, 64)
			if err != nil {
				return ErrSpanContextCorrupted
			}
		case strings.EqualFold(k, b3SampledHeader):
			priority, err := strconv.Atoi(v)
			if err != nil {
				return ErrSpanContextCorrupted
			}
			ctx.setSamplingPriority(priority, samplernames.Unknown)
		default:
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if ctx.traceID.Empty() || ctx.spanID == 0 {
		return nil, ErrSpanContextNotFound
	}
	return &ctx, nil
}

// propagatorB3 implements Propagator and injects/extracts span contexts
// using B3 headers. Only TextMap carriers are supported.
type propagatorB3SingleHeader struct{}

func (p *propagatorB3SingleHeader) Inject(spanCtx *SpanContext, carrier any) error {
	if spanCtx == nil {
		return ErrInvalidSpanContext
	}
	switch c := carrier.(type) {
	case TextMapWriter:
		return p.injectTextMap(spanCtx, c)
	default:
		return ErrInvalidCarrier
	}
}

func (*propagatorB3SingleHeader) injectTextMap(spanCtx *SpanContext, writer TextMapWriter) error {
	if spanCtx == nil {
		return ErrInvalidSpanContext
	}
	ctx := spanCtx
	if ctx.traceID.Empty() || ctx.spanID == 0 {
		return ErrInvalidSpanContext
	}
	sb := strings.Builder{}
	var traceID string
	if !ctx.traceID.HasUpper() { // 64-bit trace id
		traceID = fmt.Sprintf("%016x", ctx.traceID.Lower())
	} else { // 128-bit trace id
		traceID = ctx.TraceID()
	}
	sb.WriteString(fmt.Sprintf("%s-%016x", traceID, ctx.spanID))
	if p, ok := ctx.SamplingPriority(); ok {
		if p >= ext.PriorityAutoKeep {
			sb.WriteString("-1")
		} else {
			sb.WriteString("-0")
		}
	}
	writer.Set(b3SingleHeader, sb.String())
	return nil
}

func (p *propagatorB3SingleHeader) Extract(carrier any) (*SpanContext, error) {
	switch c := carrier.(type) {
	case TextMapReader:
		return p.extractTextMap(c)
	default:
		return nil, ErrInvalidCarrier
	}
}

func (*propagatorB3SingleHeader) extractTextMap(reader TextMapReader) (*SpanContext, error) {
	var ctx SpanContext
	err := reader.ForeachKey(func(k, v string) error {
		var err error
		switch {
		case strings.EqualFold(k, b3SingleHeader):
			b3Parts := strings.Split(v, "-")
			if len(b3Parts) >= 2 {
				if err = extractTraceID128(&ctx, b3Parts[0]); err != nil {
					return err
				}
				ctx.spanID, err = strconv.ParseUint(b3Parts[1], 16, 64)
				if err != nil {
					return ErrSpanContextCorrupted
				}
				if len(b3Parts) >= 3 {
					switch b3Parts[2] {
					case "":
						break
					case "1", "d": // Treat 'debug' traces as priority 1
						ctx.setSamplingPriority(ext.PriorityAutoKeep, samplernames.Unknown)
					case "0":
						ctx.setSamplingPriority(ext.PriorityAutoReject, samplernames.Unknown)
					default:
						return ErrSpanContextCorrupted
					}
				}
			} else {
				return ErrSpanContextCorrupted
			}
		default:
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if ctx.traceID.Empty() || ctx.spanID == 0 {
		return nil, ErrSpanContextNotFound
	}
	return &ctx, nil
}

const (
	traceparentHeader = "traceparent"
	tracestateHeader  = "tracestate"
	// tracestateDDMaxSize bounds the length of the `dd=` list-entry in
	// tracestate.
	tracestateDDMaxSize = 256
	// tracestateOTValueMaxSize bounds the length of the `ot=` list-member
	// value, excluding the `ot=` key. The OpenTelemetry spec limits the value
	// to 256 characters:
	// https://opentelemetry.io/docs/specs/otel/trace/tracestate-handling/#value
	tracestateOTValueMaxSize = 256
	// tracestateMaxSize bounds the total length of an incoming tracestate
	// header. Headers larger than this are dropped entirely rather than
	// stored and re-propagated.
	tracestateMaxSize = 4096
	// tracestateMemberMaxSize bounds the length of a single non-dd list-member
	// kept from an incoming tracestate, per the W3C recommendation.
	tracestateMemberMaxSize = 512
	// tracestateHeaderReserve is the byte budget consumed by the fixed dd= prefix
	// (e.g. "dd=s:1;p:<16-hex-chars>") before any t.* tag entries are written.
	tracestateHeaderReserve = 28
)

// propagatorW3c implements Propagator and injects/extracts span contexts
// using W3C tracecontext/traceparent headers. Only TextMap carriers are supported.
type propagatorW3c struct{}

func (p *propagatorW3c) Inject(spanCtx *SpanContext, carrier any) error {
	if spanCtx == nil {
		return ErrInvalidSpanContext
	}
	switch c := carrier.(type) {
	case TextMapWriter:
		return p.injectTextMap(spanCtx, c)
	default:
		return ErrInvalidCarrier
	}
}

// injectTextMap propagates span context attributes into the writer,
// in the format of the traceparentHeader and tracestateHeader.
// traceparentHeader encodes W3C Trace Propagation version, 128-bit traceID,
// spanID, and a flags field, which supports 8 unique flags.
// The current specification only supports a single flag called sampled,
// which is equal to 00000001 when no other flag is present.
// tracestateHeader is a comma-separated list of list-members with a <key>=<value> format,
// where each list-member is managed by a vendor or instrumentation library.
func (*propagatorW3c) injectTextMap(spanCtx *SpanContext, writer TextMapWriter) error {
	if spanCtx == nil {
		return ErrInvalidSpanContext
	}
	ctx := spanCtx
	if ctx.traceID.Empty() || ctx.spanID == 0 {
		return ErrInvalidSpanContext
	}
	flags := ""
	p, ok := ctx.SamplingPriority()
	if ok && p >= ext.PriorityAutoKeep {
		flags = "01"
	} else {
		flags = "00"
	}

	var traceID string
	if ctx.traceID.HasUpper() {
		upper := ctx.traceID.UpperHex()
		if ctx.trace == nil || ctx.trace.propagatingTag(keyTraceID128) != upper {
			setPropagatingTag(ctx, keyTraceID128, upper)
		}
		traceID = ctx.TraceID()
	} else {
		traceID = ctx.TraceID()
		if ctx.trace != nil && ctx.trace.hasPropagatingTag(keyTraceID128) {
			ctx.trace.unsetPropagatingTag(keyTraceID128)
		}
	}
	writer.Set(traceparentHeader, fmt.Sprintf("00-%s-%016x-%v", traceID, ctx.spanID, flags))
	// if context priority / origin / tags were updated after extraction,
	// or if there is a span on the trace
	// or the tracestateHeader doesn't start with `dd=`
	// we need to recreate tracestate
	if ctx.updated ||
		(!ctx.isRemote || ctx.isRemote && ctx.trace != nil && ctx.trace.root != nil) ||
		(ctx.trace != nil && !strings.HasPrefix(ctx.trace.propagatingTag(tracestateHeader), "dd=")) ||
		ctx.trace.propagatingTagsLen() == 0 {
		// compose a new value for the tracestate
		writer.Set(tracestateHeader, composeTracestate(ctx, p, ctx.trace.propagatingTag(tracestateHeader)))
	} else {
		// use a cached value for the tracestate (e.g., no updating p: key)
		writer.Set(tracestateHeader, ctx.trace.propagatingTag(tracestateHeader))
	}
	return nil
}

// sanitizeTagKey sanitizes a W3C tracestate tag key.
// Equivalent to regexp: ,|=|[^\x20-\x7E]+
//   - 0x00–0x1F, 0x7F: collapse consecutive bytes to '_'
//   - ',', '=': replace with '_' (no collapse)
//   - non-ASCII rune (> 0x7E): collapse
//   - all others (0x20–0x7E minus ',','='): passthrough
func sanitizeTagKey(s string) string { return sanitizeW3C(s, &keyLUT) }

// sanitizeTagValue sanitizes a W3C tracestate tag value.
// Equivalent to regexp: ,|;|~|[^\x20-\x7E]+
//   - 0x00–0x1F, 0x7F: collapse to '_'
//   - ',', ';', '~': replace with '_' (no collapse)
//   - '=': replace with '~' (no collapse)
//   - non-ASCII rune: collapse
//   - all others: passthrough
func sanitizeTagValue(s string) string { return sanitizeW3C(s, &valueLUT) }

// sanitizeOrigin sanitizes the W3C tracestate origin field.
// Equivalent to regexp: ,|~|;|[^\x21-\x7E]+
//   - 0x00–0x20 (space included), 0x7F: collapse to '_'
//   - ',', ';', '~': replace with '_' (no collapse)
//   - '=': replace with '~' (no collapse)
//   - non-ASCII rune: collapse
//   - all others (0x21–0x7E minus ',',';','~','='): passthrough
func sanitizeOrigin(s string) string { return sanitizeW3C(s, &originLUT) }

// keyLUT, valueLUT, originLUT classify ASCII bytes (indices 0–127) for the
// W3C tracestate sanitizers above.
//
// Encoding: 0x00 = passthrough; 0xFF = collapse (first of a run → '_', rest
// dropped); any other value = replace with that byte (no collapse).
var (
	// keyLUT: equivalent to ,|=|[^\x20-\x7E]+
	keyLUT = func() [128]uint8 {
		var t [128]uint8
		for i := range 0x20 { // 0x00–0x1F: collapse
			t[i] = 0xFF
		}
		t[','] = '_'
		t['='] = '_'
		t[0x7F] = 0xFF // 0x7F: collapse
		return t
	}()

	// valueLUT: equivalent to ,|;|~|[^\x20-\x7E]+
	valueLUT = func() [128]uint8 {
		var t [128]uint8
		for i := range 0x20 { // 0x00–0x1F: collapse
			t[i] = 0xFF
		}
		t[','] = '_'
		t[';'] = '_'
		t['~'] = '_'
		t['='] = '~' // '=' encodes as '~'
		t[0x7F] = 0xFF
		return t
	}()

	// originLUT: equivalent to ,|~|;|[^\x21-\x7E]+
	originLUT = func() [128]uint8 {
		var t [128]uint8
		for i := range 0x21 { // 0x00–0x20 (space included): collapse
			t[i] = 0xFF
		}
		t[','] = '_'
		t[';'] = '_'
		t['~'] = '_'
		t['='] = '~'
		t[0x7F] = 0xFF
		return t
	}()
)

// sanitizeW3C applies LUT-driven sanitization to s.
//
// State transitions (inRun tracks whether we are in a collapse run):
//
//	normal + passthrough byte   → copy byte, stay normal
//	normal + single-replace byte → write replacement, stay normal
//	normal + collapse byte/rune  → write '_', enter inRun
//	inRun  + collapse byte/rune  → skip, stay inRun
//	inRun  + passthrough byte    → copy byte, exit inRun (normal)
//	inRun  + single-replace byte → write replacement, exit inRun (normal)
//
// Returns s unchanged (zero allocations) when no byte needs modification.
func sanitizeW3C(s string, lut *[128]uint8) string {
	// Scan for the first byte that needs modification; common case returns early.
	first := 0
	for first < len(s) && s[first] < utf8.RuneSelf && lut[s[first]] == 0 {
		first++
	}
	if first == len(s) {
		return s
	}

	var b strings.Builder
	b.Grow(len(s))
	b.WriteString(s[:first])

	inRun := false
	for i := first; i < len(s); {
		c := s[i]
		if c >= utf8.RuneSelf {
			// All non-ASCII runes collapse to '_' in every sanitizer (rune > 0x7E).
			_, size := utf8.DecodeRuneInString(s[i:])
			if !inRun {
				b.WriteByte('_')
				inRun = true
			}
			i += size
			continue
		}
		switch cls := lut[c]; cls {
		case 0:
			// Passthrough: bulk-skip the rest of the clean run.
			j := i + 1
			for j < len(s) && s[j] < utf8.RuneSelf && lut[s[j]] == 0 {
				j++
			}
			b.WriteString(s[i:j])
			inRun = false
			i = j
		case 0xFF:
			// Collapse: emit '_' only for the first byte of the run.
			if !inRun {
				b.WriteByte('_')
				inRun = true
			}
			i++
		default:
			// Single replace: emit the replacement byte; ends any active run.
			b.WriteByte(cls)
			inRun = false
			i++
		}
	}
	return b.String()
}

const (
	asciiUpperA = 65
	asciiUpperF = 70
	asciiLowerA = 97
	asciiLowerF = 102
	asciiZero   = 48
	asciiNine   = 57
)

// isValidID is used to verify that the input is a valid hex string.
// This is an equivalent check to the regexp ^[a-f0-9]+$
// In benchmarks, this function is roughly 10x faster than the equivalent
// regexp, which is why we split it out.
// isValidID is applicable for both trace and span IDs.
func isValidID(id string) bool {
	if len(id) == 0 {
		return false
	}

	for _, c := range id {
		ascii := int(c)
		if ascii < asciiZero || ascii > asciiLowerF || (ascii > asciiNine && ascii < asciiLowerA) {
			return false
		}
	}

	return true
}

// isValidIDCaseInsensitive is like isValidID but also accepts uppercase hex
// digits (equivalent to the regexp ^[0-9a-fA-F]+$). It is used by the W3C
// traceparent path, which no longer lowercases the header before validation;
// isValidID stays strict (lowercase-only) for the Datadog propagator's
// _dd.p.tid check, preserving that path's behavior.
func isValidIDCaseInsensitive(id string) bool {
	if len(id) == 0 {
		return false
	}
	for _, c := range id {
		ascii := int(c)
		if (ascii < asciiZero || ascii > asciiNine) &&
			(ascii < asciiUpperA || ascii > asciiUpperF) &&
			(ascii < asciiLowerA || ascii > asciiLowerF) {
			return false
		}
	}
	return true
}

// composeTracestate creates a tracestateHeader from the spancontext.
// The Datadog tracing library is only responsible for managing the list member with key dd,
// which holds the values of the sampling decision(`s:<value>`), origin(`o:<origin>`),
// the last parent ID of a Datadog span (`p:<parent_id>`),
// and propagated tags prefixed with `t.`(e.g. _dd.p.usr.id:usr_id tag will become `t.usr.id:usr_id`).
func composeTracestate(ctx *SpanContext, priority int, oldState string) string {
	var b strings.Builder

	b.Grow(128)
	b.WriteString("dd=s:")
	b.WriteString(strconv.Itoa(priority))
	listLength := 1

	if ctx.origin != "" { // +checklocksignore - Read-only after init.
		b.WriteString(";o:")
		b.WriteString(sanitizeOrigin(ctx.origin)) // +checklocksignore - Read-only after init.
	}

	// if the context is remote and there is a reparentID, set p as reparentId
	// if the context is remote and there is no reparentID, don't set p
	// if the context is not remote, set p as context.spanId
	// this ID can be used by downstream tracers to set a _dd.parent_id tag
	// to allow the backend to reparent orphaned spans if necessary
	if !ctx.isRemote {
		b.WriteString(";p:")
		b.WriteString(spanIDHexEncoded(ctx.SpanID(), 16))
	} else if ctx.reparentID != "" {
		b.WriteString(";p:")
		b.WriteString(ctx.reparentID)
	}

	ctx.trace.iteratePropagatingTags(func(k, v string) bool {
		if !strings.HasPrefix(k, "_dd.p.") {
			return true
		}
		// Datadog propagating tags must be appended to the tracestateHeader
		// with the `t.` prefix. Tag value must have all `=` signs replaced with a tilde (`~`).
		key := sanitizeTagKey(k[len("_dd.p."):])
		value := sanitizeTagValue(v)
		if b.Len()+len(key)+len(value)+4 > tracestateDDMaxSize { // the +4 here is to account for the `t.` prefix, the `;` needed between the tags, and the `:` between the key and value
			return false
		}
		b.WriteString(";t.")
		b.WriteString(key)
		b.WriteString(":")
		b.WriteString(value)
		return true
	})
	// Emit the OpenTelemetry `ot=` member as the second list-member (right
	// after `dd=`), keeping both DD-managed members at the front so a crowded
	// tracestate can't truncate them. An inherited value may be rv-only or
	// th-only; a DD-generated one is always the rv+th pair.
	rv, th, unknown := ctx.trace.otelTracestate()
	if rv != nil || th != nil || unknown != "" {
		b.WriteString(",ot=")
		appendOtelValue(&b, rv, th, unknown)
		listLength++
	}
	// the old state is split by vendors, must be concatenated with a `,`
	if len(oldState) == 0 {
		return b.String()
	}
	for s := range strings.SplitSeq(strings.Trim(oldState, " \t"), ",") {
		// The W3C spec allows optional whitespace (OWS) around the commas
		// separating list-members, so an entry may arrive as " dd=..." or
		// " ot=...". Trim before the prefix check: filtering on the raw entry
		// would miss OWS-prefixed managed members and re-emit them here,
		// producing duplicate dd=/ot= list-members and an invalid tracestate.
		s = strings.Trim(s, " \t")
		// dd= and ot= are DD-managed and re-emitted above; drop any inbound copy.
		if strings.HasPrefix(s, "dd=") || strings.HasPrefix(s, "ot=") {
			continue
		}
		if len(s) > tracestateMemberMaxSize {
			// Per the W3C recommendation, drop oversized non-dd members
			// instead of letting one attacker-sized vendor entry consume
			// the whole re-composed header.
			continue
		}
		// +1 accounts for the "," separator written below. dd= and ot= are
		// already written above and stay under tracestateMaxSize on their
		// own, so stop adding further vendors here instead of silently
		// re-emitting a header that exceeds the cap.
		if b.Len()+1+len(s) > tracestateMaxSize {
			break
		}
		listLength++
		// if the resulting tracestateHeader exceeds 32 list-members,
		// remove the rightmost list-member(s)
		if listLength > 32 {
			break
		}
		b.WriteString(",")
		b.WriteString(s)
	}
	return b.String()
}

func (p *propagatorW3c) Extract(carrier any) (*SpanContext, error) {
	switch c := carrier.(type) {
	case TextMapReader:
		return p.extractTextMap(c)
	default:
		return nil, ErrInvalidCarrier
	}
}

// w3cExtractScratch holds the fields extracted from incoming W3C headers
// before a *SpanContext is allocated. For TextMapCarrier and
// HTTPHeadersCarrier it stays on the stack so requests without W3C headers
// incur zero heap allocations.
type w3cExtractScratch struct {
	parentHeader       string
	stateHeader        string
	err                error
	baggage            map[string]string
	baggageBytes       int
	baggageLimitWarned bool
}

func (s *w3cExtractScratch) visit(k, v string) {
	switch len(k) {
	case len(tracestateHeader): // 10: "tracestate"
		if strings.EqualFold(k, tracestateHeader) {
			s.stateHeader = v
		}
		return
	case len(traceparentHeader): // 11: "traceparent" (or empty "ot-baggage-")
		if strings.EqualFold(k, traceparentHeader) {
			if s.parentHeader != "" {
				s.err = ErrSpanContextCorrupted
			} else {
				s.parentHeader = v
			}
			return
		}
	}
	if len(k) >= len(DefaultBaggageHeaderPrefix) && (k[0] == 'o' || k[0] == 'O') {
		if after, ok := cutPrefixFold(k, DefaultBaggageHeaderPrefix); ok {
			s.baggage, s.baggageBytes, s.baggageLimitWarned = addOTBaggageItem(s.baggage, s.baggageBytes, s.baggageLimitWarned, strings.ToLower(after), v)
		}
	}
}

func (s *w3cExtractScratch) finalize(sharedOTBaggage map[string]string) (*SpanContext, error) {
	if s.err != nil {
		return nil, s.err
	}
	if s.parentHeader == "" {
		return nil, ErrSpanContextNotFound
	}
	var ctx SpanContext
	ctx.isRemote = true
	if err := parseTraceparent(&ctx, s.parentHeader); err != nil {
		return nil, err
	}
	parseTracestate(&ctx, s.stateHeader)
	baggage := s.baggage
	if baggage == nil {
		baggage = sharedOTBaggage
	}
	if len(baggage) > 0 {
		ctx.baggage = baggage // +checklocksignore - Initialization time, freshly extracted ctx not yet shared.
		atomic.StoreUint32(&ctx.hasBaggage, 1)
	}
	return &ctx, nil
}

func scanW3CReader(reader TextMapReader) (w3cExtractScratch, error) {
	var s w3cExtractScratch
	err := reader.ForeachKey(func(k, v string) error {
		s.visit(k, v)
		return s.err
	})
	return s, err
}

// extractTextMap parses the W3C headers into a stack-allocated scratch value
// and only allocates a *SpanContext once a traceparent header has actually
// been found.
func (*propagatorW3c) extractTextMap(reader TextMapReader) (*SpanContext, error) {
	var s w3cExtractScratch
	switch c := reader.(type) {
	case TextMapCarrier:
		for k, v := range c {
			s.visit(k, v)
			if s.err != nil {
				return nil, s.err
			}
		}
	case HTTPHeadersCarrier:
		for k, vals := range c {
			for _, v := range vals {
				s.visit(k, v)
				if s.err != nil {
					return nil, s.err
				}
			}
		}
	default:
		var err error
		s, err = scanW3CReader(reader)
		if err != nil {
			return nil, err
		}
	}
	return s.finalize(nil)
}

// parseTraceparent attempts to parse traceparentHeader which describes the position
// of the incoming request in its trace graph in a portable, fixed-length format.
// The format of the traceparentHeader is `-` separated string with in the
// following format: `version-traceId-spanID-flags`, with an optional `-<prefix>` if version > 0.
// where:
// - version - represents the version of the W3C Tracecontext Propagation format in hex format.
// - traceId - represents the propagated traceID in the format of 32 hex-encoded digits.
// - spanID - represents the propagated spanID (parentID) in the format of 16 hex-encoded digits.
// - flags - represents the propagated flags in the format of 2 hex-encoded digits, and supports 8 unique flags.
// Example value of HTTP `traceparent` header: `00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01`,
// Currently, Go tracer doesn't support 128-bit traceIDs, so the full traceID (32 hex-encoded digits) must be
// stored into a field that is accessible from the span's context. TraceId will be parsed from the least significant 16
// hex-encoded digits into a 64-bit number.
func parseTraceparent(ctx *SpanContext, header string) error {
	nonWordCutset := "_-\t \n"
	header = strings.Trim(header, "\t -")
	headerLen := len(header)
	if headerLen == 0 {
		return ErrSpanContextNotFound
	}
	if headerLen < 55 {
		return ErrSpanContextCorrupted
	}
	parts := strings.SplitN(header, "-", 5) // 5 because we expect 4 required + 1 optional substrings
	if len(parts) < 4 {
		return ErrSpanContextCorrupted
	}
	version := strings.Trim(parts[0], nonWordCutset)
	if len(version) != 2 {
		return ErrSpanContextCorrupted
	}
	v, err := strconv.ParseUint(version, 16, 64)
	if err != nil || v == 255 {
		// version 255 (0xff) is invalid
		return ErrSpanContextCorrupted
	}
	if v == 0 && headerLen != 55 {
		// The header length in v0 has to be 55.
		// It's allowed to be longer in other versions.
		return ErrSpanContextCorrupted
	}
	// parsing traceID
	fullTraceID := strings.Trim(parts[1], nonWordCutset)
	if len(fullTraceID) != 32 {
		return ErrSpanContextCorrupted
	}
	// checking that the entire TraceID is a valid hex string
	if !isValidIDCaseInsensitive(fullTraceID) {
		return ErrSpanContextCorrupted
	}
	if ctx.trace != nil {
		// Ensure that the 128-bit trace id tag doesn't propagate
		ctx.trace.unsetPropagatingTag(keyTraceID128)
	}
	if err := extractTraceID128(ctx, fullTraceID); err != nil {
		return err
	}
	// parsing spanID
	spanID := strings.Trim(parts[2], nonWordCutset)
	if len(spanID) != 16 {
		return ErrSpanContextCorrupted
	}
	if !isValidIDCaseInsensitive(spanID) {
		return ErrSpanContextCorrupted
	}
	if ctx.spanID, err = strconv.ParseUint(spanID, 16, 64); err != nil {
		return ErrSpanContextCorrupted
	}
	if ctx.spanID == 0 {
		return ErrSpanContextNotFound
	}
	// parsing flags
	flags := parts[3]
	f, err := strconv.ParseUint(flags, 16, 8)
	if err != nil {
		return ErrSpanContextCorrupted
	}
	ctx.setSamplingPriority(int(f)&0x1, samplernames.Unknown)
	return nil
}

// parseTracestate attempts to parse tracestateHeader which is a list
// with up to 32 comma-separated (,) list-members.
// An example value would be: `vendorname1=opaqueValue1,vendorname2=opaqueValue2,dd=s:1;o:synthetics`,
// Where `dd` list contains values that would be in x-datadog-tags as well as those needed for propagation information.
// The keys to the "dd" values have been shortened as follows to save space:
// `sampling_priority` = `s`
// `origin` = `o`
// `last parent` = `p`
// `_dd.p.` prefix = `t.`
// tracestateEntryOversized reports whether a tracestate list-member exceeds
// its applicable size cap: tracestateDDMaxSize for the whole dd= member
// (Datadog's own), tracestateOTValueMaxSize for the value of the ot= member
// (OpenTelemetry's, key excluded), or tracestateMemberMaxSize for any other
// vendor, per the W3C recommendation. entry must already be trimmed of
// surrounding whitespace.
func tracestateEntryOversized(entry string) bool {
	if value, ok := strings.CutPrefix(entry, "ot="); ok {
		return len(value) > tracestateOTValueMaxSize
	}
	if strings.HasPrefix(entry, "dd=") {
		return len(entry) > tracestateDDMaxSize
	}
	return len(entry) > tracestateMemberMaxSize
}

func parseTracestate(ctx *SpanContext, header string) {
	if header == "" {
		// The W3C spec says tracestate can be empty but should avoid sending it.
		// https://www.w3.org/TR/trace-context-1/#tracestate-header-field-values
		return
	}
	if len(header) > tracestateMaxSize {
		// Only individual members are size-checked below (dd= at 256, the ot= value
		// at 256, other vendors at 512); an oversized header is otherwise stored and
		// re-propagated verbatim regardless of how many members it carries.
		// Treat it like an absent header rather than trying to selectively
		// trim it.
		log.Warn("tracestate header exceeds the maximum size (%d), dropping it", tracestateMaxSize) //errtrack:ignore incoming request header exceeds a documented limit
		return
	}
	needsCleaning := false
	for group := range strings.SplitSeq(header, ",") {
		group = strings.Trim(group, "\t ")
		if after, ok := strings.CutPrefix(group, "ot="); ok {
			// OpenTelemetry consistent probability sampling: read rv/th so DD
			// can honor an upstream decision. Malformed values are treated as
			// absent (never reject the trace). An oversized member is dropped
			// without being parsed, and stripped from the stored tracestate
			// below so it is not re-propagated.
			if tracestateEntryOversized(group) {
				// Don't log the member: it comes from an untrusted peer.
				log.Debug("tracestate ot= member value exceeds the maximum size (%d), dropping it", tracestateOTValueMaxSize)
				needsCleaning = true
				continue
			}
			rv, rvOK, th, thOK, unknown := parseOtelTracestate(after)
			if rvOK || thOK || unknown != "" {
				if ctx.trace == nil {
					ctx.trace = newTrace()
				}
				ctx.trace.setOtelUpstream(rv, rvOK, th, thOK, unknown)
			}
			continue
		}
		if !strings.HasPrefix(group, "dd=") {
			if tracestateEntryOversized(group) {
				needsCleaning = true
			}
			continue
		}
		if tracestateEntryOversized(group) {
			needsCleaning = true
			break
		}
		ddMembers := strings.Split(group[len("dd="):], ";")
		dropDM := false
		// indicate that backend could reparent this as a root
		for _, member := range ddMembers {
			keyVal := strings.SplitN(member, ":", 2)
			if len(keyVal) != 2 {
				continue
			}
			key, val := keyVal[0], keyVal[1]
			if key == "o" {
				ctx.origin = strings.ReplaceAll(val, "~", "=") // +checklocksignore - Initialization time, freshly extracted ctx not yet shared.
			} else if key == "s" {
				stateP, err := strconv.Atoi(val)
				if err != nil {
					// If the tracestate priority is absent,
					// we rely on the traceparent sampled flag
					// set in the parseTraceparent function.
					continue
				}
				// The sampling priority and decision maker values are set based on
				// the specification in the internal W3C context propagation RFC.
				// See the document for more details.
				parentP, _ := ctx.SamplingPriority()
				if (parentP == 1 && stateP > 0) || (parentP == 0 && stateP <= 0) {
					// As extracted from tracestate
					ctx.setSamplingPriority(stateP, samplernames.Unknown)
				}
				if parentP == 1 && stateP <= 0 {
					// Auto keep (1) and set the decision maker to default
					ctx.setSamplingPriority(ext.PriorityAutoKeep, samplernames.Default)
				}
				if parentP == 0 && stateP > 0 {
					// Auto drop (0) and drop the decision maker
					ctx.setSamplingPriority(ext.PriorityAutoReject, samplernames.Unknown)
					dropDM = true
				}
			} else if key == "p" {
				ctx.reparentID = val
			} else if strings.HasPrefix(key, "t.dm") {
				if ctx.trace.hasPropagatingTag(keyDecisionMaker) || dropDM {
					continue
				}
				setPropagatingTagUnsafe(ctx, keyDecisionMaker, val)
			} else if strings.HasPrefix(key, "t.") {
				keySuffix := key[len("t."):]
				val = strings.ReplaceAll(val, "~", "=")
				setPropagatingTagUnsafe(ctx, "_dd.p."+keySuffix, val)
			}
		}
	}
	// Store the propagating tag, rebuilding the header to exclude oversized
	// dd= and non-dd entries when present. Filtering here -- not just in
	// composeTracestate -- matters because other readers (e.g. the SpanLink
	// built from this tag on a restart/terminated-context extraction, or an
	// inject that reuses the cached tracestate tag verbatim) consume this
	// stored value directly, without ever going through composeTracestate.
	if !needsCleaning {
		setPropagatingTagUnsafe(ctx, tracestateHeader, header)
		return
	}
	var cleaned strings.Builder
	cleaned.Grow(len(header))
	first := true
	for entry := range strings.SplitSeq(header, ",") {
		trimmed := strings.Trim(entry, "\t ")
		if tracestateEntryOversized(trimmed) {
			continue
		}
		if !first {
			cleaned.WriteByte(',')
		}
		cleaned.WriteString(entry)
		first = false
	}
	if cleaned.Len() == 0 {
		return
	}
	setPropagatingTagUnsafe(ctx, tracestateHeader, cleaned.String())
}

// extractTraceID128 extracts the trace id from v and populates the traceID
// field, and the traceID128 field (if applicable) of the provided ctx,
// returning an error if v is invalid.
func extractTraceID128(ctx *SpanContext, v string) error {
	if len(v) > 32 {
		v = v[len(v)-32:]
	}
	v = strings.TrimLeft(v, "0")
	var err error
	if len(v) <= 16 { // 64-bit trace id
		var tid uint64
		tid, err = strconv.ParseUint(v, 16, 64)
		ctx.traceID.SetLower(tid)
	} else { // 128-bit trace id
		idUpper := v[:len(v)-16]
		ctx.traceID.SetUpperFromHex(idUpper)
		var l uint64
		l, err = strconv.ParseUint(v[len(idUpper):], 16, 64)
		ctx.traceID.SetLower(l)
	}
	if err != nil {
		return ErrSpanContextCorrupted
	}
	ctx.traceID.cacheHex()
	return nil
}

const (
	baggageMaxItems = 64
	baggageMaxBytes = 8192
	// safeCharactersKey is the RFC 7230 token set -- the W3C baggage key
	// grammar. The spec forbids percent-encoded keys, so '%' and '+' travel
	// verbatim: escaping '%' changes a key's identity. Go and
	// go.opentelemetry.io/otel/baggage never decode keys, and dd-trace-js
	// reads keys as verbatim tokens. dd-trace-py unquotes keys on extract,
	// so an escape-looking token key such as "key%2F" becomes "key/".
	safeCharactersKey = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789!#$%&'*+-.^_`|~"
	// legacySafeCharactersKey is the key set for the legacy
	// ot-baggage-<key> prefix style. That style has no spec. Go encodes and
	// decodes both sides itself. The legacy extractor percent-decodes keys
	// (and older Go receivers query-decode them), so '%' escapes to %25 and
	// '+' escapes to %2B. Without these escapes the decode step can misread
	// a literal '%' as an escape sequence or turn '+' into a space during a
	// rolling upgrade.
	legacySafeCharactersKey = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789!#$&'*-.^_`|~"
	// safeCharactersValue omits '%' and '+'. A literal '%' escapes to %25, so
	// the decode step cannot misread it as an escape prefix. A literal '+'
	// escapes to %2B so older Go receivers that query-decode values do not
	// turn it into a space during a rolling upgrade. For the three risky
	// shapes (space %20, '+' %2B, '%' %25) this encoding matches dd-trace-js,
	// and W3C percent-decoders (including go.opentelemetry.io/otel/baggage
	// and this tracer's extractor) decode %2B back to '+'. dd-trace-rb leaves
	// '+' literal. dd-trace-py keeps '%' verbatim in values, and its extract
	// then mis-decodes a value such as "a%2Fb".
	safeCharactersValue = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789!#$&'()*-./:<>?@[]^_`{|}~"
)

// encodeKey encodes a key with the specified safe characters
func encodeKey(key string) string {
	return urlEncode(strings.TrimSpace(key), safeCharactersKey)
}

// encodeLegacyKey encodes a legacy ot-baggage-<key> key. It differs from
// encodeKey in two characters: '%' escapes to %25 and '+' escapes to %2B
// because the legacy extractor percent-decodes keys and older Go receivers
// query-decode them.
func encodeLegacyKey(key string) string {
	return urlEncode(strings.TrimSpace(key), legacySafeCharactersKey)
}

// encodeValue encodes a value with the specified safe characters
func encodeValue(value string) string {
	return urlEncode(strings.TrimSpace(value), safeCharactersValue)
}

// urlEncode percent-encodes input and writes the safe characters as-is.
// A space becomes %20, never '+'. The W3C baggage specification requires
// percent-encoding, not HTML form encoding. Query-form encoding corrupts
// values across tracers (issue #5181).
func urlEncode(input string, safeCharacters string) string {
	var encoded strings.Builder
	for _, c := range input {
		if strings.ContainsRune(safeCharacters, c) {
			encoded.WriteRune(c)
			continue
		}
		if c == ' ' {
			// url.QueryEscape is the only stdlib escaper that covers every
			// unsafe character, but it encodes a space as '+'. All its other
			// output is a valid %XX escape. Override the space here.
			encoded.WriteString("%20")
			continue
		}
		encoded.WriteString(url.QueryEscape(string(c)))
	}
	return encoded.String()
}

// propagatorBaggage implements Propagator and injects/extracts span contexts
// using baggage headers.
type propagatorBaggage struct{}

func (p *propagatorBaggage) Inject(spanCtx *SpanContext, carrier any) error {
	switch c := carrier.(type) {
	case TextMapWriter:
		return p.injectTextMap(spanCtx, c)
	default:
		return ErrInvalidCarrier
	}
}

// isTokenKey reports whether key contains only characters that the RFC
// 7230 token set allows. The W3C baggage key grammar uses this set.
// isTokenKey trims leading and trailing spaces first, so such a key
// passes.
func isTokenKey(key string) bool {
	key = strings.TrimSpace(key)
	if key == "" {
		return false
	}
	for _, c := range key {
		if !strings.ContainsRune(safeCharactersKey, c) {
			return false
		}
	}
	return true
}

// injectTextMap propagates baggage items from the span context into the writer,
// in the format of a single HTTP "baggage" header. Baggage consists of key=value pairs,
// separated by commas. This function enforces a maximum number of baggage items and a maximum overall size.
// If either limit is exceeded, excess items or bytes are dropped, and a warning is logged.
// The injector drops a key outside the RFC 7230 token set and logs a
// warning. Such a key cannot appear on the wire without changing its
// identity. OTel and dd-trace-js reject these members too.
//
// Example of a single "baggage" header:
// baggage: foo=bar,baz=qux
//
// Each key and value pair is encoded and added to the existing baggage header in <key>=<value> format,
// joined together by commas,
func (*propagatorBaggage) injectTextMap(ctx *SpanContext, writer TextMapWriter) error {
	if ctx == nil {
		return nil
	}

	var b baggageHeaderBuilder
	// The llmobs.* items go first, so that they survive the item and byte caps,
	// and replace any inbound copies of the same keys.
	llmCtx, hasLLMObs := ctx.llmobsDistributedContext()
	llmobsOn := hasLLMObs || illmobs.Enabled()
	if hasLLMObs {
		for _, item := range llmobsBaggageItems(llmCtx) {
			if item[1] != "" && !b.add(encodeKey(item[0]), encodeValue(item[1])) {
				break
			}
		}
	}
	ctx.ForeachBaggageItem(func(k, v string) bool {
		if llmobsOn && isLLMObsBaggageKey(strings.TrimSpace(k)) {
			return true
		}
		if !isTokenKey(k) {
			// A key outside the RFC 7230 token set cannot appear on the wire
			// without changing its identity, so drop the member instead.
			log.Warn("baggage key %q is outside the W3C token set, dropping item", k) //errtrack:ignore invalid baggage key on a request path
			return true
		}
		return b.add(encodeKey(k), encodeValue(v))
	})
	// Without LLMObs, a caller's baggage header is replaced as it always was. With
	// LLMObs enabled, its members are kept after ours, except the llmobs.* members,
	// so a carrier reused for another request does not keep an earlier parent.
	callerHeader := false
	if llmobsOn {
		if reader, ok := writer.(TextMapReader); ok {
			callerHeader = mergeCallerBaggage(&b, ctx, reader)
		}
	}
	if b.Len() == 0 {
		if callerHeader {
			deleteBaggageHeader(writer)
		}
		return nil
	}
	writer.Set("baggage", b.String())
	// Remove a caller's header under another spelling, so the carrier holds one.
	cleanBaggageKeys(writer, true)
	return nil
}

// baggageHeaderBuilder joins encoded baggage members and stops at the first
// member that would exceed baggageMaxItems or baggageMaxBytes.
type baggageHeaderBuilder struct {
	strings.Builder
	items int
}

// add appends one member and reports whether more members can follow.
func (b *baggageHeaderBuilder) add(encodedKey, encodedValue string) bool {
	return b.addMember(encodedKey + "=" + encodedValue)
}

func (b *baggageHeaderBuilder) addMember(member string) bool {
	if baggageItemCapped(b.items) {
		return false
	}
	sep := 0
	if b.items > 0 {
		sep = 1
	}
	if baggageByteCapped(b.Len(), sep+len(member)) {
		return false
	}
	if sep == 1 {
		b.WriteByte(',')
	}
	b.WriteString(member)
	b.items++
	return true
}

// mergeCallerBaggage appends the members of a baggage header that the caller
// already set on the carrier, and reports whether there was such a header. A
// member whose key was already written loses: the span context wins, as in
// dd-trace-py. Members keep their raw text, so W3C properties survive.
func mergeCallerBaggage(b *baggageHeaderBuilder, ctx *SpanContext, reader TextMapReader) bool {
	header, err := callerBaggageHeader(reader)
	if err != nil || header == "" {
		return false
	}
	for member := range strings.SplitSeq(header, ",") {
		member = strings.TrimSpace(member)
		k, _, ok := strings.Cut(member, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		if key == "" || isLLMObsBaggageKey(key) || ctx.baggageItem(key) != "" {
			continue
		}
		if !b.addMember(member) {
			break
		}
	}
	return true
}

func (p *propagatorBaggage) Extract(carrier any) (*SpanContext, error) {
	switch c := carrier.(type) {
	case TextMapReader:
		return p.extractTextMap(c)
	default:
		return nil, ErrInvalidCarrier
	}
}

// baggageKeyLen is len("baggage"), used to reject non-matches before paying
// for strings.EqualFold, which has no length fast path.
const baggageKeyLen = 7

// lookupBaggageHeader returns the case-insensitive "baggage" header value
// found in reader, or "" if none is present. TextMapCarrier and
// HTTPHeadersCarrier get a direct-iteration fast path instead of going
// through ForeachKey: ForeachKey is an interface method, so the compiler
// must assume any closure passed to it escapes, which forces both the
// closure and the local it captures onto the heap on every call -- even the
// common case where there is no baggage header at all. Other TextMapReader
// implementations fall back to foreachBaggageHeader, which is deliberately
// its own function so its heap-allocated locals are scoped to calls that
// actually take that path.
//
// This deliberately diverges from the ForeachKey-plus-scratch-struct pattern
// datadogExtractScratch/w3cExtractScratch use: those extractors must inspect
// every header key to find several different fields, so a scan is the only
// option regardless of carrier type. Baggage reads exactly one key, so a
// direct map/slice lookup on the two built-in carriers beats any scan.
func lookupBaggageHeader(reader TextMapReader) (string, error) {
	switch c := reader.(type) {
	case TextMapCarrier:
		for k, v := range c {
			if len(k) == baggageKeyLen && strings.EqualFold(k, "baggage") {
				return v, nil
			}
		}
		return "", nil
	case HTTPHeadersCarrier:
		// "Baggage" is the canonical form net/http produces and the one
		// HTTPHeadersCarrier.Set writes via http.Header.Set.
		if vals := c["Baggage"]; len(vals) > 0 {
			return vals[len(vals)-1], nil
		}
		for k, vals := range c {
			if len(vals) == 0 || len(k) != baggageKeyLen || !strings.EqualFold(k, "baggage") {
				continue
			}
			return vals[len(vals)-1], nil
		}
		return "", nil
	default:
		return foreachBaggageHeader(reader)
	}
}

// foreachBaggageHeader keeps the last matching value, not the first: carriers
// that reach this fallback (Kafka/gRPC/etc. in contrib/) can have a real,
// deterministic order where a repeated "baggage" key's last occurrence is the
// documented winner -- see e.g. contrib/IBM/sarama's ProducerMessageCarrier.Get.
func foreachBaggageHeader(reader TextMapReader) (string, error) {
	var header string
	err := reader.ForeachKey(func(k, v string) error {
		if len(k) == baggageKeyLen && strings.EqualFold(k, "baggage") {
			header = v
		}
		return nil
	})
	return header, err
}

// extractTextMap parses the incoming "baggage" header into a scratch map and
// only allocates a *SpanContext once at least one item has been extracted,
// matching the pattern used by datadogExtractScratch above: the common case
// of no baggage header should cost nothing.
func (*propagatorBaggage) extractTextMap(reader TextMapReader) (*SpanContext, error) {
	baggageHeader, err := lookupBaggageHeader(reader)
	if err != nil {
		return nil, err
	}
	if baggageHeader == "" {
		return nil, nil
	}
	baggage := parseBaggageHeader(baggageHeader)
	if len(baggage) == 0 {
		return nil, nil
	}

	ctx := &SpanContext{baggage: baggage} // +checklocksignore - Initialization time, freshly extracted ctx not yet shared.
	atomic.StoreUint32(&ctx.hasBaggage, 1)
	return ctx, nil
}

// parseBaggageHeader parses a W3C "baggage" header value in a single pass,
// enforcing baggageMaxItems and baggageMaxBytes. Returns nil if the header
// contains an invalid member or no items.
func parseBaggageHeader(baggageHeader string) map[string]string {
	var baggage map[string]string
	ctr := 0
	byteCount := 0
	for kv := range strings.SplitSeq(baggageHeader, ",") {
		itemBytes := len(kv)
		if ctr > 0 {
			itemBytes++ // comma separator
		}
		if baggageItemCapped(ctr) {
			log.Warn("baggage item count exceeded limit (%d), dropping remaining items", baggageMaxItems) //errtrack:ignore request baggage exceeds a documented limit
			break
		}
		if baggageByteCapped(byteCount, itemBytes) {
			log.Warn("baggage byte limit exceeded (%d), dropping remaining items", baggageMaxBytes) //errtrack:ignore request baggage exceeds a documented limit
			break
		}
		k, v, ok := strings.Cut(kv, "=")
		trimmedK := strings.TrimSpace(k)
		trimmedV := strings.TrimSpace(v)
		if !ok || trimmedK == "" || trimmedV == "" {
			log.Warn("invalid baggage item: %q, dropping entire header", kv) //errtrack:ignore invalid propagated input on a request path
			return nil
		}
		if baggage == nil {
			baggage = make(map[string]string, 1)
		}
		// Do not decode keys here. The W3C baggage specification forbids
		// percent-encoded keys, and go.opentelemetry.io/otel/baggage reads
		// keys as opaque RFC 7230 tokens. Decoding changes the identity of
		// a key that contains '%' (a valid token character). The spec
		// requires percent-encoded values.
		baggage[trimmedK] = decodeBaggageField(trimmedV)
		byteCount += itemBytes
		ctr++
	}
	return baggage
}
