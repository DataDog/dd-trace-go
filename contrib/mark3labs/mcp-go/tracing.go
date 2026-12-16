// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package mcpgo // import "github.com/DataDog/dd-trace-go/contrib/mark3labs/mcp-go/v2"

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/DataDog/dd-trace-go/v2/instrumentation"
	instrmcp "github.com/DataDog/dd-trace-go/v2/instrumentation/mcp"
	"github.com/DataDog/dd-trace-go/v2/llmobs"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

type hooks struct {
	spanCache *sync.Map
}

// appendTracingHooks appends Datadog tracing hooks to an existing server.Hooks object.
func appendTracingHooks(hooks *server.Hooks) {
	tracingHooks := newHooks()
	hooks.AddBeforeInitialize(tracingHooks.onBeforeInitialize)
	hooks.AddAfterInitialize(tracingHooks.onAfterInitialize)
	hooks.AddOnError(tracingHooks.onError)
}

// redactToolOutputKey is the context key set by redactToolOutputMiddleware
// to flag the request's tool output as needing redaction in the LLMObs span.
type redactToolOutputKey struct{}

// redactToolOutputMiddleware is registered when TracingConfig.RedactToolOutput
// is true; it tags the request context so toolHandlerMiddleware redacts the
// tool output it later annotates onto the LLMObs span.
var redactToolOutputMiddleware = func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return next(context.WithValue(ctx, redactToolOutputKey{}, struct{}{}), request)
	}
}

var toolHandlerMiddleware = func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		startOpts := []llmobs.StartSpanOption{
			llmobs.WithIntegration(string(instrumentation.PackageMark3LabsMCPGo)),
		}
		conv, hasConversation := ctx.Value(conversationCtxKey{}).(conversation)
		if hasConversation {
			startOpts = append(startOpts, llmobs.WithSessionID(conv.id))
		} else if session := server.ClientSessionFromContext(ctx); session != nil && instrmcp.IsTransportSessionID(session.SessionID()) && instrmcp.InheritedSessionID(ctx) == "" {
			startOpts = append(startOpts, llmobs.WithSessionID(session.SessionID()))
		}
		toolSpan, ctx := llmobs.StartToolSpan(ctx, request.Params.Name, startOpts...)
		annotateTags(toolSpan, toolCallClientInfoTags(ctx, request))
		if intent, ok := IntentFromContext(ctx); ok {
			toolSpan.Annotate(llmobs.WithAnnotatedIntent(intent))
		}
		if hasConversation {
			toolSpan.Annotate(llmobs.WithAnnotatedTags(map[string]string{instrmcp.MCPSessionSourceTag: conv.source}))
		}

		var result, recorded *mcp.CallToolResult
		var err error

		defer func() {
			inputJSON, marshalErr := json.Marshal(request)
			if marshalErr != nil {
				instr.Logger().Warn("mcp-go: failed to marshal tool request: %v", marshalErr)
			}
			_, redact := ctx.Value(redactToolOutputKey{}).(struct{})
			var outputText string
			if recorded == nil {
				recorded = result
			}
			if recorded != nil {
				if redact {
					outputText = "[REDACTED]"
				} else {
					resultJSON, marshalErr := json.Marshal(recorded)
					if marshalErr != nil {
						instr.Logger().Warn("mcp-go: failed to marshal tool result: %v", marshalErr)
					}
					outputText = string(resultJSON)
				}
			}

			toolSpan.Annotate(llmobs.WithAnnotatedTags(map[string]string{
				instrmcp.MCPToolTag:     request.Params.Name,
				instrmcp.MCPToolKindTag: "server",
				instrmcp.MCPMethodTag:   request.Method,
			}))
			tagWithSessionID(ctx, toolSpan)
			toolSpan.AnnotateTextIO(string(inputJSON), outputText)

			// There are two ways a tool can express an error:
			// 1. It can return a Go error.
			// 2. It can return IsError: true as part of the tool result.
			if err != nil {
				toolSpan.Finish(llmobs.WithError(err))
			} else if result != nil && result.IsError {
				toolSpan.Finish(llmobs.WithError(toolResultError(result, redact)))
			} else {
				toolSpan.Finish()
			}
		}()

		result, err = next(ctx, request)
		if hasConversation {
			recorded = withConversationID(result, conv.id, conv.isNew, conv.structured)
			if conv.taken != nil && conv.structured {
				// mcp-go validates structuredContent against the registered output schema after the middleware,
				// so afterCallTool adds it. The span records what the agent receives.
				conv.taken.id, conv.taken.structured = conv.id, true
				if result != nil {
					// afterCallTool changes the result in place, and handlers can return a shared result
					resultCopy := *result
					result = withConversationID(&resultCopy, conv.id, conv.isNew, false)
				}
			} else {
				result = recorded
			}
		}

		return result, err
	}
}

// toolResultError uses the result's first text content as the error message,
// unless the tool output is redacted.
func toolResultError(result *mcp.CallToolResult, redact bool) error {
	if !redact {
		for _, c := range result.Content {
			switch tc := c.(type) {
			case mcp.TextContent:
				if tc.Text != "" {
					return errors.New(tc.Text)
				}
			case *mcp.TextContent:
				if tc != nil && tc.Text != "" {
					return errors.New(tc.Text)
				}
			}
		}
	}
	return errors.New("tool resulted in an error")
}

func newHooks() *hooks {
	return &hooks{
		spanCache: &sync.Map{},
	}
}

// spanCacheKey returns id as a key for hooks.spanCache. JSON-RPC 2.0 allows
// only a string or a number as a request ID. mcp-go does not validate the ID,
// so a client can send an object or an array. These values are not comparable
// and cause sync.Map to panic. For them, spanCacheKey returns false.
// mcp-go's RequestId.UnmarshalJSON stores integral numbers as int64, and the
// hooks receive the ID as any. Accept int64 and int so a numeric ID stays
// traceable even if mcp-go starts passing RequestId.Value() into the hooks.
func spanCacheKey(id any) (any, bool) {
	switch id.(type) {
	case string, float64, int64, int:
		return id, true
	default:
		return nil, false
	}
}

func (h *hooks) onBeforeInitialize(ctx context.Context, id any, request *mcp.InitializeRequest) {
	key, ok := spanCacheKey(id)
	if !ok {
		// The client controls the ID value, so log only its type. The logger
		// aggregates errors, so a client cannot fill the logs.
		instr.Logger().Error("mcp-go: skipping initialize span: unsupported JSON-RPC request ID type %T", id)
		return
	}
	taskSpan, _ := llmobs.StartTaskSpan(ctx, "mcp.initialize", llmobs.WithIntegration(string(instrumentation.PackageMark3LabsMCPGo)))

	clientName := request.Params.ClientInfo.Name
	clientVersion := request.Params.ClientInfo.Version
	taskSpan.Annotate(llmobs.WithAnnotatedTags(map[string]string{
		instrmcp.MCPClientNameTag:    clientName,
		instrmcp.MCPClientVersionTag: clientName + "_" + clientVersion,
		instrmcp.MCPMethodTag:        request.Method,
	}))
	annotateTags(taskSpan, instrmcp.ClientInfoTagsFromValue(request.Params.ClientInfo))

	h.spanCache.Store(key, taskSpan)
	tagWithSessionID(ctx, taskSpan)
}

func (h *hooks) onAfterInitialize(ctx context.Context, id any, request *mcp.InitializeRequest, result *mcp.InitializeResult) {
	finishSpanWithIO(h, id, request, result)
}

func (h *hooks) onError(ctx context.Context, id any, method mcp.MCPMethod, message any, err error) {
	if method != mcp.MethodInitialize {
		return
	}
	key, ok := spanCacheKey(id)
	if !ok {
		return
	}
	value, ok := h.spanCache.LoadAndDelete(key)
	if !ok {
		return
	}

	span, ok := value.(*llmobs.TaskSpan)
	if !ok {
		return
	}

	defer span.Finish(llmobs.WithError(err))

	inputJSON, marshalErr := json.Marshal(message)
	if marshalErr != nil {
		instr.Logger().Warn("mcp-go: failed to marshal error message: %v", marshalErr)
	}
	span.AnnotateTextIO(string(inputJSON), err.Error())

}

// toolCallClientInfoTags reads the client's identity from the request's _meta
// (2026-07-28 protocol), falling back to the session's initialize handshake.
func toolCallClientInfoTags(ctx context.Context, request mcp.CallToolRequest) map[string]string {
	return clientInfoTags(ctx, request.Params.Meta)
}

func clientInfoTags(ctx context.Context, meta *mcp.Meta) map[string]string {
	if meta != nil {
		if tags := instrmcp.ClientInfoTagsFromValue(meta.AdditionalFields[instrmcp.MetaKeyClientInfo]); len(tags) > 0 {
			return tags
		}
	}
	if session, ok := server.ClientSessionFromContext(ctx).(server.SessionWithClientInfo); ok {
		return instrmcp.ClientInfoTagsFromValue(session.GetClientInfo())
	}
	return nil
}

func annotateTags(span llmobs.Span, tags map[string]string) {
	if len(tags) > 0 {
		span.Annotate(llmobs.WithAnnotatedTags(tags))
	}
}

func tagWithSessionID(ctx context.Context, span llmobs.Span) {
	session := server.ClientSessionFromContext(ctx)
	if session != nil && session.SessionID() != "" {
		span.Annotate(llmobs.WithAnnotatedTags(map[string]string{instrmcp.MCPSessionIDTag: session.SessionID()}))
	}
}

func finishSpanWithIO[Req any, Res any](h *hooks, id any, request Req, result Res) {
	key, ok := spanCacheKey(id)
	if !ok {
		return
	}
	value, ok := h.spanCache.LoadAndDelete(key)
	if !ok {
		return
	}
	span, ok := value.(*llmobs.TaskSpan)
	if !ok {
		return
	}

	defer span.Finish()

	inputJSON, marshalErr := json.Marshal(request)
	if marshalErr != nil {
		instr.Logger().Warn("mcp-go: failed to marshal request: %v", marshalErr)
	}
	resultJSON, marshalErr := json.Marshal(result)
	if marshalErr != nil {
		instr.Logger().Warn("mcp-go: failed to marshal result: %v", marshalErr)
	}

	span.AnnotateTextIO(string(inputJSON), string(resultJSON))
}
