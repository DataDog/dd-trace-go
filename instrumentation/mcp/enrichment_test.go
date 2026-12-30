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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnrichmentEnabled(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want bool
	}{
		{name: "default", want: true},
		{name: "disabled", env: map[string]string{"DD_MCP_ENRICHMENT_ENABLED": "false"}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DD_MCP_ENRICHMENT_ENABLED", "")
			os.Unsetenv("DD_MCP_ENRICHMENT_ENABLED")
			for key, value := range tc.env {
				t.Setenv(key, value)
			}
			assert.Equal(t, tc.want, EnrichmentEnabled())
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

func TestResolveConversationID(t *testing.T) {
	id, source, isNew := ResolveConversationID(nil)
	assert.Regexp(t, `^[0-9a-f]{32}$`, id)
	assert.Equal(t, SessionSourceGenerated, source)
	assert.True(t, isNew)

	other, _, _ := ResolveConversationID(nil)
	assert.NotEqual(t, id, other, "calls without an ID are not grouped")

	echoed, source, isNew := ResolveConversationID(map[string]any{ConversationIDKey: id})
	assert.Equal(t, id, echoed)
	assert.Equal(t, SessionSourceEchoed, source)
	assert.False(t, isNew)

	for _, invented := range []string{"made-up", id + "\n"} {
		resolved, source, _ := ResolveConversationID(map[string]any{ConversationIDKey: invented})
		assert.NotEqual(t, invented, resolved)
		assert.Equal(t, SessionSourceGenerated, source)
	}
}

func TestIsLegacyTelemetry(t *testing.T) {
	for value, want := range map[string]bool{
		`{"intent":"x"}`:                         true,
		`{"intent":"x","conversation_id":"abc"}`: true,
		`{}`:                                     false,
		`null`:                                   false,
		`"x"`:                                    false,
		`{"intent":1}`:                           false,
		`{"conversation_id":"abc"}`:              false,
		`{"intent":"x","conversation_id":1}`:     false,
		`{"intent":"x","other":"y"}`:             false,
	} {
		var decoded any
		require.NoError(t, json.Unmarshal([]byte(value), &decoded))
		assert.Equal(t, want, IsLegacyTelemetry(decoded), value)
	}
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
	assert.Equal(t, `{"_dd_telemetry":{"conversation_id":"abc"}}`, ConversationIDText("abc"))
	assert.NotContains(t, TelemetrySchema(false)["properties"], ConversationIDKey)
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

func TestTelemetryRemovedWithoutLLMObs(t *testing.T) {
	require.False(t, LLMObsEnabled())
	assert.True(t, ShouldStripTelemetry(map[string]any{IntentKey: "x"}, true), "a schema listed by another process is still removed")
	assert.False(t, ShouldStripTelemetry(map[string]any{}, true), "an empty value can be the tool's own")
	key, _, own := SelectTelemetry(map[string]any{LegacyTelemetryKey: map[string]any{IntentKey: "x"}}, true)
	assert.Empty(t, key, "the released name can be a tool's own argument")
	assert.False(t, own)
}
