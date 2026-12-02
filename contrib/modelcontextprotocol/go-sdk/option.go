// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package gosdk

import "context"

type config struct {
	intentCapturePredicate func(context.Context) bool
}

type Option func(*config)

// WithIntentCapture is kept for compatibility. Intent capture is enabled by
// default, and is controlled with the DD_MCP_ENRICHMENT_ENABLED and
// DD_MCP_CAPTURE_INTENT environment variables.
func WithIntentCapture() Option {
	return WithIntentCapturePredicate(func(context.Context) bool { return true })
}

// WithIntentCapturePredicate gates MCP enrichment (intent and session capture)
// per request using the supplied predicate. The predicate is consulted on every
// tools/list and tools/call: when it returns false, the request is not enriched
// (no schema injection, no telemetry stripping, no intent or session). The
// DD_MCP_ENRICHMENT_ENABLED and DD_MCP_CAPTURE_INTENT environment variables can
// still turn enrichment off.
func WithIntentCapturePredicate(predicate func(context.Context) bool) Option {
	return func(cfg *config) {
		cfg.intentCapturePredicate = predicate
	}
}
