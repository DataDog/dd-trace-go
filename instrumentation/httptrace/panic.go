// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package httptrace

import (
	"net/http"
	"runtime"
	"sync"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/internal"
)

// RecordPanic sets the recovered panic value v as the error of span, with a stack that starts where it panicked.
// Call it from the deferred function that recovered v. It ignores http.ErrAbortHandler.
func RecordPanic(span *tracer.Span, v any) {
	if v == http.ErrAbortHandler {
		return
	}
	if v == nil {
		v = new(runtime.PanicNilError)
	}
	span.SetTag(ext.Error, internal.PanicError{Value: v})
}

var recoverHidesNilPanics = sync.OnceValue(func() (hidden bool) {
	defer func() { hidden = recover() == nil }()
	var v any
	panic(v)
})
