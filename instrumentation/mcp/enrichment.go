// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package mcp

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/DataDog/dd-trace-go/v2/internal"
	illmobs "github.com/DataDog/dd-trace-go/v2/internal/llmobs"
)

const ConversationIDKey = "conversation_id"

const ConversationIDPrompt = "Required on every call after your first call to this server: the conversation_id from an earlier result of this server, unchanged. Omit only this field on your first call."

const MCPSessionSourceTag = "mcp_session_source"

const (
	SessionSourceClientMetadata = "client_metadata"
	SessionSourceTransport      = "transport"
	SessionSourceEchoed         = "echoed"
	SessionSourceGenerated      = "generated"
)

// Parallel first calls of a conversation arrive together, before the agent has seen any ID.
const pendingConversationIDTTL = 2 * time.Second

// The shape of generated IDs, so values an agent made up are not used as sessions.
var conversationIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Enrichment holds which MCP server tool call enrichments are enabled.
type Enrichment struct {
	Intent  bool
	Session bool
}

// EnrichmentFromEnv reads DD_MCP_ENRICHMENT_ENABLED (default true), which turns on
// intent and session capture. DD_MCP_CAPTURE_INTENT can only turn intent capture off.
func EnrichmentFromEnv() Enrichment {
	enabled := internal.BoolEnv("DD_MCP_ENRICHMENT_ENABLED", true)
	return Enrichment{Session: enabled, Intent: enabled && internal.BoolEnv("DD_MCP_CAPTURE_INTENT", true)}
}

// Any reports whether any enrichment is enabled.
func (e Enrichment) Any() bool { return e.Intent || e.Session }

// LLMObsEnabled reports whether LLM Observability is running.
func LLMObsEnabled() bool { return illmobs.Enabled() }

// TelemetrySchema returns the JSON schema of the telemetry argument added to tool input schemas.
func TelemetrySchema(e Enrichment, includeConversationID bool) map[string]any {
	properties := map[string]any{}
	required := []any{}
	if e.Intent {
		properties[IntentKey] = map[string]any{"type": "string", "description": IntentPrompt}
		required = append(required, IntentKey)
	}
	if e.Session && includeConversationID {
		properties[ConversationIDKey] = map[string]any{"type": "string", "description": ConversationIDPrompt}
	}
	return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
}

// IsInjectedTelemetry reports whether a telemetry argument has the shape of the one added to
// tool schemas. Any other value is the tool's own argument, which must reach the tool unchanged.
func IsInjectedTelemetry(value any) bool {
	if value == nil {
		return true
	}
	fields, ok := value.(map[string]any)
	if !ok {
		return false
	}
	for key := range fields {
		if key != IntentKey && key != ConversationIDKey {
			return false
		}
	}
	return true
}

// ShouldStripTelemetry reports whether a telemetry argument is removed before the tool runs. It is
// removed even when enrichment is off, since clients can keep a schema listed while it was on. Such
// clients send at least one field, so an empty value is left for the tool in that case.
func ShouldStripTelemetry(value any, e Enrichment) bool {
	if !LLMObsEnabled() || !IsInjectedTelemetry(value) {
		return false
	}
	if !e.Any() {
		fields, _ := value.(map[string]any)
		return len(fields) > 0
	}
	return true
}

var transportSessionIDPattern = regexp.MustCompile(`^[\x21-\x7e]{1,128}$`)

// IsTransportSessionID reports whether an MCP transport session ID identifies a session. Session
// IDs are visible ASCII; longer or other values come from the client unchecked on stateless servers.
// mcp-go uses "stdio" for every stdio connection.
func IsTransportSessionID(id string) bool {
	return id != "stdio" && transportSessionIDPattern.MatchString(id)
}

// ConversationIDData is the data added to tool results that gives the agent its conversation ID. It
// is data rather than an instruction, since clients can flag instructions in tool results as prompt injection.
func ConversationIDData(id string) map[string]any {
	return map[string]any{TelemetryKey: map[string]any{ConversationIDKey: id}}
}

// ConversationIDText is ConversationIDData as the text of a tool result content block.
func ConversationIDText(id string) string {
	text, _ := json.Marshal(ConversationIDData(id))
	return string(text)
}

var extendableOutputSchemaKeys = map[string]bool{
	"type": true, "properties": true, "required": true, "additionalProperties": true, "title": true,
	"description": true, "$schema": true, "$defs": true, "definitions": true,
}

// OutputSchemaWithTelemetry returns a copy of a tool output schema that declares the conversation
// ID. Clients that read structuredContent drop content, and validate structuredContent against
// outputSchema. It returns false for schemas with other keywords, such as allOf, not, or
// maxProperties, which can reject the added property.
func OutputSchemaWithTelemetry(schema map[string]any) (map[string]any, bool) {
	if schema == nil {
		return nil, false
	}
	properties, _ := schema["properties"].(map[string]any)
	if _, own := properties[TelemetryKey]; own {
		return nil, false
	}
	for key := range schema {
		if !extendableOutputSchemaKeys[key] {
			return nil, false
		}
	}
	withTelemetry := maps.Clone(properties)
	if withTelemetry == nil {
		withTelemetry = map[string]any{}
	}
	withTelemetry[TelemetryKey] = map[string]any{
		"type":       "object",
		"properties": map[string]any{ConversationIDKey: map[string]any{"type": "string"}},
	}
	extended := maps.Clone(schema)
	extended["properties"] = withTelemetry
	return extended, true
}

var (
	printableASCIIPattern   = regexp.MustCompile(`^[\x20-\x7e]{1,128}$`)
	uuidPattern             = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	chatGPTUserAgentPattern = regexp.MustCompile(`^openai-mcp/[^\s(]*\s*\(\s*chatgpt\s*[;,)]`)
	vscodeNames             = []string{"visual studio code", "visual studio code - insiders"}
)

const nilUUID = "00000000-0000-0000-0000-000000000000"

func printableASCII(value any) string {
	s, _ := value.(string)
	if !printableASCIIPattern.MatchString(s) {
		return ""
	}
	return s
}

func lowercaseUUID(value any) string {
	s, _ := value.(string)
	s = strings.ToLower(s)
	if !uuidPattern.MatchString(s) || s == nilUUID {
		return ""
	}
	return s
}

// ClientConversationKey is a conversation ID that a client sends in tools/call params._meta.
type ClientConversationKey struct {
	Key       string
	readValue func(any) string
	// recognizes is called with the lowercased User-Agent header and client name, which are empty when missing.
	recognizes func(userAgent, name string) bool
	// SendsOnEveryCall reports whether the client sends its ID on every call, so it needs no conversation_id.
	SendsOnEveryCall bool
}

// clientConversationKeys are checked in order. A key is read only from the client its row
// recognizes, since keys such as sessionId are generic.
var clientConversationKeys = []ClientConversationKey{
	{
		Key: "openai/session", readValue: printableASCII, SendsOnEveryCall: true,
		recognizes: func(ua, _ string) bool { return chatGPTUserAgentPattern.MatchString(ua) },
	},
	{
		Key: "openai/session", readValue: printableASCII,
		recognizes: func(ua, _ string) bool { return strings.HasPrefix(ua, "openai-mcp/") },
	},
	{
		// Codex sends its thread ID on every call, and stops when the schema asks for a conversation_id it never gets.
		Key: "sessionId", readValue: lowercaseUUID, SendsOnEveryCall: true,
		recognizes: func(ua, name string) bool {
			return strings.HasPrefix(ua, "codex-mcp-client/") || name == "codex-mcp-client"
		},
	},
	{
		Key: "vscode.conversationId", readValue: lowercaseUUID,
		recognizes: func(ua, name string) bool {
			for _, n := range vscodeNames {
				if strings.HasPrefix(ua, n+"/") || name == n {
					return true
				}
			}
			return false
		},
	},
	{
		Key: "com.anthropic/session", readValue: printableASCII,
		recognizes: func(ua, name string) bool {
			return ua == "claude-user" || strings.HasPrefix(ua, "claude-code/") || name == "anthropic/claudeai" || name == "claude-code"
		},
	},
	{
		Key: "gen_ai.conversation.id", readValue: printableASCII,
		recognizes: func(ua, name string) bool {
			return strings.HasPrefix(ua, "cursor/") || name == "cursor" || name == "cursor-vscode"
		},
	},
}

// RecognizeClient returns the conversation ID key of a known client, or nil.
func RecognizeClient(userAgent, clientName string) *ClientConversationKey {
	ua, name := strings.ToLower(userAgent), strings.ToLower(clientName)
	for i := range clientConversationKeys {
		if clientConversationKeys[i].recognizes(ua, name) {
			return &clientConversationKeys[i]
		}
	}
	return nil
}

// ClientConversationSessionID returns a session ID derived from the client's own conversation ID in
// the request _meta, the same on every process and tracer. It returns "" when there is none.
func ClientConversationSessionID(row *ClientConversationKey, meta map[string]any) string {
	if row == nil || meta == nil {
		return ""
	}
	clientID := row.readValue(meta[row.Key])
	if clientID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(row.Key + ":" + clientID))
	return hex.EncodeToString(sum[:])[:32]
}

type pendingConversation struct {
	id      string
	created time.Time
}

// Sessions resolves conversation IDs for tool calls.
type Sessions struct {
	mu        sync.Mutex
	pending   map[any]pendingConversation
	lastPrune time.Time
}

// Resolve returns the conversation ID for a tool call, its source, and whether it is new. A new ID
// is reused for calls on the same connection that arrive shortly after it, before the agent sends it back.
func (s *Sessions) Resolve(telemetry any, connection any) (id, source string, isNew bool) {
	if fields, ok := telemetry.(map[string]any); ok {
		if echoed, ok := fields[ConversationIDKey].(string); ok && conversationIDPattern.MatchString(echoed) {
			s.clearPending(connection, echoed)
			return echoed, SessionSourceEchoed, false
		}
	}
	return s.newConversationID(connection), SessionSourceGenerated, true
}

func (s *Sessions) newConversationID(connection any) string {
	if !isConnectionKey(connection) {
		return generateConversationID()
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Sub(s.lastPrune) >= pendingConversationIDTTL {
		s.lastPrune = now
		for key, pending := range s.pending {
			if now.Sub(pending.created) >= pendingConversationIDTTL {
				delete(s.pending, key)
			}
		}
	}
	if pending, ok := s.pending[connection]; ok && now.Sub(pending.created) < pendingConversationIDTTL {
		return pending.id
	}
	id := generateConversationID()
	if s.pending == nil {
		s.pending = map[any]pendingConversation{}
	}
	s.pending[connection] = pendingConversation{id: id, created: now}
	return id
}

func (s *Sessions) clearPending(connection any, id string) {
	if !isConnectionKey(connection) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if pending, ok := s.pending[connection]; ok && pending.id == id {
		delete(s.pending, connection)
	}
}

func isConnectionKey(connection any) bool {
	if connection == nil {
		return false
	}
	value := reflect.ValueOf(connection)
	return value.Comparable() && !(value.Kind() == reflect.Pointer && value.IsNil())
}

func generateConversationID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// JSONObject converts value to a JSON object map. Numbers stay json.Number, so
// re-encoding the map does not change them.
func JSONObject(value any) (map[string]any, bool) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var object map[string]any
	if decoder.Decode(&object) != nil {
		return nil, false
	}
	return object, true
}
