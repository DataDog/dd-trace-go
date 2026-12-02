# MCP-Go Integration

This integration provides Datadog tracing for the [mark3labs/mcp-go](https://github.com/mark3labs/mcp-go) library.

Both hooks and middleware are used.

## Usage

```go
import (
    mcpgotrace "github.com/DataDog/dd-trace-go/contrib/mark3labs/mcp-go/v2"
    "github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
    "github.com/mark3labs/mcp-go/server"
)

func main() {
	tracer.Start()
	defer tracer.Stop()

    // Do not use with `server.WithHooks(...)`, as this overwrites the tracing hooks. 
    // To add custom hooks alongside tracing, pass them via TracingConfig.Hooks, e.g.:
    // mcpgotrace.WithMCPServerTracing(&mcpgotrace.TracingConfig{Hooks: customHooks})

    srv := server.NewMCPServer("my-server", "1.0.0",
		mcpgotrace.WithMCPServerTracing(nil))
}
```

## Features

The integration automatically traces:
- **Tool calls**: Creates LLMObs tool spans with input/output annotation for all tool invocations
- **Session initialization**: Create LLMObs task spans for session initialization, including client information.

MCP enrichment is enabled by default when LLM Observability is enabled. Each tool schema gets a `telemetry` parameter, which is removed before the tool is called:
- `telemetry.intent`: the client's explanation of why it calls the tool, recorded as the span's intent.
- `telemetry.conversation_id`: groups tool calls into LLM Observability sessions. A tool call without it gets a generated ID, which its result gives back to the client to send on later calls.

The session of a tool call is, in order: the client's own conversation ID from the request `_meta` (for example Codex or ChatGPT), the transport session ID of stateful servers, or `telemetry.conversation_id`. Stateful servers and clients that send their own ID get no `conversation_id` parameter.

Set `DD_MCP_ENRICHMENT_ENABLED=false` to turn off enrichment, or `DD_MCP_CAPTURE_INTENT=false` to turn off intent capture and keep sessions.