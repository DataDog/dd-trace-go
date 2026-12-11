// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package llmobs

import (
	"context"
	"sync/atomic"
)

type (
	ctxKeyActiveLLMSpan     struct{}
	ctxKeyPropagatedLLMSpan struct{}
	ctxKeyClientIP          struct{}
)

// clientIPs holds the client IP tags of an inbound HTTP request.
type clientIPs struct{ clientIP, peerIP string }

// ContextWithClientIP stashes the resolved client IP (http.client_ip) and the peer IP
// (network.client.ip) of an inbound HTTP request, so that LLMObs spans started from the
// returned context can carry them. It is a no-op when LLMObs is disabled or both are empty.
func ContextWithClientIP(ctx context.Context, clientIP, peerIP string) context.Context {
	if !Enabled() || (clientIP == "" && peerIP == "") {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyClientIP{}, clientIPs{clientIP, peerIP})
}

// PropagatedLLMSpan represents LLMObs span context that can be propagated across process boundaries.
type PropagatedLLMSpan struct {
	// MLApp is the ML application name.
	MLApp string
	// TraceID is the LLMObs trace ID, in canonical form.
	TraceID string
	// WireTraceID is the trace ID for the _dd.p.llmobs_trace_id tag: the form the
	// inbound tag carried, or decimal when no tag carried it. The tag is sent on in
	// this form: dd-trace-py writes it in decimal, and dd-trace-py before 4.9
	// cannot parse hex there.
	WireTraceID string
	// SpanID is the span ID.
	SpanID string
	// SessionID is the session ID.
	SessionID string
	// ParentAgentName is the name of the nearest agent ancestor, propagated across
	// process boundaries. Empty when the upstream hop sent an id-only attribution.
	ParentAgentName string
	// ParentAgentSpanID is the span ID of the nearest agent ancestor, propagated
	// across process boundaries. Empty when there is no agent ancestor.
	ParentAgentSpanID string
	// SampleRate and SamplingDecision are the trace's LLMObs sampling values. Only
	// dd-trace-py decides them; this tracer forwards them unchanged.
	SampleRate       string
	SamplingDecision string
}

// PropagatedLLMSpanFromContext retrieves a PropagatedLLMSpan from the context.
// Returns the span and true if found, nil and false otherwise.
func PropagatedLLMSpanFromContext(ctx context.Context) (*PropagatedLLMSpan, bool) {
	// The tracer calls this at every span start, so skip the context.Value walk
	// until a propagated span is stored for the first time.
	if !propagatedLLMSpanUsed.Load() {
		return nil, false
	}
	if val, ok := ctx.Value(ctxKeyPropagatedLLMSpan{}).(*PropagatedLLMSpan); ok {
		return val, true
	}
	return nil, false
}

// ContextWithPropagatedLLMSpan returns a new context with the given PropagatedLLMSpan attached.
func ContextWithPropagatedLLMSpan(ctx context.Context, span *PropagatedLLMSpan) context.Context {
	propagatedLLMSpanUsed.Store(true)
	return context.WithValue(ctx, ctxKeyPropagatedLLMSpan{}, span)
}

// ActiveLLMSpanFromContext retrieves the active LLMObs span from the context.
// Returns the span and true if found, nil and false otherwise.
func ActiveLLMSpanFromContext(ctx context.Context) (*Span, bool) {
	// Skip the context.Value walk, which is costly on deep context chains,
	// until an active LLM span is stored in a context for the first time.
	if !activeLLMSpanUsed.Load() {
		return nil, false
	}
	if span, ok := ctx.Value(ctxKeyActiveLLMSpan{}).(*Span); ok {
		return span, true
	}
	return nil, false
}

// propagatedLLMSpanUsed reports whether ContextWithPropagatedLLMSpan was ever called.
var propagatedLLMSpanUsed atomic.Bool

// activeLLMSpanUsed reports whether contextWithActiveLLMSpan was ever called.
var activeLLMSpanUsed atomic.Bool

// ContextWithActiveLLMSpan returns ctx with span as the active LLMObs span, so
// LLMObs spans started from it become its children.
func ContextWithActiveLLMSpan(ctx context.Context, span *Span) context.Context {
	return contextWithActiveLLMSpan(ctx, span)
}

func contextWithActiveLLMSpan(ctx context.Context, span *Span) context.Context {
	activeLLMSpanUsed.Store(true)
	return context.WithValue(ctx, ctxKeyActiveLLMSpan{}, span)
}

// AgentNameWireSafe reports whether name can safely be written as a propagating-tag value.
//
//   - reject any byte outside the printable ASCII range [0x20, 0x7E]
//   - reject comma (x-datadog-tags entry delimiter)
//   - reject semicolon and tilde (W3C tracestate characters that composeTracestate sanitizes
//     to "_", which would corrupt the attribution name seen by the downstream service)
//
// Note: dd-trace-js does not reject semicolons or tildes — it relies on the x-datadog-tags
// encoder alone. Go applies the stricter rule because names may also travel via W3C tracestate.
//
// The length check is delegated to callers.
func AgentNameWireSafe(name string) bool {
	for i := 0; i < len(name); i++ {
		b := name[i]
		if b < 0x20 || b > 0x7E {
			return false
		}
		if b == ',' || b == ';' || b == '~' {
			return false
		}
	}
	return true
}
