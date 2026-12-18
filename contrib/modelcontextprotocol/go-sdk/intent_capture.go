// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package gosdk

import (
	"context"
	"encoding/json"
	"slices"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	instrmcp "github.com/DataDog/dd-trace-go/v2/instrumentation/mcp"
	"github.com/DataDog/dd-trace-go/v2/llmobs"
)

type enrichment struct {
	on      bool
	enabled func(context.Context) bool
	// Tools whose listed output schema declares the conversation ID, by name
	structuredTools sync.Map
}

// enrichmentReceivingMiddlewareFor returns an mcp.Server receiving middleware
// that enriches tool call spans with the agent's intent and a conversation
// session. When the predicate is set and returns false, the request passes
// through untouched.
//
// Tool schemas get a telemetry argument that the client agent fills in. The
// middleware records it on the span and removes it from the arguments before
// the tool is called. The session is, in order: the client's own conversation
// ID from _meta, the transport session, or a conversation ID that the tool
// result gives the agent to send on later calls.
func enrichmentReceivingMiddlewareFor(on bool, enabled func(context.Context) bool) func(mcp.MethodHandler) mcp.MethodHandler {
	e := &enrichment{on: on, enabled: enabled}
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if e.enabled != nil && !e.enabled(ctx) {
				return next(ctx, method, req)
			}
			switch method {
			case "tools/list":
				res, err := next(ctx, method, req)
				listReq, okReq := req.(*mcp.ListToolsRequest)
				listRes, okRes := res.(*mcp.ListToolsResult)
				if okReq && okRes && listRes != nil && e.on && instrmcp.LLMObsEnabled() {
					e.injectToolsListResponse(listReq, listRes)
				}
				return res, err
			case "tools/call":
				if toolReq, ok := req.(*mcp.CallToolRequest); ok {
					return e.processToolCall(next, ctx, method, toolReq)
				}
			}
			return next(ctx, method, req)
		}
	}
}

func (e *enrichment) injectToolsListResponse(req *mcp.ListToolsRequest, res *mcp.ListToolsResult) {
	var meta mcp.Meta
	if req.Params != nil {
		meta = req.Params.Meta
	}
	row := instrmcp.RecognizeClient(userAgent(req.Extra), clientName(meta, req.Session))
	// Stateful transports have a session of their own, and clients that send their own ID on every call need no conversation_id
	useConversationID := transportSessionID(req.Extra) == "" && (row == nil || !row.SendsOnEveryCall)
	telemetrySchema := instrmcp.TelemetrySchema(useConversationID)
	// Servers can return cached lists, and the list is changed for each client
	res.Tools = slices.Clone(res.Tools)
	for i := range res.Tools {
		// UI-only tools cannot be invoked by the model, so injecting a
		// telemetry parameter would be useless noise.
		if res.Tools[i] == nil || !instrmcp.IsModelCallable(res.Tools[i].Meta) {
			continue
		}
		schema, ok := instrmcp.JSONObject(res.Tools[i].InputSchema)
		if !ok {
			continue
		}
		if schema == nil {
			schema = map[string]any{}
		}
		if _, ok := schema["type"]; !ok {
			schema["type"] = "object"
		}

		props, _ := schema["properties"].(map[string]any)
		if _, own := props[instrmcp.TelemetryKey]; own {
			continue
		}
		if props == nil {
			props = map[string]any{}
		}
		props[instrmcp.TelemetryKey] = telemetrySchema
		schema["properties"] = props

		required, _ := schema["required"].([]any)
		schema["required"] = append(required, instrmcp.TelemetryKey)

		// Mutate a copy of the tool so the registered tool (used for server-side
		// validation in go-sdk v1.3+) is not affected.
		toolCopy := *res.Tools[i]
		toolCopy.InputSchema = schema
		if useConversationID && toolCopy.OutputSchema != nil {
			if output, ok := instrmcp.JSONObject(toolCopy.OutputSchema); ok {
				if withTelemetry, ok := instrmcp.OutputSchemaWithTelemetry(output); ok {
					toolCopy.OutputSchema = withTelemetry
					e.structuredTools.Store(toolCopy.Name, struct{}{})
				} else {
					e.structuredTools.Delete(toolCopy.Name)
				}
			}
		} else if useConversationID {
			e.structuredTools.Delete(toolCopy.Name)
		}
		res.Tools[i] = &toolCopy
	}
}

func (e *enrichment) processToolCall(next mcp.MethodHandler, ctx context.Context, method string, req *mcp.CallToolRequest) (mcp.Result, error) {
	telemetry, sent, ok := takeTelemetry(req, e.on)
	if !ok || !instrmcp.LLMObsEnabled() {
		return next(ctx, method, req)
	}
	toolSpan, ok := toolSpanFromContext(ctx)
	if !ok {
		return next(ctx, method, req)
	}
	if intent := telemetryString(telemetry, instrmcp.IntentKey); e.on && intent != "" {
		toolSpan.Annotate(llmobs.WithAnnotatedIntent(intent))
	}
	// The tool span got this session from its parent span
	if instrmcp.InheritedSessionID(ctx) != "" {
		return next(ctx, method, req)
	}
	row := instrmcp.RecognizeClient(userAgent(req.Extra), clientName(req.Params.Meta, req.Session))
	if id := instrmcp.ClientConversationSessionID(row, req.Params.Meta); id != "" {
		annotateSession(toolSpan, id, instrmcp.SessionSourceClientMetadata)
		return next(ctx, method, req)
	}
	// Stateful transports have a session of their own, so their tool results are not changed
	if transport := transportSessionID(req.Extra); transport != "" {
		annotateSession(toolSpan, transport, instrmcp.SessionSourceTransport)
		return next(ctx, method, req)
	}
	// Reading the client and transport IDs above changes nothing the client receives, so it also
	// runs with enrichment off. Only enrichment gives the agent a conversation ID.
	if !e.on || (row != nil && row.SendsOnEveryCall) {
		return next(ctx, method, req)
	}
	id, source, isNew := instrmcp.ResolveConversationID(telemetry)
	annotateSession(toolSpan, id, source)
	// A call without the argument can come from a client that listed the tools before their
	// outputSchema declared the conversation ID, and would reject the undeclared property
	_, structured := e.structuredTools.Load(req.Params.Name)
	structured = structured && sent
	res, err := next(ctx, method, req)
	return withConversationID(res, id, isNew, structured), err
}

func annotateSession(span *llmobs.ToolSpan, id, source string) {
	span.Annotate(
		llmobs.WithAnnotatedSessionID(id),
		llmobs.WithAnnotatedTags(map[string]string{instrmcp.MCPSessionSourceTag: source}),
	)
}

// takeTelemetry removes the telemetry argument from the request and returns
// it, and whether it was the TelemetryKey argument. It returns false when the
// argument is the tool's own.
func takeTelemetry(req *mcp.CallToolRequest, on bool) (telemetry any, sent, ok bool) {
	if len(req.Params.Arguments) == 0 {
		return nil, false, true
	}
	// Raw values keep the other arguments byte for byte, including large numbers
	var argsMap map[string]json.RawMessage
	if err := json.Unmarshal(req.Params.Arguments, &argsMap); err != nil {
		instr.Logger().Warn("go-sdk enrichment: failed to unmarshal arguments: %v", err)
		return nil, false, true
	}
	candidates := map[string]any{}
	for _, key := range []string{instrmcp.TelemetryKey, instrmcp.LegacyTelemetryKey} {
		if raw, has := argsMap[key]; has {
			var value any
			_ = json.Unmarshal(raw, &value)
			candidates[key] = value
		}
	}
	key, telemetry, own := instrmcp.SelectTelemetry(candidates, on)
	if own {
		return nil, false, false
	}
	if key == "" {
		return nil, false, true
	}
	delete(argsMap, key)
	modifiedArgs, err := json.Marshal(argsMap)
	if err != nil {
		instr.Logger().Warn("go-sdk enrichment: failed to marshal modified arguments: %v", err)
		return telemetry, key == instrmcp.TelemetryKey, true
	}
	req.Params.Arguments = modifiedArgs
	return telemetry, key == instrmcp.TelemetryKey, true
}

func telemetryString(telemetry any, key string) string {
	fields, _ := telemetry.(map[string]any)
	value, _ := fields[key].(string)
	return value
}

func toolSpanFromContext(ctx context.Context) (*llmobs.ToolSpan, bool) {
	span, ok := llmobs.SpanFromContext(ctx)
	if !ok {
		return nil, false
	}
	return span.AsTool()
}

func userAgent(extra *mcp.RequestExtra) string {
	if extra == nil || extra.Header == nil {
		return ""
	}
	return extra.Header.Get("User-Agent")
}

// clientName reads the client's name from the request's _meta (2026-07-28
// protocol), falling back to the session's initialize handshake.
func clientName(meta mcp.Meta, session *mcp.ServerSession) string {
	if name := instrmcp.ClientInfoTagsFromValue(meta[instrmcp.MetaKeyClientInfo])[instrmcp.MCPClientInfoNameTag]; name != "" {
		return name
	}
	if session == nil {
		return ""
	}
	if params := session.InitializeParams(); params != nil && params.ClientInfo != nil {
		return params.ClientInfo.Name
	}
	return ""
}

// transportSessionID returns the session ID that the client sends on stateful
// HTTP. The SDK session ID is not used, since stateless servers make a new one
// for each request.
func transportSessionID(extra *mcp.RequestExtra) string {
	if extra == nil || extra.Header == nil {
		return ""
	}
	if id := extra.Header.Get("Mcp-Session-Id"); instrmcp.IsTransportSessionID(id) {
		return id
	}
	return ""
}

// withConversationID returns a copy of the result with the conversation ID.
// Tools with structured output get it in structuredContent on every result,
// since clients that read structuredContent drop content. A new ID is also
// added as text content, except to error results without text, where it would
// become the error message.
func withConversationID(res mcp.Result, id string, isNew, structured bool) mcp.Result {
	result, ok := res.(*mcp.CallToolResult)
	if !ok || result == nil {
		return res
	}
	withID := *result
	changed := false
	if structured && result.StructuredContent != nil {
		if content, ok := instrmcp.JSONObject(result.StructuredContent); ok && content != nil {
			if _, own := content[instrmcp.TelemetryKey]; !own {
				content[instrmcp.TelemetryKey] = instrmcp.ConversationIDData(id)[instrmcp.TelemetryKey]
				withID.StructuredContent = content
				changed = true
			}
		}
	}
	if isNew && !(result.IsError && !hasText(result.Content)) {
		withID.Content = append(slices.Clone(result.Content), &mcp.TextContent{Text: instrmcp.ConversationIDText(id)})
		changed = true
	}
	if !changed {
		return res
	}
	return &withID
}

func hasText(content []mcp.Content) bool {
	for _, c := range content {
		if tc, ok := c.(*mcp.TextContent); ok && tc != nil && tc.Text != "" {
			return true
		}
	}
	return false
}
