// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package mcpgo

import (
	"context"

	"github.com/mark3labs/mcp-go/server"

	instrmcp "github.com/DataDog/dd-trace-go/v2/instrumentation/mcp"
)

// The file contains methods for easily adding tracing and intent capture to a MCP server.

// TracingConfig holds configuration for adding tracing to an MCP server.
type TracingConfig struct {
	// Hooks allows you to provide custom hooks that will be merged with Datadog tracing hooks.
	// If nil, only Datadog tracing hooks will be added and any custom hooks provided via server.WithHooks(...) will be removed.
	// If provided, your custom hooks will be executed alongside Datadog tracing hooks.
	Hooks *server.Hooks
	// IntentCaptureEnabled has no effect.
	//
	// Deprecated: MCP enrichment (intent and session capture) is enabled by
	// default, and is controlled with the DD_MCP_ENRICHMENT_ENABLED environment
	// variable or IntentCaptureEnabledFunc.
	IntentCaptureEnabled bool
	// IntentCaptureEnabledFunc is a per-request predicate that gates MCP enrichment
	// (intent and session capture). It is consulted on every tools/list and
	// tools/call: if it returns false, that request is not enriched (no schema
	// injection, no telemetry stripping, no intent or session).
	// DD_MCP_ENRICHMENT_ENABLED=false still turns enrichment off.
	IntentCaptureEnabledFunc func(ctx context.Context) bool
	// RedactToolOutput replaces the tool result body sent to LLMObs with a
	// fixed "[REDACTED]" string. Use this when data access control policies
	// forbid forwarding tool output to LLMObs traces.
	//
	// The result.IsError flag is still honored for span error status — only
	// the output content is redacted.
	RedactToolOutput bool
}

// WithMCPServerTracing adds Datadog tracing to an MCP server.
// Pass this option to server.NewMCPServer to enable tracing.
//
// Do not use with `server.WithHooks(...)`, as this overwrites the hooks.
// Instead, pass custom hooks in the TracingConfig, which will be merged with tracing hooks.
//
// Usage:
//
//	// Simple usage with only tracing hooks
//	srv := server.NewMCPServer("my-server", "1.0.0",
//	    WithMCPServerTracing(nil))
//
//	// With custom hooks
//	customHooks := &server.Hooks{}
//	customHooks.AddBeforeInitialize(func(ctx context.Context, id any, request *mcp.InitializeRequest) {
//	    // Your custom logic here
//	})
//	srv := server.NewMCPServer("my-server", "1.0.0",
//	    WithMCPServerTracing(&TracingConfig{Hooks: customHooks}))
func WithMCPServerTracing(options *TracingConfig) server.ServerOption {
	return func(s *server.MCPServer) {
		if options == nil {
			options = new(TracingConfig)
		}

		hooks := options.Hooks

		// Append hooks (hooks is a private field)
		if hooks == nil {
			hooks = &server.Hooks{}
		}
		appendTracingHooks(hooks)

		server.WithHooks(hooks)(s)

		// mcp-go runs middleware in registration order (first registered runs first).
		// Enrichment runs first so the span records the request without the telemetry
		// parameter, and toolHandlerMiddleware annotates the intent and session from ctx.
		e := newEnrichment(instrmcp.EnrichmentEnabled(), options.IntentCaptureEnabledFunc, s)
		hooks.AddAfterListTools(e.listToolsHook)
		hooks.AddBeforeCallTool(e.beforeCallTool)
		hooks.AddAfterCallTool(afterCallTool)
		server.WithToolHandlerMiddleware(e.toolMiddleware)(s)

		// The redaction middleware sets its ctx flag before toolHandlerMiddleware
		// annotates the LLMObs span.
		if options.RedactToolOutput {
			server.WithToolHandlerMiddleware(redactToolOutputMiddleware)(s)
		}

		server.WithToolHandlerMiddleware(toolHandlerMiddleware)(s)
	}
}
