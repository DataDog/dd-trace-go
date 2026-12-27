// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package httptrace

import (
	"net/http"
	"os"
	"runtime"
	"sync"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/internal"
	"github.com/DataDog/dd-trace-go/v2/internal/stacktrace"
)

// RecordPanic sets the recovered panic value v as the error of span, with a stack that starts where it panicked.
// Call it from the deferred function that recovered v. It ignores http.ErrAbortHandler.
func RecordPanic(span *tracer.Span, v any) {
	recordPanic(span, v, false)
}

// recordPanic does RecordPanic's work, skipping the stack capture when
// noStack is set, for handlers that configured NoDebugStack.
func recordPanic(span *tracer.Span, v any, noStack bool) {
	if v == http.ErrAbortHandler {
		return
	}
	if v == nil {
		v = new(runtime.PanicNilError)
	}
	span.SetTag(ext.Error, internal.PanicError{Value: v, NoStack: noStack})
}

// CapturePanic snapshots a recovered HTTP panic before the handler unwinds.
// The returned function records it on a span later, once the caller has
// distinguished a legacy panic(nil) from runtime.Goexit. It is nil for
// http.ErrAbortHandler, which is not a handler failure.
func CapturePanic(v any, noStack bool) func(*tracer.Span) {
	if v == http.ErrAbortHandler {
		return nil
	}
	if v == nil {
		v = new(runtime.PanicNilError)
	}
	p := internal.PanicError{Value: v, NoStack: noStack}
	if !noStack {
		p.Stack = stacktrace.CapturePanic()
	}
	return func(span *tracer.Span) { span.SetTag(ext.Error, p) }
}

// noDebugStackFinishOpts reports whether any of the finish options sets
// NoDebugStack, so a recorded panic can skip the stack capture entirely.
func noDebugStackFinishOpts(opts []tracer.FinishOption) bool {
	return finishConfigFromOpts(opts).NoDebugStack
}

// finishConfigFromOpts evaluates opts into a finish configuration, skipping nil options.
func finishConfigFromOpts(opts []tracer.FinishOption) *tracer.FinishConfig {
	fc := &tracer.FinishConfig{}
	for _, opt := range opts {
		if opt != nil {
			opt(fc)
		}
	}
	return fc
}

// recoverHidesNilPanics reports whether recover returns nil for a panic(nil),
// as GODEBUG=panicnil=1 makes it. Cached per GODEBUG value, re-probed on
// change, because os.Setenv updates the runtime setting live.
var recoverHidesNilPanics = cachedPerGodebug(hidesNilPanics)

// hidesNilPanics probes whether the runtime keeps a panic(nil) hidden.
func hidesNilPanics() (hidden bool) {
	defer func() { hidden = recover() == nil }()
	var v any
	panic(v) //nolint:govet // the nil panic is the point of the probe
}

// cachedPerGodebug caches probe's result per GODEBUG value.
func cachedPerGodebug(probe func() bool) func() bool {
	var (
		mu      sync.Mutex
		godebug string
		probed  bool
		hidden  bool
	)
	return func() bool {
		g := os.Getenv("GODEBUG") //nolint:forbidigo // a runtime setting, not a tracer configuration variable
		mu.Lock()
		defer mu.Unlock()
		if !probed || g != godebug {
			godebug, probed = g, true
			hidden = probe()
		}
		return hidden
	}
}
