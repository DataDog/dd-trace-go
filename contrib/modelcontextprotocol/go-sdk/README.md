# MCP Go-SDK Integration

This integration provides Datadog tracing for the [modelcontextprotocol/go-sdk](https://github.com/modelcontextprotocol/go-sdk) library.

## Usage

```go
import (
    gosdktrace "github.com/DataDog/dd-trace-go/contrib/modelcontextprotocol/go-sdk/v2"
    "github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
    "github.com/modelcontextprotocol/go-sdk/mcp"
)

func main() {
	tracer.Start()
	defer tracer.Stop()

	server := mcp.NewServer(&mcp.Implementation{Name: "my-server", Version: "1.0.0"}, nil)
	
	// Add tracing middleware
	gosdktrace.AddTracing(server)

}
```

## Features

`AddTracing` automatically traces:
- **Tool calls**: Creates LLMObs tool spans with input/output annotation for all tool invocations
- **Session initialization**: Creates LLMObs task spans for session initialization, including client information

MCP enrichment is enabled by default when LLM Observability is enabled. Each tool schema gets a `_dd_telemetry` parameter, which is removed before the tool is called:
- `_dd_telemetry.intent`: the client's explanation of why it calls the tool, recorded as the span's intent.
- `_dd_telemetry.conversation_id`: groups tool calls into LLM Observability sessions. A tool call without it gets a generated ID, which its result gives back to the client to send on later calls.

The session of a tool call is, in order: a session the tool span gets from a parent LLM Observability span, the client's own conversation ID from the request `_meta` (for example Codex or ChatGPT), the transport session ID of stateful servers, or `_dd_telemetry.conversation_id`. Stateful servers and clients that send their own ID get no `conversation_id` parameter.

A `_dd_telemetry` argument is removed even when enrichment or LLM Observability is off, since a client can keep a tool list from when they were on. A `telemetry` argument from clients that kept a tool list from an earlier tracer version is also removed, when it has that version's shape.

Tools with an output schema also get the conversation ID in `structuredContent`. go-sdk has no public way to look up registered tools, so each server process learns these tools when it serves `tools/list`. With several server processes behind a load balancer, a process that did not serve the client's `tools/list` leaves the ID out of `structuredContent`. A new ID is still in the text content.

Set `DD_MCP_ENRICHMENT_ENABLED=false` to turn off enrichment, or use `WithIntentCapturePredicate` to turn it off per request. The environment variable controls only the `_dd_telemetry` parameter and the changes to tool results: with it set to `false`, tool spans still get a session from the client's own conversation ID or the transport session of stateful servers, since reading them changes nothing the client receives. A predicate that returns `false` leaves the request untouched, and the tool span gets no session.

