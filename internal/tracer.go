// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024 Datadog, Inc.

package internal

import "sync/atomic"

var (
	tracerInit atomic.Bool
)

func SetTracerInitialized(val bool) {
	tracerInit.Store(val)
}

func TracerInitialized() bool {
	return tracerInit.Load()
}

// ServiceOverride bundles a service name with its source for atomic tag
// handling, avoiding map iteration order issues when both need to be set
// together during span initialization.
type ServiceOverride struct {
	Name   string
	Source string
}

// StatusError is an error derived from a response status code.
type StatusError struct {
	Err       error
	ErrorType string
}

// PanicError is the value of a recovered panic, to set under ext.Error while the panicking frames are on the stack.
// NoStack skips the stack capture, for handlers that configured NoDebugStack.
type PanicError struct {
	Value   any
	NoStack bool
	Stack   string // Optional panic stack captured before the handler unwound.
}
