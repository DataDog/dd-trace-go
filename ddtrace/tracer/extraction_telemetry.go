// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package tracer

import (
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
)

// Telemetry for incoming trace context. These counts show how often a trace
// breaks because the context sent by the caller was absent, malformed or in
// conflict with another header style.
//
// The tag slices are shared and hold a single tag, so passing them to
// telemetry.Count neither allocates nor races.
var (
	headerStyleDatadogTags      = []string{"header_style:datadog"}
	headerStyleTracecontextTags = []string{"header_style:tracecontext"}
	segmentNewTags              = []string{"new_continued:new"}
	segmentContinuedTags        = []string{"new_continued:continued"}
)

// extractionStyleTags returns the telemetry tags for the propagators whose
// extraction outcome is counted, or nil for the others.
func extractionStyleTags(p Propagator) []string {
	switch p.(type) {
	case *propagator:
		return headerStyleDatadogTags
	case *propagatorW3c:
		return headerStyleTracecontextTags
	default:
		return nil
	}
}

// reportExtractionOutcome counts the result of extracting one header style
// from an incoming carrier: extracted, missing (no header for this style) or
// malformed (the header was there but could not be read).
func reportExtractionOutcome(p Propagator, ctx *SpanContext, err error) {
	tags := extractionStyleTags(p)
	if tags == nil || err == ErrInvalidCarrier {
		return
	}
	name := "context_header_style.extracted"
	switch {
	case err == ErrSpanContextNotFound, err == nil && ctx == nil:
		name = "context_header_style.missing"
	case err != nil:
		name = "context_header_style.malformed"
	}
	telemetry.Count(telemetry.NamespaceTracers, name, tags).Submit(1)
}

// reportExtractionMismatch counts a header style whose trace ID differs from
// the context already extracted. The tracer keeps the first context and only
// links this one, so the caller's trace is cut here.
func reportExtractionMismatch(p Propagator) {
	if tags := extractionStyleTags(p); tags != nil {
		telemetry.Count(telemetry.NamespaceTracers, "context_header_style.mismatch", tags).Submit(1)
	}
}

// reportSegmentCreated counts a new local trace segment, tagged new when it
// starts a trace and continued when it carries on a distributed trace.
func reportSegmentCreated(parent *SpanContext) {
	tags := segmentNewTags
	if parent != nil && !parent.baggageOnly { // +checklocksignore - Read-only after init.
		tags = segmentContinuedTags
	}
	telemetry.Count(telemetry.NamespaceTracers, "trace_segments_created", tags).Submit(1)
}
