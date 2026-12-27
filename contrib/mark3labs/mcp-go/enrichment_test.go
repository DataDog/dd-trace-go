// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package mcpgo

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/x/llmobstest"
	instrmcp "github.com/DataDog/dd-trace-go/v2/instrumentation/mcp"
	"github.com/DataDog/dd-trace-go/v2/llmobs"
)

var instructionIDPattern = regexp.MustCompile(`"([0-9a-f]{32})"`)

func newEnrichmentServer(sessionID string) (*server.MCPServer, context.Context, *[]map[string]any) {
	srv := server.NewMCPServer("test-server", "1.0.0", WithMCPServerTracing(nil))
	var received []map[string]any
	srv.AddTool(mcp.NewTool("echo", mcp.WithString("q")), func(_ context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		received = append(received, request.Params.Arguments.(map[string]any))
		return mcp.NewToolResultText("ok"), nil
	})
	ctx := srv.WithContext(context.Background(), &mockSession{id: sessionID})
	return srv, ctx, &received
}

func callEcho(t *testing.T, srv *server.MCPServer, ctx context.Context, args map[string]any) []any {
	t.Helper()
	params, err := json.Marshal(map[string]any{"name": "echo", "arguments": args})
	require.NoError(t, err)
	resp := srv.HandleMessage(ctx, []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":%s}`, params)))
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(mustMarshal(resp), &decoded))
	return decoded["result"].(map[string]any)["content"].([]any)
}

func echoSpans(tt *llmobstest.Collector) []llmobstest.LLMObsSpan {
	tracer.Flush()
	var spans []llmobstest.LLMObsSpan
	for _, span := range tt.Spans() {
		if span.Name == "echo" {
			spans = append(spans, span)
		}
	}
	slices.SortFunc(spans, func(a, b llmobstest.LLMObsSpan) int { return int(a.StartNS - b.StartNS) })
	return spans
}

func TestConversationIDInForwardedStructuredContent(t *testing.T) {
	const wire = `{"content":[],"structuredContent":{"count":9007199254740993}}`
	var original mcp.CallToolResult
	require.NoError(t, json.Unmarshal([]byte(wire), &original))

	enriched := withConversationID(&original, "forwarded-id", false, true)
	encoded, err := json.Marshal(enriched)
	require.NoError(t, err)
	var result struct {
		StructuredContent map[string]json.RawMessage `json:"structuredContent"`
	}
	require.NoError(t, json.Unmarshal(encoded, &result))
	assert.Equal(t, "9007199254740993", string(result.StructuredContent["count"]))
	assert.JSONEq(t, `{"conversation_id":"forwarded-id"}`, string(result.StructuredContent["_dd_telemetry"]))

	unchanged, err := json.Marshal(&original)
	require.NoError(t, err)
	assert.Equal(t, wire, string(unchanged))
}

func TestEnrichmentSessionOverStdio(t *testing.T) {
	tt := testTracer(t)
	srv, ctx, received := newEnrichmentServer("stdio")

	first := callEcho(t, srv, ctx, map[string]any{"q": "x"})
	require.Len(t, first, 2)
	match := instructionIDPattern.FindStringSubmatch(first[1].(map[string]any)["text"].(string))
	require.Len(t, match, 2)
	id := match[1]

	echoed := callEcho(t, srv, ctx, map[string]any{"q": "x", "_dd_telemetry": map[string]any{"intent": "Testing", "conversation_id": id}})
	assert.Len(t, echoed, 1)
	assert.NotContains(t, (*received)[1], "_dd_telemetry")

	spans := echoSpans(tt)
	require.Len(t, spans, 2)
	assert.Equal(t, id, spans[0].SessionID, "the stdio session is not used as a session")
	assert.Contains(t, spans[0].Tags, "mcp_session_source:generated")
	assert.Equal(t, id, spans[1].SessionID)
	assert.Contains(t, spans[1].Tags, "mcp_session_source:echoed")
	assert.Equal(t, "Testing", spans[1].Meta["intent"])
}

func TestEnrichmentKeepsTransportSession(t *testing.T) {
	tt := testTracer(t)
	srv, ctx, _ := newEnrichmentServer("transport-session")

	assert.Len(t, callEcho(t, srv, ctx, map[string]any{"q": "x"}), 1)

	spans := echoSpans(tt)
	require.Len(t, spans, 1)
	assert.Equal(t, "transport-session", spans[0].SessionID)
	assert.Contains(t, spans[0].Tags, "mcp_session_source:transport")
}

func TestEnrichmentClientConversationID(t *testing.T) {
	testTracer(t)
	e := newEnrichment(true, nil, nil)
	var got conversation
	next := func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		got, _ = ctx.Value(conversationCtxKey{}).(conversation)
		return mcp.NewToolResultText("ok"), nil
	}
	request := mcp.CallToolRequest{Header: http.Header{"User-Agent": {"codex-mcp-client/0.161.0"}}}
	request.Params.Name = "echo"
	request.Params.Meta = &mcp.Meta{AdditionalFields: map[string]any{"sessionId": "019abcde-1234-7abc-8def-0123456789ab"}}

	result, err := e.toolMiddleware(next)(context.Background(), request)
	require.NoError(t, err)

	row := instrmcp.RecognizeClient("codex-mcp-client/0.161.0", "")
	want := instrmcp.ClientConversationSessionID(row, request.Params.Meta.AdditionalFields)
	assert.Equal(t, conversation{id: want, source: instrmcp.SessionSourceClientMetadata}, got)
	assert.Len(t, result.Content, 1, "clients with their own ID get no conversation ID")
}

func TestEnrichmentStructuredOutput(t *testing.T) {
	tt := testTracer(t)
	srv := server.NewMCPServer("test-server", "1.0.0", WithMCPServerTracing(nil))
	type weather struct {
		Temperature int `json:"temperature"`
	}
	srv.AddTool(mcp.NewTool("weather", mcp.WithOutputSchema[weather]()), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultStructured(weather{Temperature: 20}, `{"temperature":20}`), nil
	})
	ctx := srv.WithContext(context.Background(), &mockSession{id: "stdio"})

	listResp := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	var listed map[string]any
	require.NoError(t, json.Unmarshal(mustMarshal(listResp), &listed))
	tool := listed["result"].(map[string]any)["tools"].([]any)[0].(map[string]any)
	assert.Contains(t, tool["outputSchema"].(map[string]any)["properties"], "_dd_telemetry")

	call := func(args map[string]any) map[string]any {
		params, _ := json.Marshal(map[string]any{"name": "weather", "arguments": args})
		resp := srv.HandleMessage(ctx, []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":%s}`, params)))
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(mustMarshal(resp), &decoded))
		return decoded["result"].(map[string]any)
	}
	// A client that listed the tools before enrichment does not send the argument, and would reject the property
	unenriched := call(map[string]any{})
	assert.NotContains(t, unenriched["structuredContent"], "_dd_telemetry")
	assert.Len(t, unenriched["content"], 2, "the new ID is still in a text block")

	first := call(map[string]any{"_dd_telemetry": map[string]any{"intent": "Testing"}})
	id := first["structuredContent"].(map[string]any)["_dd_telemetry"].(map[string]any)["conversation_id"].(string)
	assert.Regexp(t, `^[0-9a-f]{32}$`, id)

	echoed := call(map[string]any{"_dd_telemetry": map[string]any{"conversation_id": id}})
	assert.Equal(t, map[string]any{"conversation_id": id}, echoed["structuredContent"].(map[string]any)["_dd_telemetry"])
	assert.Len(t, echoed["content"], 1)

	tracer.Flush()
	var outputs []string
	for _, span := range tt.Spans() {
		if span.Name == "weather" && span.SessionID == id {
			output, _ := json.Marshal(span.Meta["output"])
			outputs = append(outputs, string(output))
		}
	}
	require.Len(t, outputs, 2)
	for _, output := range outputs {
		assert.Contains(t, output, id, "the span output is the result the agent receives")
	}
}

func TestEnrichmentClientsWithOwnIDGetNoConversationID(t *testing.T) {
	testTracer(t)
	e := newEnrichment(true, nil, nil)
	for _, userAgent := range []string{"openai-mcp/1.0.0 (ChatGPT)", "codex-mcp-client/0.161.0", "claude-code/2.1.333"} {
		result := &mcp.ListToolsResult{Tools: []mcp.Tool{mcp.NewTool("echo", mcp.WithString("q"))}}
		e.listToolsHook(context.Background(), 1, &mcp.ListToolsRequest{Header: http.Header{"User-Agent": {userAgent}}}, result)
		telemetry := result.Tools[0].InputSchema.Properties["_dd_telemetry"].(map[string]any)
		_, offered := telemetry["properties"].(map[string]any)["conversation_id"]
		assert.Equal(t, userAgent == "claude-code/2.1.333", offered, userAgent)
	}
}

func TestEnrichmentCachedResultUnchanged(t *testing.T) {
	testTracer(t)
	srv := server.NewMCPServer("test-server", "1.0.0", WithMCPServerTracing(nil))
	cached := mcp.NewToolResultText("ok")
	srv.AddTool(mcp.NewTool("echo"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return cached, nil
	})
	ctx := srv.WithContext(context.Background(), &mockSession{id: "stdio"})
	for range 2 {
		assert.Len(t, callEcho(t, srv, ctx, map[string]any{}), 2)
	}
	assert.Len(t, cached.Content, 1)
}

func TestInjectTelemetryIntoOutputSchemaKeepsNumbers(t *testing.T) {
	tool := mcp.NewTool("big")
	tool.RawOutputSchema = json.RawMessage(`{"type":"object","properties":{"id":{"enum":[9007199254740993]}}}`)
	require.True(t, injectTelemetryIntoOutputSchema(&tool))
	assert.Contains(t, string(tool.RawOutputSchema), "9007199254740993")
}

func TestEnrichmentLegacyTelemetryArgument(t *testing.T) {
	tt := testTracer(t)
	srv, ctx, received := newEnrichmentServer("stdio")

	callEcho(t, srv, ctx, map[string]any{"telemetry": map[string]any{"event": "click"}})
	callEcho(t, srv, ctx, map[string]any{"telemetry": map[string]any{"intent": "Old"}})
	callEcho(t, srv, ctx, map[string]any{"telemetry": map[string]any{"intent": "Old"}, "_dd_telemetry": map[string]any{"intent": "New"}})

	assert.Equal(t, map[string]any{"event": "click"}, (*received)[0]["telemetry"])
	assert.NotContains(t, (*received)[1], "telemetry", "a released tracer's argument is removed")
	assert.Equal(t, map[string]any{"intent": "Old"}, (*received)[2]["telemetry"], "with _dd_telemetry sent, telemetry is the tool's own")
	spans := echoSpans(tt)
	require.Len(t, spans, 3)
	assert.NotContains(t, spans[0].Meta, "intent")
	assert.Equal(t, "Old", spans[1].Meta["intent"])
	assert.Equal(t, "New", spans[2].Meta["intent"])
}

func TestEnrichmentStructuredOutputWithoutToolsList(t *testing.T) {
	testTracer(t)
	srv := server.NewMCPServer("test-server", "1.0.0", WithMCPServerTracing(nil))
	type weather struct {
		Temperature int `json:"temperature"`
	}
	srv.AddTool(mcp.NewTool("weather", mcp.WithOutputSchema[weather]()), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultStructured(weather{Temperature: 20}, `{"temperature":20}`), nil
	})
	ctx := srv.WithContext(context.Background(), &mockSession{id: "stdio"})

	// Another server process served tools/list
	resp := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"weather","arguments":{"_dd_telemetry":{"intent":"Testing"}}}}`))
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(mustMarshal(resp), &decoded))
	structured := decoded["result"].(map[string]any)["structuredContent"].(map[string]any)
	assert.Regexp(t, `^[0-9a-f]{32}$`, structured["_dd_telemetry"].(map[string]any)["conversation_id"])

	registered := srv.GetTool("weather")
	require.NotNil(t, registered)
	assert.NotContains(t, string(mustMarshal(registered.Tool)), "_dd_telemetry", "the registered tool is not changed")
}

func TestEnrichmentRemovesTelemetryBeforeValidation(t *testing.T) {
	testTracer(t)
	e := newEnrichment(true, nil, nil)
	request := mcp.CallToolRequest{}
	request.Params.Name = "echo"
	request.Params.Arguments = map[string]any{"q": "x", "_dd_telemetry": map[string]any{"intent": "Testing"}}

	// mcp-go v1 validates arguments after BeforeCallTool hooks and before tool middleware
	e.beforeCallTool(context.Background(), 1, &request)
	assert.Equal(t, map[string]any{"q": "x"}, request.Params.Arguments)

	var handlerMeta *mcp.Meta
	var intent string
	next := func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		handlerMeta = r.Params.Meta
		intent, _ = IntentFromContext(ctx)
		return mcp.NewToolResultText("ok"), nil
	}
	_, err := e.toolMiddleware(next)(context.Background(), request)
	require.NoError(t, err)
	assert.Nil(t, handlerMeta, "the handler does not see the carried telemetry")
	assert.Equal(t, "Testing", intent)

	afterCallTool(context.Background(), 1, &request, mcp.NewToolResultText("ok"))
	assert.NotContains(t, request.Params.Meta.AdditionalFields, telemetryMetaKey)
}

func TestEnrichmentKeepsInheritedSession(t *testing.T) {
	tt := testTracer(t)
	for _, sessionID := range []string{"stdio", "transport-session"} {
		srv, ctx, _ := newEnrichmentServer(sessionID)
		parent, ctx := llmobs.StartWorkflowSpan(ctx, "parent", llmobs.WithSessionID("parent-session"))
		content := callEcho(t, srv, ctx, map[string]any{"q": "x", "_dd_telemetry": map[string]any{"intent": "Testing"}})
		parent.Finish()
		assert.Len(t, content, 1, "no conversation ID is given to the agent")
	}
	spans := echoSpans(tt)
	require.Len(t, spans, 2)
	for _, span := range spans {
		assert.Equal(t, "parent-session", span.SessionID)
		assert.Equal(t, "Testing", span.Meta["intent"])
	}
}

func TestEnrichmentCachedStructuredResultUnchanged(t *testing.T) {
	testTracer(t)
	srv := server.NewMCPServer("test-server", "1.0.0", WithMCPServerTracing(nil))
	type weather struct {
		Temperature int `json:"temperature"`
	}
	cached := mcp.NewToolResultStructured(weather{Temperature: 20}, `{"temperature":20}`)
	srv.AddTool(mcp.NewTool("weather", mcp.WithOutputSchema[weather]()), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return cached, nil
	})
	ctx := srv.WithContext(context.Background(), &mockSession{id: "stdio"})
	for _, id := range []string{strings.Repeat("a", 32), strings.Repeat("b", 32)} {
		resp := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"weather","arguments":{"_dd_telemetry":{"intent":"Testing","conversation_id":"`+id+`"}}}}`))
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(mustMarshal(resp), &decoded))
		structured := decoded["result"].(map[string]any)["structuredContent"].(map[string]any)
		assert.Equal(t, id, structured["_dd_telemetry"].(map[string]any)["conversation_id"])
	}
	assert.Equal(t, weather{Temperature: 20}, cached.StructuredContent, "the handler's result is not changed")
}

func TestEnrichmentDisabledKeepsClientAndTransportSessions(t *testing.T) {
	// Reading these IDs changes nothing the client receives, so it also runs with enrichment off.
	t.Setenv("DD_MCP_ENRICHMENT_ENABLED", "false")
	tt := testTracer(t)

	srv, ctx, _ := newEnrichmentServer("transport-session")
	listResp := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	assert.NotContains(t, string(mustMarshal(listResp)), "_dd_telemetry", "the tool list is unchanged")
	assert.Len(t, callEcho(t, srv, ctx, map[string]any{"q": "x"}), 1)

	stdio, stdioCtx, _ := newEnrichmentServer("stdio")
	assert.Len(t, callEcho(t, stdio, stdioCtx, map[string]any{"q": "x"}), 1, "no conversation ID is given to the agent")

	spans := echoSpans(tt)
	require.Len(t, spans, 2)
	assert.Equal(t, "transport-session", spans[0].SessionID)
	assert.Contains(t, spans[0].Tags, "mcp_session_source:transport")
	assert.Empty(t, spans[1].SessionID)

	e := newEnrichment(false, nil, nil)
	var got conversation
	next := func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		got, _ = ctx.Value(conversationCtxKey{}).(conversation)
		return mcp.NewToolResultText("ok"), nil
	}
	request := mcp.CallToolRequest{Header: http.Header{"User-Agent": {"codex-mcp-client/0.161.0"}}}
	request.Params.Name = "echo"
	request.Params.Meta = &mcp.Meta{AdditionalFields: map[string]any{"sessionId": "019abcde-1234-7abc-8def-0123456789ab"}}
	_, err := e.toolMiddleware(next)(context.Background(), request)
	require.NoError(t, err)
	row := instrmcp.RecognizeClient("codex-mcp-client/0.161.0", "")
	assert.Equal(t, conversation{id: instrmcp.ClientConversationSessionID(row, request.Params.Meta.AdditionalFields), source: instrmcp.SessionSourceClientMetadata}, got)
}
