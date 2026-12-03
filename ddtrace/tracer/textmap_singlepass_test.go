// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package tracer

import (
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/samplernames"
)

type countingTextMapReader struct {
	headers [][2]string
	calls   int
}

func (c *countingTextMapReader) ForeachKey(handler func(key, val string) error) error {
	c.calls++
	for _, kv := range c.headers {
		if err := handler(kv[0], kv[1]); err != nil {
			return err
		}
	}
	return nil
}

func TestVerbatimDatadogTagsPassthroughAndInvalidation(t *testing.T) {
	prop := NewPropagator(&PropagatorConfig{
		MaxTagsHeaderLen: internalconfig.DefaultMaxTagsHeaderLen,
		ExtractStyle:     "datadog",
		InjectStyle:      "datadog",
	})

	t.Run("verbatim passthrough preserves exact header", func(t *testing.T) {
		raw := "_dd.p.dm=-1,_dd.p.tid=65a1b2c3d4e5f607,_dd.p.usr.id=user123,_dd.p.a=b=c"
		in := TextMapCarrier{
			DefaultTraceIDHeader:  "12345",
			DefaultParentIDHeader: "67890",
			DefaultPriorityHeader: "1",
			traceTagsHeader:       raw,
		}
		ctx, err := prop.Extract(in)
		require.NoError(t, err)
		require.NotNil(t, ctx.trace)
		cached := ctx.trace.rawTagsCache.Load()
		require.NotNil(t, cached)
		assert.Equal(t, raw, cached.header)

		out := TextMapCarrier{}
		require.NoError(t, prop.Inject(ctx, out))
		assert.Equal(t, raw, out[traceTagsHeader])
	})

	t.Run("dual-header tracestate write preserves cached x-datadog-tags", func(t *testing.T) {
		dual := NewPropagator(&PropagatorConfig{
			MaxTagsHeaderLen: internalconfig.DefaultMaxTagsHeaderLen,
			ExtractStyle:     "datadog,tracecontext,baggage",
			InjectStyle:      "datadog,tracecontext,baggage",
		})
		raw := "_dd.p.dm=-1,_dd.p.tid=65a1b2c3d4e5f607,_dd.p.usr.id=user123"
		in := TextMapCarrier{
			DefaultTraceIDHeader:  "12345",
			DefaultParentIDHeader: "67890",
			DefaultPriorityHeader: "1",
			traceTagsHeader:       raw,
			traceparentHeader:     "00-65a1b2c3d4e5f6070000000000003039-0000000000010932-01",
			tracestateHeader:      "dd=s:1;t.dm:-1;t.usr.id:user123,othervendor=abc",
		}
		ctx, err := dual.Extract(in)
		require.NoError(t, err)
		cached := ctx.trace.rawTagsCache.Load()
		require.NotNil(t, cached, "writing tracestate should not invalidate x-datadog-tags cache")
		assert.Equal(t, raw, cached.header)

		out := TextMapCarrier{}
		require.NoError(t, dual.Inject(ctx, out))
		assert.Equal(t, raw, out[traceTagsHeader])
	})

	t.Run("mutations invalidate cached header", func(t *testing.T) {
		raw := "_dd.p.dm=-1,_dd.p.tid=65a1b2c3d4e5f607,_dd.p.foo=bar"
		extract := func() *SpanContext {
			ctx, err := prop.Extract(TextMapCarrier{
				DefaultTraceIDHeader:  "12345",
				DefaultParentIDHeader: "67890",
				DefaultPriorityHeader: "1",
				traceTagsHeader:       raw,
			})
			require.NoError(t, err)
			require.NotNil(t, ctx.trace.rawTagsCache.Load())
			return ctx
		}

		// Add tag
		ctx := extract()
		ctx.trace.setPropagatingTag("_dd.p.added", "yes")
		assert.Nil(t, ctx.trace.rawTagsCache.Load())
		out := TextMapCarrier{}
		require.NoError(t, prop.Inject(ctx, out))
		assertTraceTags(t, raw+",_dd.p.added=yes", out[traceTagsHeader])
		assert.NotNil(t, ctx.trace.rawTagsCache.Load())

		// Update tag
		ctx = extract()
		ctx.trace.setPropagatingTag("_dd.p.foo", "baz")
		assert.Nil(t, ctx.trace.rawTagsCache.Load())
		out = TextMapCarrier{}
		require.NoError(t, prop.Inject(ctx, out))
		assertTraceTags(t, "_dd.p.dm=-1,_dd.p.tid=65a1b2c3d4e5f607,_dd.p.foo=baz", out[traceTagsHeader])

		// Delete tag
		ctx = extract()
		ctx.trace.unsetPropagatingTag("_dd.p.foo")
		assert.Nil(t, ctx.trace.rawTagsCache.Load())
		out = TextMapCarrier{}
		require.NoError(t, prop.Inject(ctx, out))
		assertTraceTags(t, "_dd.p.dm=-1,_dd.p.tid=65a1b2c3d4e5f607", out[traceTagsHeader])

		// No-op set preserves cache
		ctx = extract()
		ctx.trace.setPropagatingTag("_dd.p.foo", "bar")
		assert.NotNil(t, ctx.trace.rawTagsCache.Load())

		// Priority drop unsets _dd.p.dm and invalidates cache
		ctx = extract()
		ctx.trace.setSamplingPriority(ext.PriorityAutoReject, samplernames.RuleRate)
		assert.Nil(t, ctx.trace.rawTagsCache.Load())
		out = TextMapCarrier{}
		require.NoError(t, prop.Inject(ctx, out))
		assertTraceTags(t, "_dd.p.tid=65a1b2c3d4e5f607,_dd.p.foo=bar", out[traceTagsHeader])

		// replacePropagatingTags invalidates cache
		ctx = extract()
		ctx.trace.replacePropagatingTags(map[string]string{"_dd.p.tid": "65a1b2c3d4e5f607", "_dd.p.replaced": "1"})
		assert.Nil(t, ctx.trace.rawTagsCache.Load())
		out = TextMapCarrier{}
		require.NoError(t, prop.Inject(ctx, out))
		assertTraceTags(t, "_dd.p.tid=65a1b2c3d4e5f607,_dd.p.replaced=1", out[traceTagsHeader])

		// setPropagatingTagUnsafe invalidates for DD tag, preserves for tracestate
		ctx = extract()
		ctx.trace.setPropagatingTagUnsafe(tracestateHeader, "dd=s:1")
		assert.NotNil(t, ctx.trace.rawTagsCache.Load())
		ctx.trace.setPropagatingTagUnsafe("_dd.p.unsafe", "1")
		assert.Nil(t, ctx.trace.rawTagsCache.Load())
	})

	t.Run("non-verbatim-safe headers bypass cache", func(t *testing.T) {
		// Duplicate keys must not be re-emitted verbatim.
		ctx, err := prop.Extract(TextMapCarrier{
			DefaultTraceIDHeader:  "12345",
			DefaultParentIDHeader: "67890",
			traceTagsHeader:       "_dd.p.foo=1,_dd.p.foo=2",
		})
		require.NoError(t, err)
		assert.Nil(t, ctx.trace.rawTagsCache.Load())
		out := TextMapCarrier{}
		require.NoError(t, prop.Inject(ctx, out))
		assert.Equal(t, "_dd.p.foo=2", out[traceTagsHeader])

		// Invalid key character (space) must not be cached verbatim; inject must record encoding_error.
		ctx, err = prop.Extract(TextMapCarrier{
			DefaultTraceIDHeader:  "12345",
			DefaultParentIDHeader: "67890",
			traceTagsHeader:       "bad key=1,_dd.p.ok=2",
		})
		require.NoError(t, err)
		assert.Nil(t, ctx.trace.rawTagsCache.Load())
		out = TextMapCarrier{}
		require.NoError(t, prop.Inject(ctx, out))
		assert.Equal(t, "_dd.p.ok=2", out[traceTagsHeader])
		assert.Equal(t, "encoding_error", ctx.trace.tags[keyPropagationError])

		// W3C key inside x-datadog-tags must not be cached verbatim.
		ctx, err = prop.Extract(TextMapCarrier{
			DefaultTraceIDHeader:  "12345",
			DefaultParentIDHeader: "67890",
			traceTagsHeader:       "tracestate=vendor=1,_dd.p.ok=2",
		})
		require.NoError(t, err)
		assert.Nil(t, ctx.trace.rawTagsCache.Load())
		out = TextMapCarrier{}
		require.NoError(t, prop.Inject(ctx, out))
		assert.Equal(t, "_dd.p.ok=2", out[traceTagsHeader])

		// Invalid _dd.p.tid is stripped during extract, invalidating cache.
		ctx, err = prop.Extract(TextMapCarrier{
			DefaultTraceIDHeader:  "12345",
			DefaultParentIDHeader: "67890",
			traceTagsHeader:       "_dd.p.tid=notvalidhex,_dd.p.ok=2",
		})
		require.NoError(t, err)
		assert.Nil(t, ctx.trace.rawTagsCache.Load())
		out = TextMapCarrier{}
		require.NoError(t, prop.Inject(ctx, out))
		assert.Equal(t, "_dd.p.ok=2", out[traceTagsHeader])
	})

	t.Run("smaller injector MaxTagsHeaderLen bypasses cache", func(t *testing.T) {
		raw := "_dd.p.dm=-1,_dd.p.usr.id=user123456"
		ctx, err := prop.Extract(TextMapCarrier{
			DefaultTraceIDHeader:  "12345",
			DefaultParentIDHeader: "67890",
			traceTagsHeader:       raw,
		})
		require.NoError(t, err)
		require.NotNil(t, ctx.trace.rawTagsCache.Load())

		smallProp := NewPropagator(&PropagatorConfig{
			MaxTagsHeaderLen: 10,
			InjectStyle:      "datadog",
		})
		out := TextMapCarrier{}
		require.NoError(t, smallProp.Inject(ctx, out))
		assert.Empty(t, out[traceTagsHeader])
		assert.Equal(t, "inject_max_size", ctx.trace.tags[keyPropagationError])
	})

	t.Run("concurrent inject and tag mutations are race-free and never emit stale tags", func(t *testing.T) {
		ctx, err := prop.Extract(TextMapCarrier{
			DefaultTraceIDHeader:  "12345",
			DefaultParentIDHeader: "67890",
			traceTagsHeader:       "_dd.p.k=0",
		})
		require.NoError(t, err)

		var wg sync.WaitGroup
		const writers = 4
		const readers = 4
		const iters = 200

		for w := range writers {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := range iters {
					ctx.trace.setPropagatingTag("_dd.p.k", fmt.Sprintf("%d-%d", id, i))
					if i%7 == 0 {
						ctx.trace.unsetPropagatingTag("_dd.p.opt")
					} else {
						ctx.trace.setPropagatingTag("_dd.p.opt", "v")
					}
				}
			}(w)
		}
		for range readers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				dst := TextMapCarrier{}
				for range iters {
					clear(dst)
					_ = prop.Inject(ctx, dst)
				}
			}()
		}
		wg.Wait()

		// After writers settle, set a final known value and confirm Inject sees it.
		ctx.trace.setPropagatingTag("_dd.p.k", "final")
		ctx.trace.unsetPropagatingTag("_dd.p.opt")
		out := TextMapCarrier{}
		require.NoError(t, prop.Inject(ctx, out))
		assert.Equal(t, "_dd.p.k=final", out[traceTagsHeader])
	})
}

func TestSinglePassExtract(t *testing.T) {
	defaultProp := NewPropagator(&PropagatorConfig{
		MaxTagsHeaderLen: internalconfig.DefaultMaxTagsHeaderLen,
		ExtractStyle:     "datadog,tracecontext,baggage",
		InjectStyle:      "datadog,tracecontext,baggage",
	})

	t.Run("scans custom TextMapReader exactly once", func(t *testing.T) {
		// No trace headers
		empty := &countingTextMapReader{
			headers: [][2]string{
				{"Host", "api.example.com"},
				{"User-Agent", "test"},
			},
		}
		_, err := defaultProp.Extract(empty)
		assert.Equal(t, ErrSpanContextNotFound, err)
		assert.Equal(t, 1, empty.calls)

		// Dual headers with matching trace ID and DIFFERENT span IDs (exercises overrideDatadogParentID)
		dualDiffSpan := &countingTextMapReader{
			headers: [][2]string{
				{DefaultTraceIDHeader, "12345"},
				{DefaultParentIDHeader, "67890"},
				{DefaultPriorityHeader, "1"},
				{traceTagsHeader, "_dd.p.tid=65a1b2c3d4e5f607,_dd.p.dm=-1"},
				{traceparentHeader, "00-65a1b2c3d4e5f6070000000000003039-000000000000abcd-01"},
				{tracestateHeader, "dd=s:1;t.dm:-1,other=xyz"},
				{"baggage", "k1=v1"},
			},
		}
		ctx, err := defaultProp.Extract(dualDiffSpan)
		require.NoError(t, err)
		assert.Equal(t, 1, dualDiffSpan.calls)
		assert.Equal(t, uint64(0xabcd), ctx.SpanID())
		assert.Equal(t, spanIDHexEncoded(67890, 16), ctx.reparentID)
		assert.Equal(t, "v1", ctx.baggageItem("k1"))

		// Dual headers with DIFFERENT trace IDs (exercises terminated-context SpanLink)
		dualDiffTrace := &countingTextMapReader{
			headers: [][2]string{
				{DefaultTraceIDHeader, "12345"},
				{DefaultParentIDHeader, "67890"},
				{traceparentHeader, "00-aaaaaaaaaaaaaaaa0000000000009999-000000000000bbbb-01"},
				{tracestateHeader, "dd=s:1"},
			},
		}
		ctx, err = defaultProp.Extract(dualDiffTrace)
		require.NoError(t, err)
		assert.Equal(t, 1, dualDiffTrace.calls)
		require.Len(t, ctx.spanLinks, 1)
		assert.Equal(t, uint64(0x9999), ctx.spanLinks[0].TraceID)
		assert.Equal(t, uint64(0xbbbb), ctx.spanLinks[0].SpanID)
	})

	t.Run("onlyExtractFirst skips subsequent extractor finalization", func(t *testing.T) {
		firstOnly := true
		p := NewPropagator(&PropagatorConfig{
			MaxTagsHeaderLen: internalconfig.DefaultMaxTagsHeaderLen,
			ExtractStyle:     "datadog,tracecontext,baggage",
			ExtractFirst:     &firstOnly,
		})
		reader := &countingTextMapReader{
			headers: [][2]string{
				{DefaultTraceIDHeader, "12345"},
				{DefaultParentIDHeader, "67890"},
				{traceparentHeader, "00-aaaaaaaaaaaaaaaa0000000000009999-000000000000bbbb-01"},
				{"baggage", "k=v"},
			},
		}
		ctx, err := p.Extract(reader)
		require.NoError(t, err)
		assert.Equal(t, 1, reader.calls)
		assert.Empty(t, ctx.spanLinks)
		assert.Equal(t, "v", ctx.baggageItem("k"))
	})

	t.Run("extractor error precedence matches configured order", func(t *testing.T) {
		// Corrupted datadog header fails when datadog is first, even if W3C is valid.
		_, err := defaultProp.Extract(TextMapCarrier{
			DefaultTraceIDHeader: "not-a-number",
			traceparentHeader:    "00-00000000000000001111111111111111-2222222222222222-01",
		})
		assert.Equal(t, ErrSpanContextCorrupted, err)

		// Corrupted W3C header is ignored when datadog is first and succeeds.
		ctx, err := defaultProp.Extract(HTTPHeadersCarrier(http.Header{
			"X-Datadog-Trace-Id":  {"12345"},
			"X-Datadog-Parent-Id": {"67890"},
			"Traceparent":         {"00-00000000000000001111111111111111-2222222222222222-01", "duplicate"},
		}))
		require.NoError(t, err)
		assert.Equal(t, uint64(12345), ctx.TraceIDLower())

		// Reversed order: W3C first succeeds and ignores corrupted datadog header.
		w3cFirst := NewPropagator(&PropagatorConfig{
			MaxTagsHeaderLen: internalconfig.DefaultMaxTagsHeaderLen,
			ExtractStyle:     "tracecontext,datadog,baggage",
		})
		ctx, err = w3cFirst.Extract(TextMapCarrier{
			DefaultTraceIDHeader: "not-a-number",
			traceparentHeader:    "00-00000000000000001111111111111111-2222222222222222-01",
		})
		require.NoError(t, err)
		assert.Equal(t, uint64(0x1111111111111111), ctx.TraceIDLower())
	})

	t.Run("custom header names work in single pass", func(t *testing.T) {
		custom := NewPropagator(&PropagatorConfig{
			TraceHeader:      "x-custom-trace",
			ParentHeader:     "x-custom-parent",
			PriorityHeader:   "x-custom-prio",
			BaggagePrefix:    "x-custom-bag-",
			MaxTagsHeaderLen: internalconfig.DefaultMaxTagsHeaderLen,
			ExtractStyle:     "datadog,tracecontext,baggage",
		})
		reader := &countingTextMapReader{
			headers: [][2]string{
				{"X-Custom-Trace", "111"},
				{"X-Custom-Parent", "222"},
				{"X-Custom-Prio", "2"},
				{"X-Custom-Bag-User", "alice"},
				{"baggage", "env=prod"},
			},
		}
		ctx, err := custom.Extract(reader)
		require.NoError(t, err)
		assert.Equal(t, 1, reader.calls)
		assert.Equal(t, uint64(111), ctx.TraceIDLower())
		assert.Equal(t, uint64(222), ctx.SpanID())
		prio, ok := ctx.SamplingPriority()
		assert.True(t, ok)
		assert.Equal(t, 2, prio)
		assert.Equal(t, "alice", ctx.baggageItem("user"))
		assert.Equal(t, "prod", ctx.baggageItem("env"))
	})

	t.Run("zero allocations when no trace headers are present", func(t *testing.T) {
		tm := TextMapCarrier(map[string]string{
			"accept":          "application/json",
			"accept-encoding": "gzip",
			"user-agent":      "Go-http-client/1.1",
			"host":            "api.example.com",
			"content-type":    "application/json",
		})
		hh := HTTPHeadersCarrier(http.Header{
			"Accept":          {"application/json"},
			"Accept-Encoding": {"gzip"},
			"User-Agent":      {"Go-http-client/1.1"},
			"Host":            {"api.example.com"},
			"Content-Type":    {"application/json"},
		})
		assert.Equal(t, 0.0, testing.AllocsPerRun(100, func() {
			_, _ = defaultProp.Extract(tm)
		}))
		assert.Equal(t, 0.0, testing.AllocsPerRun(100, func() {
			_, _ = defaultProp.Extract(hh)
		}))
	})
}

func BenchmarkExtractDefaultNoHeaders(b *testing.B) {
	prop := NewPropagator(&PropagatorConfig{
		MaxTagsHeaderLen: internalconfig.DefaultMaxTagsHeaderLen,
		ExtractStyle:     "datadog,tracecontext,baggage",
	})
	h := http.Header{}
	h.Set("Accept", "application/json")
	h.Set("Accept-Encoding", "gzip")
	h.Set("User-Agent", "Go-http-client/1.1")
	h.Set("Host", "api.example.com")
	h.Set("X-Forwarded-For", "10.0.0.1")
	h.Set("X-Request-Id", "5f2c1e2a-6b3d-4c8e-9b0a-1234567890ab")
	h.Set("Content-Type", "application/json")
	h.Set("Authorization", "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9")
	carrier := HTTPHeadersCarrier(h)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _ = prop.Extract(carrier)
	}
}

func BenchmarkExtractAndInjectDatadogPassthrough(b *testing.B) {
	prop := NewPropagator(&PropagatorConfig{
		MaxTagsHeaderLen: internalconfig.DefaultMaxTagsHeaderLen,
		ExtractStyle:     "datadog,tracecontext,baggage",
		InjectStyle:      "datadog",
	})
	h := http.Header{}
	h.Set(DefaultTraceIDHeader, "1234567890123456789")
	h.Set(DefaultParentIDHeader, "9876543210987654321")
	h.Set(DefaultPriorityHeader, "1")
	h.Set(traceTagsHeader, "_dd.p.dm=-1,_dd.p.tid=65a1b2c3d4e5f607,_dd.p.usr.id=user-12345,_dd.p.upstream_services=svc-a|1")
	h.Set("Accept", "application/json")
	h.Set("User-Agent", "Go-http-client/1.1")
	h.Set("Host", "api.example.com")
	in := HTTPHeadersCarrier(h)
	out := make(TextMapCarrier, 8)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ctx, err := prop.Extract(in)
		if err != nil {
			b.Fatal(err)
		}
		clear(out)
		if err := prop.Inject(ctx, out); err != nil {
			b.Fatal(err)
		}
	}
}
