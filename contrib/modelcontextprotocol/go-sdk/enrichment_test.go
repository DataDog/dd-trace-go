// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package gosdk

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/x/llmobstest"
	instrmcp "github.com/DataDog/dd-trace-go/v2/instrumentation/mcp"
	"github.com/DataDog/dd-trace-go/v2/llmobs"
)

var instructionIDPattern = regexp.MustCompile(`"([0-9a-f]{32})"`)

// newEnrichmentServer reads the enrichment environment variables, so tests set them first.
func newEnrichmentServer(t *testing.T, properties map[string]*jsonschema.Schema) (*mcp.ClientSession, *[]map[string]any) {
	t.Helper()
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	AddTracing(server)
	var received []map[string]any
	server.AddTool(&mcp.Tool{
		Name:        "echo",
		Description: "echo",
		InputSchema: &jsonschema.Schema{Type: "object", Properties: properties},
	}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args map[string]any
		_ = json.Unmarshal(req.Params.Arguments, &args)
		received = append(received, args)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})

	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { serverSession.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { clientSession.Close() })
	return clientSession, &received
}

func listedEchoSchema(t *testing.T, session *mcp.ClientSession) map[string]any {
	t.Helper()
	res, err := session.ListTools(context.Background(), &mcp.ListToolsParams{})
	require.NoError(t, err)
	require.Len(t, res.Tools, 1)
	schema, ok := res.Tools[0].InputSchema.(map[string]any)
	require.True(t, ok)
	return schema
}

func callEcho(t *testing.T, session *mcp.ClientSession, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "echo", Arguments: args})
	require.NoError(t, err)
	return res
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

func TestEnrichmentSession(t *testing.T) {
	tt := testTracer(t)
	session, received := newEnrichmentServer(t, map[string]*jsonschema.Schema{"q": {Type: "string"}})

	schema := listedEchoSchema(t, session)
	telemetry := schema["properties"].(map[string]any)["_dd_telemetry"].(map[string]any)
	assert.Contains(t, telemetry["properties"], "intent")
	assert.Contains(t, telemetry["properties"], "conversation_id")
	assert.Contains(t, schema["required"], "_dd_telemetry")

	first := callEcho(t, session, map[string]any{"q": "x"})
	require.Len(t, first.Content, 2)
	match := instructionIDPattern.FindStringSubmatch(first.Content[1].(*mcp.TextContent).Text)
	require.Len(t, match, 2)
	id := match[1]

	echoed := callEcho(t, session, map[string]any{"q": "x", "_dd_telemetry": map[string]any{"intent": "Testing", "conversation_id": id}})
	assert.Len(t, echoed.Content, 1)
	assert.NotContains(t, (*received)[1], "_dd_telemetry")

	invented := callEcho(t, session, map[string]any{"q": "x", "_dd_telemetry": map[string]any{"conversation_id": "made-up"}})
	assert.Len(t, invented.Content, 2)

	spans := echoSpans(tt)
	require.Len(t, spans, 3)
	assert.Equal(t, id, spans[0].SessionID)
	assert.Contains(t, spans[0].Tags, "mcp_session_source:generated")
	assert.Equal(t, id, spans[1].SessionID)
	assert.Contains(t, spans[1].Tags, "mcp_session_source:echoed")
	assert.Equal(t, "Testing", spans[1].Meta["intent"])
	assert.NotContains(t, []string{"", "made-up", id}, spans[2].SessionID)
	assert.Contains(t, spans[2].Tags, "mcp_session_source:generated")
}

func TestEnrichmentDisabledStillRemovesTelemetry(t *testing.T) {
	// Clients can keep a tool schema listed while enrichment was on.
	t.Setenv("DD_MCP_ENRICHMENT_ENABLED", "false")
	tt := testTracer(t)
	session, received := newEnrichmentServer(t, map[string]*jsonschema.Schema{"q": {Type: "string"}})

	assert.NotContains(t, listedEchoSchema(t, session)["properties"], "_dd_telemetry")
	res := callEcho(t, session, map[string]any{"q": "x", "_dd_telemetry": map[string]any{"intent": "Testing"}})
	assert.Len(t, res.Content, 1)
	assert.NotContains(t, (*received)[0], "_dd_telemetry")

	spans := echoSpans(tt)
	require.Len(t, spans, 1)
	assert.Empty(t, spans[0].SessionID)
	assert.NotContains(t, spans[0].Meta, "intent")
}

func TestEnrichmentKeepsOwnTelemetryArgument(t *testing.T) {
	tt := testTracer(t)
	session, received := newEnrichmentServer(t, map[string]*jsonschema.Schema{"_dd_telemetry": {Type: "object"}})

	telemetry := listedEchoSchema(t, session)["properties"].(map[string]any)["_dd_telemetry"].(map[string]any)
	assert.NotContains(t, telemetry, "properties")

	res := callEcho(t, session, map[string]any{"_dd_telemetry": map[string]any{"event": "click"}})
	assert.Len(t, res.Content, 1)
	assert.Equal(t, map[string]any{"event": "click"}, (*received)[0]["_dd_telemetry"])

	spans := echoSpans(tt)
	require.Len(t, spans, 1)
	assert.Empty(t, spans[0].SessionID)
}

func TestEnrichmentLegacyTelemetryArgument(t *testing.T) {
	tt := testTracer(t)
	session, received := newEnrichmentServer(t, map[string]*jsonschema.Schema{"telemetry": {Type: "object"}})

	properties := listedEchoSchema(t, session)["properties"].(map[string]any)
	assert.Contains(t, properties["_dd_telemetry"], "properties", "a tool's own telemetry argument no longer blocks enrichment")
	assert.NotContains(t, properties["telemetry"], "properties")

	callEcho(t, session, map[string]any{"telemetry": map[string]any{"event": "click"}})
	callEcho(t, session, map[string]any{"telemetry": map[string]any{"intent": "Old"}})
	callEcho(t, session, map[string]any{"telemetry": map[string]any{"intent": "Old"}, "_dd_telemetry": map[string]any{"intent": "New"}})

	assert.Equal(t, map[string]any{"event": "click"}, (*received)[0]["telemetry"])
	assert.NotContains(t, (*received)[1], "telemetry", "a released tracer's argument is removed")
	assert.Equal(t, map[string]any{"intent": "Old"}, (*received)[2]["telemetry"], "with _dd_telemetry sent, telemetry is the tool's own")
	spans := echoSpans(tt)
	require.Len(t, spans, 3)
	assert.NotContains(t, spans[0].Meta, "intent")
	assert.NotEmpty(t, spans[0].SessionID)
	assert.Equal(t, "Old", spans[1].Meta["intent"])
	assert.Equal(t, "New", spans[2].Meta["intent"])
}

func TestEnrichmentClientConversationID(t *testing.T) {
	tt := testTracer(t)
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	AddTracing(server)
	server.AddTool(&mcp.Tool{Name: "echo", InputSchema: &jsonschema.Schema{Type: "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	require.NoError(t, err)
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "codex-mcp-client", Version: "0.161.0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	require.NoError(t, err)
	defer session.Close()

	telemetry := listedEchoSchema(t, session)["properties"].(map[string]any)["_dd_telemetry"].(map[string]any)
	assert.NotContains(t, telemetry["properties"], "conversation_id", "clients that send their own ID need no conversation_id")

	meta := mcp.Meta{"sessionId": "019abcde-1234-7abc-8def-0123456789ab"}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{}, Meta: meta})
	require.NoError(t, err)
	assert.Len(t, res.Content, 1)

	spans := echoSpans(tt)
	require.Len(t, spans, 1)
	assert.Equal(t, instrmcp.ClientConversationSessionID(instrmcp.RecognizeClient("", "codex-mcp-client"), meta), spans[0].SessionID)
	assert.Contains(t, spans[0].Tags, "mcp_session_source:client_metadata")
}

func TestEnrichmentStructuredOutput(t *testing.T) {
	testTracer(t)
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	AddTracing(server)
	type weather struct {
		Temperature int `json:"temperature"`
	}
	mcp.AddTool(server, &mcp.Tool{Name: "weather"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, weather, error) {
		return nil, weather{Temperature: 20}, nil
	})
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	require.NoError(t, err)
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	require.NoError(t, err)
	defer session.Close()

	listed, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	require.NoError(t, err)
	output, ok := listed.Tools[0].OutputSchema.(map[string]any)
	require.True(t, ok)
	assert.Contains(t, output["properties"], "_dd_telemetry")

	// A client that listed the tools before enrichment does not send the argument, and would reject the property
	unenriched, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "weather", Arguments: map[string]any{}})
	require.NoError(t, err)
	assert.NotContains(t, unenriched.StructuredContent, "_dd_telemetry")
	assert.Len(t, unenriched.Content, 2, "the new ID is still in a text block")

	first, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "weather", Arguments: map[string]any{"_dd_telemetry": map[string]any{"intent": "Testing"}}})
	require.NoError(t, err)
	structured := first.StructuredContent.(map[string]any)
	assert.Equal(t, "20", fmt.Sprint(structured["temperature"]))
	id := structured["_dd_telemetry"].(map[string]any)["conversation_id"].(string)
	assert.Regexp(t, `^[0-9a-f]{32}$`, id)

	echoed, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "weather", Arguments: map[string]any{"_dd_telemetry": map[string]any{"conversation_id": id}}})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"conversation_id": id}, echoed.StructuredContent.(map[string]any)["_dd_telemetry"])
}

func TestEnrichmentTransportSession(t *testing.T) {
	tt := testTracer(t)
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	AddTracing(server)
	server.AddTool(&mcp.Tool{Name: "echo", InputSchema: &jsonschema.Schema{Type: "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})
	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	defer httpServer.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: httpServer.URL}, nil)
	require.NoError(t, err)
	defer session.Close()

	telemetry := listedEchoSchema(t, session)["properties"].(map[string]any)["_dd_telemetry"].(map[string]any)
	assert.NotContains(t, telemetry["properties"], "conversation_id", "stateful servers get no conversation_id")
	assert.Len(t, callEcho(t, session, map[string]any{}).Content, 1)

	spans := echoSpans(tt)
	require.Len(t, spans, 1)
	assert.Equal(t, session.ID(), spans[0].SessionID)
	assert.Contains(t, spans[0].Tags, "mcp_session_source:transport")
}

func TestEnrichmentStatelessHTTP(t *testing.T) {
	// Stateless servers make a new SDK session ID for each request, which is not a session of the client.
	// Without GetSessionID, the server also sends that ID to the client, which then uses it as a transport session.
	tt := testTracer(t)
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, &mcp.ServerOptions{GetSessionID: func() string { return "" }})
	AddTracing(server)
	server.AddTool(&mcp.Tool{Name: "echo", InputSchema: &jsonschema.Schema{Type: "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true})
	httpServer := httptest.NewServer(handler)
	defer httpServer.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: httpServer.URL}, nil)
	require.NoError(t, err)
	defer session.Close()

	telemetry := listedEchoSchema(t, session)["properties"].(map[string]any)["_dd_telemetry"].(map[string]any)
	assert.Contains(t, telemetry["properties"], "conversation_id")

	first := callEcho(t, session, map[string]any{})
	require.Len(t, first.Content, 2)
	id := instructionIDPattern.FindStringSubmatch(first.Content[1].(*mcp.TextContent).Text)[1]
	callEcho(t, session, map[string]any{"_dd_telemetry": map[string]any{"conversation_id": id}})

	spans := echoSpans(tt)
	require.Len(t, spans, 2)
	assert.Equal(t, id, spans[0].SessionID)
	assert.Contains(t, spans[0].Tags, "mcp_session_source:generated")
	assert.Equal(t, id, spans[1].SessionID)
	assert.Contains(t, spans[1].Tags, "mcp_session_source:echoed")
}

func TestEnrichmentStatelessWithoutSessionHeader(t *testing.T) {
	// A stateless server makes a new SDK session ID for each request. A client that does not send
	// it back has no transport session, so the injected conversation ID groups its calls.
	tt := testTracer(t)
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	AddTracing(server)
	server.AddTool(&mcp.Tool{Name: "echo", InputSchema: &jsonschema.Schema{Type: "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true})
	httpServer := httptest.NewServer(handler)
	defer httpServer.Close()

	first := postToolCall(t, httpServer.URL, map[string]any{})
	match := regexp.MustCompile(`conversation_id\W+([0-9a-f]{32})`).FindStringSubmatch(first)
	require.Len(t, match, 2)
	postToolCall(t, httpServer.URL, map[string]any{"_dd_telemetry": map[string]any{"conversation_id": match[1]}})

	spans := echoSpans(tt)
	require.Len(t, spans, 2)
	assert.Equal(t, match[1], spans[0].SessionID)
	assert.Contains(t, spans[0].Tags, "mcp_session_source:generated")
	assert.Equal(t, match[1], spans[1].SessionID)
	assert.Contains(t, spans[1].Tags, "mcp_session_source:echoed")
}

// postToolCall sends a tools/call without an Mcp-Session-Id header and returns the response data.
func postToolCall(t *testing.T, url string, args map[string]any) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "echo", "arguments": args}})
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(string(body)))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	var data []string
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		if line, ok := strings.CutPrefix(scanner.Text(), "data: "); ok {
			data = append(data, line)
		}
	}
	return strings.Join(data, "\n")
}

func TestEnrichmentCachedResultUnchanged(t *testing.T) {
	testTracer(t)
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	AddTracing(server)
	cached := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}
	server.AddTool(&mcp.Tool{Name: "echo", InputSchema: &jsonschema.Schema{Type: "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return cached, nil
	})
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	require.NoError(t, err)
	defer serverSession.Close()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil).Connect(ctx, clientTransport, nil)
	require.NoError(t, err)
	defer session.Close()

	for range 2 {
		assert.Len(t, callEcho(t, session, map[string]any{}).Content, 2)
	}
	assert.Len(t, cached.Content, 1)
}

func TestTakeTelemetryKeepsOtherArguments(t *testing.T) {
	testTracer(t)
	req := &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{
		Arguments: json.RawMessage(`{"id":9007199254740993,"_dd_telemetry":{"intent":"x"}}`),
	}}
	telemetry, sent, ok := takeTelemetry(req, true)
	require.True(t, ok)
	assert.True(t, sent)
	assert.Equal(t, map[string]any{"intent": "x"}, telemetry)
	assert.JSONEq(t, `{"id":9007199254740993}`, string(req.Params.Arguments))
}

func TestEnrichmentKeepsInheritedSession(t *testing.T) {
	tt := testTracer(t)
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	AddTracing(server)
	// Added after AddTracing, so it runs first and the tool span is its child
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			parent, ctx := llmobs.StartWorkflowSpan(ctx, "parent", llmobs.WithSessionID("parent-session"))
			defer parent.Finish()
			return next(ctx, method, req)
		}
	})
	var received map[string]any
	server.AddTool(&mcp.Tool{Name: "echo", InputSchema: &jsonschema.Schema{Type: "object"}}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		_ = json.Unmarshal(req.Params.Arguments, &received)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	require.NoError(t, err)
	defer serverSession.Close()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil).Connect(ctx, clientTransport, nil)
	require.NoError(t, err)
	defer session.Close()

	res := callEcho(t, session, map[string]any{"_dd_telemetry": map[string]any{"intent": "Testing"}})
	assert.Len(t, res.Content, 1, "no conversation ID is given to the agent")
	assert.NotContains(t, received, "_dd_telemetry")

	spans := echoSpans(tt)
	require.Len(t, spans, 1)
	assert.Equal(t, "parent-session", spans[0].SessionID)
	assert.Equal(t, "Testing", spans[0].Meta["intent"])
	for _, tag := range spans[0].Tags {
		assert.NotContains(t, tag, "mcp_session_source")
	}
}

func TestEnrichmentDisabledKeepsClientAndTransportSessions(t *testing.T) {
	// Reading these IDs changes nothing the client receives, so it also runs with enrichment off.
	t.Setenv("DD_MCP_ENRICHMENT_ENABLED", "false")
	newServer := func() *mcp.Server {
		server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
		AddTracing(server)
		server.AddTool(&mcp.Tool{Name: "echo", InputSchema: &jsonschema.Schema{Type: "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
		})
		return server
	}
	ctx := context.Background()

	t.Run("client_metadata", func(t *testing.T) {
		tt := testTracer(t)
		clientTransport, serverTransport := mcp.NewInMemoryTransports()
		serverSession, err := newServer().Connect(ctx, serverTransport, nil)
		require.NoError(t, err)
		defer serverSession.Close()
		session, err := mcp.NewClient(&mcp.Implementation{Name: "codex-mcp-client", Version: "0.161.0"}, nil).Connect(ctx, clientTransport, nil)
		require.NoError(t, err)
		defer session.Close()

		assert.NotContains(t, fmt.Sprint(listedEchoSchema(t, session)), "_dd_telemetry", "the tool list is unchanged")
		meta := mcp.Meta{"sessionId": "019abcde-1234-7abc-8def-0123456789ab"}
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{}, Meta: meta})
		require.NoError(t, err)
		assert.Len(t, res.Content, 1)

		spans := echoSpans(tt)
		require.Len(t, spans, 1)
		assert.Equal(t, instrmcp.ClientConversationSessionID(instrmcp.RecognizeClient("", "codex-mcp-client"), meta), spans[0].SessionID)
		assert.Contains(t, spans[0].Tags, "mcp_session_source:client_metadata")
	})

	t.Run("transport", func(t *testing.T) {
		tt := testTracer(t)
		server := newServer()
		httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
		defer httpServer.Close()
		session, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: httpServer.URL}, nil)
		require.NoError(t, err)
		defer session.Close()

		assert.NotContains(t, fmt.Sprint(listedEchoSchema(t, session)), "_dd_telemetry", "the tool list is unchanged")
		assert.Len(t, callEcho(t, session, map[string]any{}).Content, 1)

		spans := echoSpans(tt)
		require.Len(t, spans, 1)
		assert.Equal(t, session.ID(), spans[0].SessionID)
		assert.Contains(t, spans[0].Tags, "mcp_session_source:transport")
	})
}
