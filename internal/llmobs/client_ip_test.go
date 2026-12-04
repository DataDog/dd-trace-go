// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package llmobs_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/internal/llmobs"
)

func TestClientIPTags(t *testing.T) {
	run := func(t *testing.T, setup func(ctx context.Context) (context.Context, func())) (clientIP, networkIP string) {
		_, coll, ll := testTracer(t)
		ctx, done := setup(context.Background())
		span, _ := ll.StartSpan(ctx, llmobs.SpanKindLLM, "llm", llmobs.StartSpanConfig{})
		span.Finish(llmobs.FinishSpanConfig{})
		done()
		tracer.Flush()
		spans := coll.Spans()
		if len(spans) != 1 {
			t.Fatalf("expected 1 llmobs span, got %d", len(spans))
		}
		return findTag(spans[0].Tags, "http.client_ip"), findTag(spans[0].Tags, "network.client.ip")
	}

	t.Run("ip-on-root-span", func(t *testing.T) {
		clientIP, networkIP := run(t, func(ctx context.Context) (context.Context, func()) {
			root, ctx := tracer.StartSpanFromContext(ctx, "web.request")
			root.SetTag("http.client_ip", "8.8.8.8")
			root.SetTag("network.client.ip", "10.0.0.1")
			return ctx, func() { root.Finish() }
		})
		assert.Equal(t, "8.8.8.8", clientIP)
		assert.Equal(t, "10.0.0.1", networkIP)
	})

	t.Run("root-span-takes-precedence-over-stash", func(t *testing.T) {
		clientIP, networkIP := run(t, func(ctx context.Context) (context.Context, func()) {
			root, ctx := tracer.StartSpanFromContext(ctx, "web.request")
			root.SetTag("http.client_ip", "8.8.8.8")
			return llmobs.ContextWithClientIP(ctx, "1.1.1.1", "10.0.0.1"), func() { root.Finish() }
		})
		assert.Equal(t, "8.8.8.8", clientIP)
		assert.Equal(t, "10.0.0.1", networkIP)
	})

	t.Run("stashed-ip-without-root-tags", func(t *testing.T) {
		clientIP, networkIP := run(t, func(ctx context.Context) (context.Context, func()) {
			root, ctx := tracer.StartSpanFromContext(ctx, "web.request")
			return llmobs.ContextWithClientIP(ctx, "203.0.113.7", "10.0.0.1"), func() { root.Finish() }
		})
		assert.Equal(t, "203.0.113.7", clientIP)
		assert.Equal(t, "10.0.0.1", networkIP)
	})

	t.Run("peer-ip-only", func(t *testing.T) {
		clientIP, networkIP := run(t, func(ctx context.Context) (context.Context, func()) {
			return llmobs.ContextWithClientIP(ctx, "", "10.0.0.1"), func() {}
		})
		assert.Empty(t, clientIP)
		assert.Equal(t, "10.0.0.1", networkIP)
	})

	t.Run("no-root-span-no-ip", func(t *testing.T) {
		clientIP, networkIP := run(t, func(ctx context.Context) (context.Context, func()) {
			return ctx, func() {}
		})
		assert.Empty(t, clientIP)
		assert.Empty(t, networkIP)
	})

	t.Run("empty-stash-does-not-overwrite", func(t *testing.T) {
		// Non-server callers (e.g. outbound HTTP clients) have no client IP to stash;
		// stashing nothing must keep the inbound request's value.
		clientIP, networkIP := run(t, func(ctx context.Context) (context.Context, func()) {
			ctx = llmobs.ContextWithClientIP(ctx, "203.0.113.7", "10.0.0.1")
			return llmobs.ContextWithClientIP(ctx, "", ""), func() {}
		})
		assert.Equal(t, "203.0.113.7", clientIP)
		assert.Equal(t, "10.0.0.1", networkIP)
	})
}
