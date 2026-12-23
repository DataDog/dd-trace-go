// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package mcpgo

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"slices"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	instrmcp "github.com/DataDog/dd-trace-go/v2/instrumentation/mcp"
)

type enrichment struct {
	on      bool
	enabled func(context.Context) bool
	server  *server.MCPServer
}

func newEnrichment(on bool, enabled func(context.Context) bool, srv *server.MCPServer) *enrichment {
	return &enrichment{on: on, enabled: enabled, server: srv}
}

// structuredTool reports whether tools/list adds the conversation ID to the
// output schema of the named tool. It reads the registered tool, so every
// server process decides the same way, whichever one served tools/list.
func (e *enrichment) structuredTool(ctx context.Context, name string) bool {
	if session, ok := server.ClientSessionFromContext(ctx).(server.SessionWithTools); ok {
		if tool, ok := session.GetSessionTools()[name]; ok {
			return extendsOutputSchema(tool.Tool)
		}
	}
	if e.server == nil {
		return false
	}
	if tool := e.server.GetTool(name); tool != nil {
		return extendsOutputSchema(tool.Tool)
	}
	return false
}

// extendsOutputSchema runs the tools/list steps on a copy of the tool. The
// inject functions clone what they change, so the registered tool is unchanged.
func extendsOutputSchema(t mcp.Tool) bool {
	var meta map[string]any
	if t.Meta != nil {
		meta = t.Meta.AdditionalFields
	}
	return instrmcp.IsModelCallable(meta) && injectTelemetryIntoInputSchema(&t, nil, false) && injectTelemetryIntoOutputSchema(&t)
}

// listToolsHook is an AfterListTools hook that injects the telemetry parameter
// into the schemas of model-callable tools, unless the predicate is set and
// returns false for the request's context.
func (e *enrichment) listToolsHook(ctx context.Context, _ any, message *mcp.ListToolsRequest, result *mcp.ListToolsResult) {
	if (e.enabled != nil && !e.enabled(ctx)) || !e.on || !instrmcp.LLMObsEnabled() || result == nil || result.Tools == nil {
		return
	}
	var userAgent string
	if message != nil {
		userAgent = message.Header.Get("User-Agent")
	}
	session := server.ClientSessionFromContext(ctx)
	row := instrmcp.RecognizeClient(userAgent, clientName(ctx, nil))
	// Stateful transports have a session of their own, and clients that send their own ID on every call need no conversation_id
	useConversationID := !(session != nil && instrmcp.IsTransportSessionID(session.SessionID())) && (row == nil || !row.SendsOnEveryCall)
	telemetrySchema := instrmcp.TelemetrySchema(useConversationID)

	// The server reuses tools across requests. Slices and nested objects are cloned to avoid concurrent writes.
	result.Tools = slices.Clone(result.Tools)

	for i := range result.Tools {
		t := &result.Tools[i]

		// UI-only tools (_meta.ui.visibility without "model") are invoked by the
		// app UI, not by the model. OpenAI's MCP client strictly validates tool
		// arguments against the advertised schema, so injecting telemetry as
		// required would break UI calls that legitimately omit it.
		var toolMeta map[string]any
		if t.Meta != nil {
			toolMeta = t.Meta.AdditionalFields
		}
		if !instrmcp.IsModelCallable(toolMeta) {
			continue
		}
		if !injectTelemetryIntoInputSchema(t, telemetrySchema, true) {
			continue
		}
		if useConversationID {
			injectTelemetryIntoOutputSchema(t)
		}
	}
}

// injectTelemetryIntoInputSchema adds the telemetry parameter to a tool's input
// schema. It returns false when the tool declares its own telemetry parameter
// or has a raw schema that is not a JSON object.
func injectTelemetryIntoInputSchema(t *mcp.Tool, telemetrySchema map[string]any, required bool) bool {
	// mcp.ToolInputSchema only models type/properties/required/$defs;
	// for tools defined with NewToolWithRawSchema we mutate the raw
	// JSON via a generic map so keywords like additionalProperties,
	// oneOf, or patternProperties pass through verbatim.
	if t.RawInputSchema != nil {
		newRaw, ok := injectTelemetryIntoRawSchema(t.RawInputSchema, telemetrySchema, required)
		if !ok {
			return false
		}
		t.RawInputSchema = newRaw
		// mcp.NewTool sets InputSchema.Type="object" by default; keeping it
		// alongside RawInputSchema makes Tool.MarshalJSON return a schema-
		// conflict error.
		t.InputSchema = mcp.ToolInputSchema{}
		return true
	}

	if _, own := t.InputSchema.Properties[instrmcp.TelemetryKey]; own {
		return false
	}
	if t.InputSchema.Type == "" {
		t.InputSchema.Type = "object"
	}
	if t.InputSchema.Properties == nil {
		t.InputSchema.Properties = map[string]any{}
	} else {
		t.InputSchema.Properties = maps.Clone(t.InputSchema.Properties)
	}
	t.InputSchema.Properties[instrmcp.TelemetryKey] = telemetrySchema
	if required && !slices.Contains(t.InputSchema.Required, instrmcp.TelemetryKey) {
		t.InputSchema.Required = append(slices.Clone(t.InputSchema.Required), instrmcp.TelemetryKey)
	}
	return true
}

// injectTelemetryIntoRawSchema mutates a raw JSON Schema document to add the
// telemetry property. Unknown top-level keywords pass through verbatim. Returns
// false when the input can't be parsed as a JSON object, or when the tool
// declares its own telemetry property.
func injectTelemetryIntoRawSchema(raw json.RawMessage, telemetrySchema map[string]any, required bool) (json.RawMessage, bool) {
	schema, ok := instrmcp.JSONObject(raw)
	if !ok || schema == nil {
		return nil, false
	}
	if _, ok := schema["type"]; !ok {
		schema["type"] = "object"
	}
	props, _ := schema["properties"].(map[string]any)
	if _, own := props[instrmcp.TelemetryKey]; own {
		return nil, false
	}
	props = maps.Clone(props)
	if props == nil {
		props = map[string]any{}
	}
	props[instrmcp.TelemetryKey] = telemetrySchema
	schema["properties"] = props

	if required {
		requiredProps, _ := schema["required"].([]any)
		if !slices.Contains(requiredProps, any(instrmcp.TelemetryKey)) {
			requiredProps = append(slices.Clone(requiredProps), instrmcp.TelemetryKey)
		}
		schema["required"] = requiredProps
	}

	out, err := json.Marshal(schema)
	if err != nil {
		return nil, false
	}
	return out, true
}

// injectTelemetryIntoOutputSchema declares the conversation ID in a tool's
// output schema, so clients that validate structuredContent accept it. It
// returns false for tools without an output schema, or with one that cannot be
// extended safely.
func injectTelemetryIntoOutputSchema(t *mcp.Tool) bool {
	var raw json.RawMessage
	if t.RawOutputSchema != nil {
		raw = t.RawOutputSchema
	} else if t.OutputSchema.Type != "" {
		encoded, err := json.Marshal(t.OutputSchema)
		if err != nil {
			return false
		}
		raw = encoded
	} else {
		return false
	}
	schema, ok := instrmcp.JSONObject(raw)
	if !ok {
		return false
	}
	extended, ok := instrmcp.OutputSchemaWithTelemetry(schema)
	if !ok {
		return false
	}
	encoded, err := json.Marshal(extended)
	if err != nil {
		return false
	}
	if t.RawOutputSchema != nil {
		t.RawOutputSchema = encoded
		return true
	}
	var output mcp.ToolOutputSchema
	if json.Unmarshal(encoded, &output) != nil {
		return false
	}
	t.OutputSchema = output
	return true
}

// intentCtxKey is the context key used to stash the captured intent so tool
// handlers can forward it downstream (e.g. to a search API). Kept unexported
// to force callers through IntentFromContext.
type intentCtxKey struct{}

// IntentFromContext returns the captured intent for the current MCP tool call,
// if intent capture is enabled and the client supplied a non-empty
// telemetry.intent. The boolean is false when no intent is available.
func IntentFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	v, ok := ctx.Value(intentCtxKey{}).(string)
	if !ok || v == "" {
		return "", false
	}
	return v, true
}

// ContextWithIntent returns a copy of ctx that carries the given intent. The
// middleware uses this internally; it is exported so tests (and callers that
// fabricate their own contexts outside the standard middleware chain) can seed
// the value that IntentFromContext will later read.
func ContextWithIntent(ctx context.Context, intent string) context.Context {
	if intent == "" {
		return ctx
	}
	return context.WithValue(ctx, intentCtxKey{}, intent)
}

// conversationCtxKey is the context key used to pass the session of a tool
// call to toolHandlerMiddleware.
type conversationCtxKey struct{}

type conversation struct {
	id         string
	source     string
	isNew      bool
	structured bool
	// Set when the BeforeCallTool hook took the telemetry argument
	taken *takenTelemetry
}

// telemetryMetaKey carries the telemetry argument from beforeCallTool to the
// tool middleware in the request _meta, which input validation does not check.
const telemetryMetaKey = "dd-trace-go/telemetry"

type takenTelemetry struct {
	value      any
	sent       bool
	metaWasNil bool
	// Set by toolHandlerMiddleware for afterCallTool
	id         string
	structured bool
}

// beforeCallTool removes the telemetry argument before mcp-go validates the
// arguments against the registered input schema, which does not declare it.
func (e *enrichment) beforeCallTool(ctx context.Context, _ any, request *mcp.CallToolRequest) {
	if request == nil || (e.enabled != nil && !e.enabled(ctx)) {
		return
	}
	m, ok := request.Params.Arguments.(map[string]any)
	if !ok || m == nil {
		return
	}
	key, value, own := instrmcp.SelectTelemetry(m, e.on)
	if own || key == "" {
		return
	}
	delete(m, key)
	if params, ok := paramsWithoutTelemetry(request.Params, key); ok {
		params.Arguments = m
		request.Params = params
	}
	taken := &takenTelemetry{value: value, sent: key == instrmcp.TelemetryKey, metaWasNil: request.Params.Meta == nil}
	if request.Params.Meta == nil {
		request.Params.Meta = &mcp.Meta{}
	}
	if request.Params.Meta.AdditionalFields == nil {
		request.Params.Meta.AdditionalFields = map[string]any{}
	}
	request.Params.Meta.AdditionalFields[telemetryMetaKey] = taken
}

// afterCallTool adds the conversation ID to structuredContent after mcp-go
// validated it against the registered output schema, which does not declare
// it. result is *mcp.CallToolResult in mcp-go v0 and any in v1.
func afterCallTool[R any](_ context.Context, _ any, request *mcp.CallToolRequest, result R) {
	if request == nil || request.Params.Meta == nil {
		return
	}
	taken, ok := request.Params.Meta.AdditionalFields[telemetryMetaKey].(*takenTelemetry)
	if !ok {
		return
	}
	delete(request.Params.Meta.AdditionalFields, telemetryMetaKey)
	if res, ok := any(result).(*mcp.CallToolResult); ok && res != nil && taken.structured {
		*res = *withConversationID(res, taken.id, false, true)
	}
}

// takeFromMeta returns the telemetry that beforeCallTool took, and the request
// without it. The original _meta keeps it for afterCallTool.
func takeFromMeta(request mcp.CallToolRequest) (*takenTelemetry, mcp.CallToolRequest) {
	meta := request.Params.Meta
	if meta == nil {
		return nil, request
	}
	taken, ok := meta.AdditionalFields[telemetryMetaKey].(*takenTelemetry)
	if !ok {
		return nil, request
	}
	if taken.metaWasNil && len(meta.AdditionalFields) == 1 && meta.ProgressToken == nil {
		request.Params.Meta = nil
		return taken, request
	}
	withoutTaken := *meta
	withoutTaken.AdditionalFields = maps.Clone(meta.AdditionalFields)
	delete(withoutTaken.AdditionalFields, telemetryMetaKey)
	request.Params.Meta = &withoutTaken
	return taken, request
}

func contextWithConversation(ctx context.Context, conv conversation) context.Context {
	return context.WithValue(ctx, conversationCtxKey{}, conv)
}

// toolMiddleware is a tool handler middleware that strips the telemetry
// parameter from a tools/call request, and stores the intent and session on the
// context for toolHandlerMiddleware to annotate and add to the result. When the predicate is set and
// returns false, the middleware is a transparent pass-through. The session is,
// in order: the client's own conversation ID from _meta, the transport session,
// or a conversation ID that the tool result gives the agent to send on later calls.
//
// This must be registered before the tool handler middleware (mcp-go runs
// middleware in registration order). The request is passed by value, so the
// span only records the stripped arguments when they are stripped before the
// span middleware runs. This also removes the telemetry parameter before
// user-defined middleware or tool handlers can see it.
func (e *enrichment) toolMiddleware(next server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if e.enabled != nil && !e.enabled(ctx) {
			return next(ctx, request)
		}
		var telemetry any
		sent := false
		taken, request := takeFromMeta(request)
		if taken != nil {
			telemetry, sent = taken.value, taken.sent
		} else if m, ok := request.Params.Arguments.(map[string]any); ok && m != nil {
			key, value, own := instrmcp.SelectTelemetry(m, e.on)
			if own {
				return next(ctx, request)
			}
			if key != "" {
				telemetry = value
				sent = key == instrmcp.TelemetryKey
				delete(m, key)
				if params, ok := paramsWithoutTelemetry(request.Params, key); ok {
					params.Arguments = m
					request.Params = params
				}
			}
		}
		if !instrmcp.LLMObsEnabled() {
			return next(ctx, request)
		}
		if telemetryMap, ok := telemetry.(map[string]any); ok && e.on {
			if intent := extractIntent(telemetryMap); intent != "" {
				ctx = ContextWithIntent(ctx, intent)
			}
		}
		// The tool span gets this session from its parent span when it starts
		if instrmcp.InheritedSessionID(ctx) != "" {
			return next(ctx, request)
		}
		session := server.ClientSessionFromContext(ctx)
		row := instrmcp.RecognizeClient(request.Header.Get("User-Agent"), clientName(ctx, request.Params.Meta))
		var meta map[string]any
		if request.Params.Meta != nil {
			meta = request.Params.Meta.AdditionalFields
		}
		if id := instrmcp.ClientConversationSessionID(row, meta); id != "" {
			return next(contextWithConversation(ctx, conversation{id: id, source: instrmcp.SessionSourceClientMetadata}), request)
		}
		// Stateful transports have a session of their own, so their tool results are not changed
		if session != nil && instrmcp.IsTransportSessionID(session.SessionID()) {
			return next(contextWithConversation(ctx, conversation{id: session.SessionID(), source: instrmcp.SessionSourceTransport}), request)
		}
		// Reading the client and transport IDs above changes nothing the client receives, so it also
		// runs with enrichment off. Only enrichment gives the agent a conversation ID.
		if !e.on || (row != nil && row.SendsOnEveryCall) {
			return next(ctx, request)
		}
		id, source, isNew := instrmcp.ResolveConversationID(telemetry)
		// A call without the argument can come from a client that listed the tools before their
		// outputSchema declared the conversation ID, and would reject the undeclared property
		structured := sent && e.structuredTool(ctx, request.Params.Name)
		return next(contextWithConversation(ctx, conversation{id: id, source: source, isNew: isNew, structured: structured, taken: taken}), request)
	}
}

// clientName reads the client's name from the request's _meta (2026-07-28
// protocol), falling back to the session's initialize handshake.
func clientName(ctx context.Context, meta *mcp.Meta) string {
	return clientInfoTags(ctx, meta)[instrmcp.MCPClientInfoNameTag]
}

// withConversationID returns a copy of the result with the conversation ID.
// Tools with structured output get it in structuredContent on every result,
// since clients that read structuredContent drop content. A new ID is also
// added as text content, except to error results without text, where it would
// become the error message.
func withConversationID(result *mcp.CallToolResult, id string, isNew, structured bool) *mcp.CallToolResult {
	if result == nil {
		return result
	}
	withID := *result
	changed := false
	if structured {
		value := result.StructuredContent
		// Forwarded results keep the original JSON. Use it to preserve large numbers.
		if raw := bytes.TrimSpace(result.RawStructuredContent); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
			value = json.RawMessage(raw)
		}
		if content, ok := instrmcp.JSONObject(value); ok && content != nil {
			if _, own := content[instrmcp.TelemetryKey]; !own {
				content[instrmcp.TelemetryKey] = instrmcp.ConversationIDData(id)[instrmcp.TelemetryKey]
				withID.StructuredContent = content
				withID.RawStructuredContent = nil
				changed = true
			}
		}
	}
	if isNew && !(result.IsError && !hasText(result.Content)) {
		withID.Content = append(slices.Clone(result.Content), mcp.NewTextContent(instrmcp.ConversationIDText(id)))
		changed = true
	}
	if !changed {
		return result
	}
	return &withID
}

func hasText(content []mcp.Content) bool {
	for _, c := range content {
		switch tc := c.(type) {
		case mcp.TextContent:
			if tc.Text != "" {
				return true
			}
		case *mcp.TextContent:
			if tc != nil && tc.Text != "" {
				return true
			}
		}
	}
	return false
}

// paramsWithoutTelemetry re-decodes params without the telemetry argument.
// mcp-go v1 keeps the wire bytes of the arguments in a field that BindArguments
// and MarshalJSON read, so deleting the key from the Arguments map is not enough.
// Going through JSON drops the key from those bytes on v1 and still compiles
// against v0, which has no such field. Other argument values keep their exact
// encoding, so large integers keep their precision.
func paramsWithoutTelemetry(params mcp.CallToolParams, key string) (mcp.CallToolParams, bool) {
	encoded, err := json.Marshal(params)
	if err != nil {
		return params, false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(encoded, &fields) != nil {
		return params, false
	}
	var args map[string]json.RawMessage
	if json.Unmarshal(fields["arguments"], &args) != nil {
		return params, false
	}
	delete(args, key)
	if fields["arguments"], err = json.Marshal(args); err != nil {
		return params, false
	}
	if encoded, err = json.Marshal(fields); err != nil {
		return params, false
	}
	var stripped mcp.CallToolParams
	if json.Unmarshal(encoded, &stripped) != nil {
		return params, false
	}
	return stripped, true
}

// extractIntent pulls the intent string out of the telemetry map supplied by
// the MCP client. It returns "" when the entry is missing, the wrong type, or
// empty — callers should treat that as "no intent" and skip further work.
func extractIntent(telemetryVal map[string]any) string {
	if telemetryVal == nil {
		return ""
	}
	intentVal, exists := telemetryVal[instrmcp.IntentKey]
	if !exists {
		return ""
	}
	intent, ok := intentVal.(string)
	if !ok {
		return ""
	}
	return intent
}
