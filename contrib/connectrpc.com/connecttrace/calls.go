// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package connecttrace

import (
	"context"
	"reflect"
	"sync/atomic"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
)

// The context keys of the calls that a side handles. They hold the Library, so that interceptors
// only see the calls of interceptors of the same connect major version, even when they are nested
// in each other's. A struct with a single pointer field is boxed without allocating.
type (
	clientCallKey struct{ lib *Library }
	serverCallKey struct{ lib *Library }
)

// callKey returns the context key of the calls that side handles. Per-side keys keep servers
// whose context derives from an in-memory or in-process client's traced.
func (c *Config) callKey(side instrumentation.Component) any {
	if side == instrumentation.ComponentClient {
		return clientCallKey{lib: c.lib}
	}
	return serverCallKey{lib: c.lib}
}

// callMarker identifies a call that an interceptor handles, with or without a call span, so that
// inner interceptors on the same side don't trace it again.
type callMarker struct {
	procedure string
	// id identifies the call among the calls to procedure; see ClaimCall.
	id any
	// span is the call span, or the span that was active when the call was handled without one.
	span *tracer.Span
	// spanContext is the context of span as a traced client call was marked. It stays valid once
	// span has finished, which the span pool may then recycle, unlike span.
	spanContext *tracer.SpanContext
	// traced is false for untraced procedures.
	traced bool
	// target holds the PassThroughTarget or PassThroughHeaderTarget linked to a client call, if
	// any.
	target atomic.Value
}

// ClaimCall reports whether to trace a call to procedure on side. id identifies the call: a
// pointer that every interceptor of a chain sees for it, such as connect's unary request or
// CallInfo, or nil if there is none, as for connect's streams. ClaimCall does not claim the call
// if an outer interceptor on that side already handles it, or if procedure is untraced: the
// returned context is then marked so that inner interceptors leave the call untraced too.
func (c *Config) ClaimCall(ctx context.Context, side instrumentation.Component, procedure string, id any) (context.Context, bool) {
	if c.handledCall(ctx, side, procedure, id) != nil {
		return ctx, false
	}
	if _, untraced := c.untracedMethods[procedure]; untraced {
		return c.markHandled(ctx, side, callMarker{procedure: procedure, id: id}), false
	}
	return ctx, true
}

// MarkHandled marks ctx as tracing the call to procedure that id identifies (see ClaimCall) on
// side, without a call span.
func (c *Config) MarkHandled(ctx context.Context, side instrumentation.Component, procedure string, id any) context.Context {
	return c.markHandled(ctx, side, callMarker{procedure: procedure, id: id, traced: true})
}

// PassedThroughTraced reports whether an outer interceptor on side traces the call to procedure
// that id identifies, which ClaimCall then passes through.
func (c *Config) PassedThroughTraced(ctx context.Context, side instrumentation.Component, procedure string, id any) bool {
	marker := c.handledCall(ctx, side, procedure, id)
	return marker != nil && marker.traced
}

// A PassThroughTarget injects a traced client call's trace headers for the calls that ClaimCall
// passes through to the call (see PassedThroughTarget). It is the call's traced stream or holds the
// trace headers that the call injected, such as if the stream failed to open.
type PassThroughTarget interface {
	// InjectPassedThrough injects the call's trace headers into its request header, which a call
	// passed through to it shares, once that call's stream is open. It must not read the call span
	// once the span's finish has been claimed (see ClientCall.Begin), nor the application's span of
	// a call without one (see MarkHandled), which the application may finish.
	InjectPassedThrough()
}

// LinkPassThroughTarget links target to the client call that ctx is marked as handling (see
// StartCallSpan and MarkHandled): the call span, or without one the application's span, may finish
// while the calls passed through to the call run, so they inject its trace headers with target. A
// call is linked to at most one target.
func (c *Config) LinkPassThroughTarget(ctx context.Context, target PassThroughTarget) {
	if marker, ok := ctx.Value(c.callKey(instrumentation.ComponentClient)).(*callMarker); ok && target != nil {
		marker.target.Store(target)
	}
}

// PassedThroughTarget returns the PassThroughTarget linked to the traced client call that ClaimCall
// passes the call to procedure that id identifies through to (see PassedThroughTraced), or nil if
// none is linked, such as while the traced call opens its stream: see PassedThroughSpanContext.
func (c *Config) PassedThroughTarget(ctx context.Context, procedure string, id any) PassThroughTarget {
	marker := c.handledCall(ctx, instrumentation.ComponentClient, procedure, id)
	if marker == nil || !marker.traced {
		return nil
	}
	target, _ := marker.target.Load().(PassThroughTarget)
	return target
}

// PassedThroughSpanContext returns the context of the span of the traced client call that ClaimCall
// passes the call to procedure that id identifies through to (see PassedThroughTraced), as the call
// was marked: its call span or, without one, the application's span. The application may finish its
// span while the call opens its stream, before a target is linked, and the span pool then recycle
// it: the context stays valid. It returns nil if the call has no span.
func (c *Config) PassedThroughSpanContext(ctx context.Context, procedure string, id any) *tracer.SpanContext {
	marker := c.handledCall(ctx, instrumentation.ComponentClient, procedure, id)
	if marker == nil || !marker.traced {
		return nil
	}
	return marker.spanContext
}

// A PassThroughHeaderTarget injects a traced client call's trace headers into the request headers
// of the calls passed through to it, which have their own, as connect v1's streams do, whether or
// not the call's stream opened (see PassedThroughHeaderTarget).
type PassThroughHeaderTarget interface {
	// InjectPassedThroughInto injects the call's trace headers into carrier, the request header of a
	// call passed through to it. It must not read the call span once the span's finish has been
	// claimed (see ClientCall.Begin), nor the application's span of a call without one.
	InjectPassedThroughInto(carrier tracer.TextMapWriter)
}

// LinkPassThroughHeaderTarget links target to the client call that ctx is marked as handling, like
// LinkPassThroughTarget. A call is linked to at most one target.
func (c *Config) LinkPassThroughHeaderTarget(ctx context.Context, target PassThroughHeaderTarget) {
	if marker, ok := ctx.Value(c.callKey(instrumentation.ComponentClient)).(*callMarker); ok && target != nil {
		marker.target.Store(target)
	}
}

// PassedThroughHeaderTarget returns the PassThroughHeaderTarget linked to the traced client call
// that ClaimCall passes the call to procedure that id identifies through to, like
// PassedThroughTarget.
func (c *Config) PassedThroughHeaderTarget(ctx context.Context, procedure string, id any) PassThroughHeaderTarget {
	marker := c.handledCall(ctx, instrumentation.ComponentClient, procedure, id)
	if marker == nil || !marker.traced {
		return nil
	}
	target, _ := marker.target.Load().(PassThroughHeaderTarget)
	return target
}

// markHandled marks ctx as handling the call described by marker on side. A nil marker.span is
// replaced with the active span. The context of the span of a traced client call is recorded (see
// PassedThroughSpanContext), as its interceptor injects it: an untraced call's span is not read, as
// the application may have finished it, and the span pool recycled it.
func (c *Config) markHandled(ctx context.Context, side instrumentation.Component, marker callMarker) context.Context {
	if marker.span == nil {
		marker.span, _ = tracer.SpanFromContext(ctx)
	}
	if marker.traced && side == instrumentation.ComponentClient {
		marker.spanContext = marker.span.Context()
	}
	return context.WithValue(ctx, c.callKey(side), &marker)
}

// handledCall returns the marker of an outer interceptor on side that handles this call: same
// procedure, same id, and the span it recorded is still active.
func (c *Config) handledCall(ctx context.Context, side instrumentation.Component, procedure string, id any) *callMarker {
	marker, ok := ctx.Value(c.callKey(side)).(*callMarker)
	if !ok || marker.procedure != procedure || !sameCall(marker.id, id) {
		return nil
	}
	if active, _ := tracer.SpanFromContext(ctx); active != marker.span {
		return nil
	}
	return marker
}

// sameCall reports whether a and b identify the same call, or are both nil. Only pointers
// identify a call: ids of other dynamic types are never considered equal, since comparing them
// could panic.
func sameCall(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return reflect.ValueOf(a).Kind() == reflect.Pointer && a == b
}
