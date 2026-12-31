// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package httptrace

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/x/llmobstest"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/x/tracertest"
	"github.com/DataDog/dd-trace-go/v2/internal/llmobs"
)

// TestLLMObsClientIP checks that LLMObs spans started under an inbound request carry its client IPs.
func TestLLMObsClientIP(t *testing.T) {
	tag := func(tags []string, key string) string {
		for _, kv := range tags {
			if v, ok := strings.CutPrefix(kv, key+":"); ok {
				return v
			}
		}
		return ""
	}
	run := func(t *testing.T, xff string) (clientIP, networkIP string) {
		coll := llmobstest.New(t)
		_, _, err := tracertest.Bootstrap(t,
			tracer.WithLLMObsEnabled(true), tracer.WithLLMObsMLApp("test"), tracer.WithLogStartup(false), coll.TracerOption())
		require.NoError(t, err)
		ll, err := llmobs.ActiveLLMObs()
		require.NoError(t, err)

		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "10.0.0.1:1234"
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		reqSpan, ctx, finish := StartRequestSpan(r)
		span, _ := ll.StartSpan(ctx, llmobs.SpanKindLLM, "llm", llmobs.StartSpanConfig{})
		span.Finish(llmobs.FinishSpanConfig{})
		finish(200, nil)
		_ = reqSpan
		tracer.Flush()
		spans := coll.Spans()
		require.Len(t, spans, 1)
		return tag(spans[0].Tags, "http.client_ip"), tag(spans[0].Tags, "network.client.ip")
	}

	t.Run("x-forwarded-for", func(t *testing.T) {
		clientIP, networkIP := run(t, "203.0.113.7")
		assert.Equal(t, "203.0.113.7", clientIP)
		assert.Equal(t, "10.0.0.1", networkIP)
	})
	t.Run("peer-ip-fallback", func(t *testing.T) {
		clientIP, networkIP := run(t, "")
		assert.Equal(t, "10.0.0.1", clientIP)
		assert.Equal(t, "10.0.0.1", networkIP)
	})
}
