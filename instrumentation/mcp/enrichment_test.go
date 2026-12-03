// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package mcp

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnrichmentFromEnv(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want Enrichment
	}{
		{name: "default", want: Enrichment{Intent: true, Session: true}},
		{name: "disabled", env: map[string]string{"DD_MCP_ENRICHMENT_ENABLED": "false"}, want: Enrichment{}},
		{name: "intent off", env: map[string]string{"DD_MCP_CAPTURE_INTENT": "false"}, want: Enrichment{Session: true}},
		{
			name: "disabled wins over intent",
			env:  map[string]string{"DD_MCP_ENRICHMENT_ENABLED": "false", "DD_MCP_CAPTURE_INTENT": "true"},
			want: Enrichment{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, key := range []string{"DD_MCP_ENRICHMENT_ENABLED", "DD_MCP_CAPTURE_INTENT"} {
				t.Setenv(key, "")
				os.Unsetenv(key)
			}
			for key, value := range tc.env {
				t.Setenv(key, value)
			}
			assert.Equal(t, tc.want, EnrichmentFromEnv())
		})
	}
}

func TestIsInjectedTelemetry(t *testing.T) {
	assert.True(t, IsInjectedTelemetry(nil))
	assert.True(t, IsInjectedTelemetry(map[string]any{}))
	assert.True(t, IsInjectedTelemetry(map[string]any{"intent": "x", "conversation_id": "y"}))
	assert.False(t, IsInjectedTelemetry(map[string]any{"event": "click"}))
	assert.False(t, IsInjectedTelemetry("telemetry"))
}

func TestSessionsResolve(t *testing.T) {
	var sessions Sessions
	first, other := new(int), new(int)

	id, source, isNew := sessions.Resolve(nil, first)
	assert.Regexp(t, `^[0-9a-f]{32}$`, id)
	assert.Equal(t, SessionSourceGenerated, source)
	assert.True(t, isNew)

	parallel, _, _ := sessions.Resolve(nil, first)
	assert.Equal(t, id, parallel, "parallel first calls on one connection share an ID")
	otherID, _, _ := sessions.Resolve(nil, other)
	assert.NotEqual(t, id, otherID)

	echoed, source, isNew := sessions.Resolve(map[string]any{ConversationIDKey: id}, first)
	assert.Equal(t, id, echoed)
	assert.Equal(t, SessionSourceEchoed, source)
	assert.False(t, isNew)

	next, _, _ := sessions.Resolve(nil, first)
	assert.NotEqual(t, id, next, "an echoed ID ends the pending one")

	for _, invented := range []string{"made-up", id + "\n"} {
		resolved, source, _ := sessions.Resolve(map[string]any{ConversationIDKey: invented}, nil)
		assert.NotEqual(t, invented, resolved)
		assert.Equal(t, SessionSourceGenerated, source)
	}

	a, _, _ := sessions.Resolve(nil, nil)
	b, _, _ := sessions.Resolve(nil, nil)
	assert.NotEqual(t, a, b, "calls without a connection are not grouped")
}

func TestSessionsPendingKeepsCreationTime(t *testing.T) {
	var sessions Sessions
	connection := new(int)
	id, _, _ := sessions.Resolve(nil, connection)

	created := time.Now().Add(-1500 * time.Millisecond)
	sessions.pending[connection] = pendingConversation{id: id, created: created}
	reused, _, _ := sessions.Resolve(nil, connection)
	assert.Equal(t, id, reused)
	assert.Equal(t, created, sessions.pending[connection].created)

	sessions.pending[connection] = pendingConversation{id: id, created: time.Now().Add(-2500 * time.Millisecond)}
	expired, _, _ := sessions.Resolve(nil, connection)
	assert.NotEqual(t, id, expired)
}

func TestClientConversationSessionIDIsStable(t *testing.T) {
	row := RecognizeClient("openai-mcp/1.0.0 (ChatGPT)", "")
	if assert.NotNil(t, row) {
		assert.Equal(t, "openai/session", row.Key)
		assert.True(t, row.SendsOnEveryCall)
	}
	// The same value as the Python and JS tracers, so a conversation is one session across tracers
	assert.Equal(t, "222abee5c4827d63be3bd2e519b6bb9c", ClientConversationSessionID(row, map[string]any{"openai/session": "v1/conv-example-0001"}))
}

func TestRecognizeClient(t *testing.T) {
	codex := RecognizeClient("", "codex-mcp-client")
	if assert.NotNil(t, codex) {
		assert.Equal(t, "sessionId", codex.Key)
		assert.NotEmpty(t, ClientConversationSessionID(codex, map[string]any{"sessionId": "019ABCDE-1234-7abc-8def-0123456789ab"}))
		assert.Empty(t, ClientConversationSessionID(codex, map[string]any{"sessionId": "not-a-uuid"}))
		assert.Empty(t, ClientConversationSessionID(codex, map[string]any{"sessionId": "00000000-0000-0000-0000-000000000000"}))
	}
	claude := RecognizeClient("claude-code/2.1.333 (sdk-cli)", "")
	if assert.NotNil(t, claude) {
		assert.Equal(t, "com.anthropic/session", claude.Key)
		assert.False(t, claude.SendsOnEveryCall)
	}
	assert.Equal(t, codex, RecognizeClient("codex-mcp-client/0.161.0", ""))
	cursor := RecognizeClient("", "cursor-vscode")
	if assert.NotNil(t, cursor) {
		assert.NotEmpty(t, ClientConversationSessionID(cursor, map[string]any{"gen_ai.conversation.id": strings.Repeat("a", 128)}))
		assert.Empty(t, ClientConversationSessionID(cursor, map[string]any{"gen_ai.conversation.id": strings.Repeat("a", 129)}))
	}
	assert.Nil(t, RecognizeClient("python-httpx/0.28.1", "my-client"))
	assert.Empty(t, ClientConversationSessionID(nil, map[string]any{"sessionId": "019abcde-1234-7abc-8def-0123456789ab"}))
}

func TestOutputSchemaWithTelemetry(t *testing.T) {
	extended, ok := OutputSchemaWithTelemetry(map[string]any{"type": "object", "properties": map[string]any{"temperature": map[string]any{"type": "number"}}})
	assert.True(t, ok)
	assert.Contains(t, extended["properties"], "temperature")
	assert.Contains(t, extended["properties"], TelemetryKey)

	for _, schema := range []map[string]any{
		{"type": "object", "allOf": []any{}},
		{"type": "object", "maxProperties": 3},
		{"type": "object", "const": map[string]any{}},
		{"type": "object", "not": map[string]any{}},
		{"type": "object", "properties": map[string]any{TelemetryKey: map[string]any{}}},
		nil,
	} {
		_, ok := OutputSchemaWithTelemetry(schema)
		assert.False(t, ok)
	}
}

func TestConversationIDText(t *testing.T) {
	assert.Equal(t, `{"telemetry":{"conversation_id":"abc"}}`, ConversationIDText("abc"))
	assert.NotContains(t, TelemetrySchema(Enrichment{Intent: true, Session: true}, false)["properties"], ConversationIDKey)
}

func TestJSONObjectKeepsNumbers(t *testing.T) {
	object, ok := JSONObject(map[string]any{"id": uint64(9007199254740993)})
	require.True(t, ok)
	encoded, err := json.Marshal(object)
	require.NoError(t, err)
	assert.JSONEq(t, `{"id":9007199254740993}`, string(encoded))
}

func TestIsTransportSessionID(t *testing.T) {
	assert.True(t, IsTransportSessionID("6f1c7e2a-session"))
	assert.False(t, IsTransportSessionID(""))
	assert.False(t, IsTransportSessionID("stdio"))
	assert.False(t, IsTransportSessionID("has space"))
	assert.False(t, IsTransportSessionID("line\nbreak"))
	assert.False(t, IsTransportSessionID(strings.Repeat("a", 129)))
}
