// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package errortrace provides an error type that records the stack trace of
// the place where the error was created or wrapped.
//
// # Automatic error tracking
//
// Orchestrion and otelc can wrap the error returned by every function, method
// and function literal of an application in a [TracerError]. This is opt-in:
// orchestrion/all and otelc/all do not include it.
//
// With Orchestrion, import this package in orchestrion.tool.go. With otelc,
// import it in otel.instrumentation.go:
//
//	import _ "github.com/DataDog/dd-trace-go/v2/instrumentation/errortrace" // integration
//
// A wrapped error has a different type, so a comparison such as err == io.EOF
// is false. Use [errors.Is] and [errors.As].
//
// To leave out one function, add //orchestrion:ignore or //otelc:ignore to it.
package errortrace
