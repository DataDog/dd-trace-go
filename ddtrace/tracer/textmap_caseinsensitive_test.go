// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package tracer

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExtractHeaderNameCaseInsensitivity pins the case-insensitive header-name
// dispatch: extractors match header names with strings.EqualFold, so an
// incoming carrier may present header names in any case (canonical MIME case
// from net/http, all-caps, mixed) and still be recognised. It also pins that
// the OpenTracing "ot-baggage-<key>" suffix is lowercased regardless of the
// incoming case, and that a user-configured mixed-case header name matches.
func TestExtractHeaderNameCaseInsensitivity(t *testing.T) {
	t.Run("datadog default headers, non-canonical case", func(t *testing.T) {
		t.Setenv(envPropagationStyleExtract, "datadog")
		p := NewPropagator(nil)
		// TextMapCarrier does not canonicalize keys, so the exact case below is
		// what reaches the extractor.
		carrier := TextMapCarrier{
			"X-Datadog-Trace-Id":          "1234",
			"X-DATADOG-PARENT-ID":         "5678",
			"x-DaTaDoG-SaMpLiNg-PrIoRiTy": "1",
			"OT-BAGGAGE-UserID":           "abc",
		}
		ctx, err := p.Extract(carrier)
		require.NoError(t, err)
		require.NotNil(t, ctx)
		assert.Equal(t, uint64(1234), ctx.TraceIDLower())
		assert.Equal(t, uint64(5678), ctx.SpanID())
		// OT-baggage suffix must be lowercased regardless of incoming case.
		assert.Equal(t, "abc", ctx.baggageItem("userid"))
		assert.Equal(t, "", ctx.baggageItem("UserID"))
	})

	t.Run("b3 headers, non-canonical case", func(t *testing.T) {
		t.Setenv(envPropagationStyleExtract, "b3multi")
		p := NewPropagator(nil)
		carrier := TextMapCarrier{
			"X-B3-TraceId": "0000000000000000000000000000007b",
			"X-B3-SpanId":  "00000000000001c8",
			"X-B3-Sampled": "1",
		}
		ctx, err := p.Extract(carrier)
		require.NoError(t, err)
		require.NotNil(t, ctx)
		assert.Equal(t, uint64(0x7b), ctx.TraceIDLower())
		assert.Equal(t, uint64(0x1c8), ctx.SpanID())
	})

	t.Run("w3c traceparent, non-canonical case", func(t *testing.T) {
		t.Setenv(envPropagationStyleExtract, "tracecontext")
		p := NewPropagator(nil)
		carrier := TextMapCarrier{
			"TraceParent": "00-00000000000000000000000000000064-00000000000000c8-01",
		}
		ctx, err := p.Extract(carrier)
		require.NoError(t, err)
		require.NotNil(t, ctx)
		assert.Equal(t, uint64(0x64), ctx.TraceIDLower())
		assert.Equal(t, uint64(0xc8), ctx.SpanID())
	})

	t.Run("custom mixed-case configured header", func(t *testing.T) {
		t.Setenv(envPropagationStyleExtract, "datadog")
		p := NewPropagator(&PropagatorConfig{
			TraceHeader:  "My-Trace-Id",
			ParentHeader: "My-Parent-Id",
		})
		carrier := TextMapCarrier{
			"my-trace-id":  "42",
			"MY-PARENT-ID": "7",
		}
		ctx, err := p.Extract(carrier)
		require.NoError(t, err)
		require.NotNil(t, ctx)
		assert.Equal(t, uint64(42), ctx.TraceIDLower())
		assert.Equal(t, uint64(7), ctx.SpanID())
	})

	// The baggage propagator matches header names via a carrier-specific fast
	// path (lookupBaggageHeader) rather than the ForeachKey scan the other
	// propagators use, so it needs its own case-insensitivity coverage.
	t.Run("baggage header, TextMapCarrier non-canonical case", func(t *testing.T) {
		t.Setenv(envPropagationStyleExtract, "baggage")
		p := NewPropagator(nil)
		carrier := TextMapCarrier{"BAGGAGE": "foo=bar"}
		ctx, err := p.Extract(carrier)
		require.NoError(t, err)
		require.NotNil(t, ctx)
		assert.Equal(t, "bar", ctx.baggageItem("foo"))
	})

	// http.Header canonicalizes keys written via Set/Add, but a carrier can be
	// built by hand with an arbitrary-case key -- lookupBaggageHeader's O(1)
	// canonical lookup must fall back to a scan in that case.
	t.Run("baggage header, HTTPHeadersCarrier non-canonical case", func(t *testing.T) {
		t.Setenv(envPropagationStyleExtract, "baggage")
		p := NewPropagator(nil)
		carrier := HTTPHeadersCarrier(http.Header{"baggage": {"foo=bar"}})
		ctx, err := p.Extract(carrier)
		require.NoError(t, err)
		require.NotNil(t, ctx)
		assert.Equal(t, "bar", ctx.baggageItem("foo"))
	})

	// Pins that a repeated "baggage" header keeps the same last-value-wins
	// behavior as before this fast path existed.
	t.Run("baggage header, HTTPHeadersCarrier multi-value", func(t *testing.T) {
		t.Setenv(envPropagationStyleExtract, "baggage")
		p := NewPropagator(nil)
		h := http.Header{}
		h.Add("baggage", "foo=bar")
		h.Add("baggage", "foo=baz")
		ctx, err := p.Extract(HTTPHeadersCarrier(h))
		require.NoError(t, err)
		require.NotNil(t, ctx)
		assert.Equal(t, "baz", ctx.baggageItem("foo"))
	})

	// Carriers other than TextMapCarrier/HTTPHeadersCarrier -- e.g.
	// contrib/IBM/sarama's ProducerMessageCarrier, whose Get method documents
	// "last occurrence wins" for a repeated key -- go through the ForeachKey
	// fallback (foreachBaggageHeader) instead of the fast path above. That
	// fallback must preserve the same last-value-wins contract.
	t.Run("baggage header, ForeachKey fallback keeps last of duplicate keys", func(t *testing.T) {
		t.Setenv(envPropagationStyleExtract, "baggage")
		p := NewPropagator(nil)
		carrier := orderedHeaderCarrier{
			{key: "baggage", val: "foo=bar"},
			{key: "BAGGAGE", val: "foo=baz"},
		}
		ctx, err := p.Extract(carrier)
		require.NoError(t, err)
		require.NotNil(t, ctx)
		assert.Equal(t, "baz", ctx.baggageItem("foo"))
	})

	t.Run("datadog headers, HTTPHeadersCarrier canonical case", func(t *testing.T) {
		t.Setenv(envPropagationStyleExtract, "datadog")
		p := NewPropagator(nil)
		h := http.Header{}
		h.Set(DefaultTraceIDHeader, "1234")
		h.Set(DefaultParentIDHeader, "5678")
		h.Set(DefaultPriorityHeader, "2")
		h.Set(originHeader, "synthetics")
		h.Set(DefaultBaggageHeaderPrefix+"UserID", "abc")
		ctx, err := p.Extract(HTTPHeadersCarrier(h))
		require.NoError(t, err)
		require.NotNil(t, ctx)
		assert.Equal(t, uint64(1234), ctx.TraceIDLower())
		assert.Equal(t, uint64(5678), ctx.SpanID())
		prio, ok := ctx.SamplingPriority()
		assert.True(t, ok)
		assert.Equal(t, 2, prio)
		assert.Equal(t, "synthetics", ctx.origin)
		assert.Equal(t, "abc", ctx.baggageItem("userid"))
	})

	t.Run("datadog headers, ForeachKey fallback", func(t *testing.T) {
		t.Setenv(envPropagationStyleExtract, "datadog")
		p := NewPropagator(nil)
		carrier := orderedHeaderCarrier{
			{key: "X-Datadog-Trace-Id", val: "1234"},
			{key: "X-DATADOG-PARENT-ID", val: "5678"},
			{key: "X-Datadog-Sampling-Priority", val: "1"},
			{key: "OT-BAGGAGE-UserID", val: "abc"},
		}
		ctx, err := p.Extract(carrier)
		require.NoError(t, err)
		require.NotNil(t, ctx)
		assert.Equal(t, uint64(1234), ctx.TraceIDLower())
		assert.Equal(t, uint64(5678), ctx.SpanID())
		assert.Equal(t, "abc", ctx.baggageItem("userid"))
	})

	t.Run("w3c headers, HTTPHeadersCarrier canonical case and well-known tracestate tags", func(t *testing.T) {
		t.Setenv(envPropagationStyleExtract, "tracecontext")
		p := NewPropagator(nil)
		h := http.Header{}
		h.Set(traceparentHeader, "00-00000000000000000000000000000064-00000000000000c8-01")
		h.Set(tracestateHeader, "dd=s:2;o:rum;t.dm:-4;t.tid:640cfd8d00000000;t.usr.id:baz64~~;t.ts:02;t.ksr:0.5;t.custom:val~1")
		ctx, err := p.Extract(HTTPHeadersCarrier(h))
		require.NoError(t, err)
		require.NotNil(t, ctx)
		assert.Equal(t, uint64(0x64), ctx.TraceIDLower())
		assert.Equal(t, uint64(0xc8), ctx.SpanID())
		assert.Equal(t, "-4", ctx.trace.propagatingTag(keyDecisionMaker))
		assert.Equal(t, "640cfd8d00000000", ctx.trace.propagatingTag(keyTraceID128))
		assert.Equal(t, "baz64==", ctx.trace.propagatingTag(keyPropagatedUserID))
		assert.Equal(t, "02", ctx.trace.propagatingTag(keyPropagatedTraceSource))
		assert.Equal(t, "0.5", ctx.trace.propagatingTag(keyKnuthSamplingRate))
		assert.Equal(t, "val=1", ctx.trace.propagatingTag("_dd.p.custom"))
	})

	t.Run("w3c headers, HTTPHeadersCarrier duplicate traceparent returns corrupted", func(t *testing.T) {
		t.Setenv(envPropagationStyleExtract, "tracecontext")
		p := NewPropagator(nil)
		h := http.Header{}
		h.Add(traceparentHeader, "00-00000000000000000000000000000064-00000000000000c8-01")
		h.Add(traceparentHeader, "00-00000000000000000000000000000065-00000000000000c9-01")
		_, err := p.Extract(HTTPHeadersCarrier(h))
		assert.ErrorIs(t, err, ErrSpanContextCorrupted)
	})

	t.Run("w3c headers, ForeachKey fallback", func(t *testing.T) {
		t.Setenv(envPropagationStyleExtract, "tracecontext")
		p := NewPropagator(nil)
		carrier := orderedHeaderCarrier{
			{key: "TraceParent", val: "00-00000000000000000000000000000064-00000000000000c8-01"},
			{key: "TraceState", val: "dd=s:1;t.dm:-1"},
			{key: "OT-BAGGAGE-Key", val: "val"},
		}
		ctx, err := p.Extract(carrier)
		require.NoError(t, err)
		require.NotNil(t, ctx)
		assert.Equal(t, uint64(0x64), ctx.TraceIDLower())
		assert.Equal(t, uint64(0xc8), ctx.SpanID())
		assert.Equal(t, "-1", ctx.trace.propagatingTag(keyDecisionMaker))
		assert.Equal(t, "val", ctx.baggageItem("key"))

		dup := orderedHeaderCarrier{
			{key: "traceparent", val: "00-00000000000000000000000000000064-00000000000000c8-01"},
			{key: "TRACEPARENT", val: "00-00000000000000000000000000000065-00000000000000c9-01"},
		}
		_, err = p.Extract(dup)
		assert.ErrorIs(t, err, ErrSpanContextCorrupted)
	})
}

// orderedHeaderCarrier is a minimal TextMapReader that emits key/value pairs
// in a fixed slice order and can legitimately contain a duplicate key,
// mirroring carriers like contrib/IBM/sarama's ProducerMessageCarrier -- unlike
// TextMapCarrier, whose map iteration order is already randomized. It
// deliberately does not implement TextMapWriter, so it always reaches the
// ForeachKey fallback rather than a carrier-specific fast path.
type orderedHeaderCarrier []struct{ key, val string }

func (c orderedHeaderCarrier) ForeachKey(handler func(key, val string) error) error {
	for _, kv := range c {
		if err := handler(kv.key, kv.val); err != nil {
			return err
		}
	}
	return nil
}

// canonicalHTTPHeaders builds an http.Header whose keys are stored in canonical
// MIME case (as net/http delivers server-side), exercising the case-insensitive
// dispatch path that the pre-lowercased TextMapCarrier benchmarks do not.
func canonicalDatadogHeaders() HTTPHeadersCarrier {
	h := http.Header{}
	h.Set(DefaultTraceIDHeader, "1123123132131312313123123")
	h.Set(DefaultParentIDHeader, "1212321131231312312312312")
	h.Set(DefaultPriorityHeader, "-1")
	h.Set(DefaultBaggageHeaderPrefix+"userId", "abc123")
	h.Set("User-Agent", "Go-http-client/1.1")
	h.Set("Accept-Encoding", "gzip")
	h.Set("X-Forwarded-For", "10.0.0.1")
	return HTTPHeadersCarrier(h)
}

func canonicalW3CHeaders() HTTPHeadersCarrier {
	h := http.Header{}
	h.Set(traceparentHeader, "00-00000000000000001111111111111111-2222222222222222-01")
	h.Set(tracestateHeader, "dd=s:2;o:rum;t.dm:-4;t.usr.id:baz64~~,othervendor=t61rcWkgMzE")
	h.Set("User-Agent", "Go-http-client/1.1")
	h.Set("Accept-Encoding", "gzip")
	return HTTPHeadersCarrier(h)
}

// BenchmarkExtractDatadogHTTPHeaders extracts from a canonical-case http.Header
// carrier (unlike BenchmarkExtractDatadog, which uses a pre-lowercased
// TextMapCarrier and so never exercises header-name case folding).
func BenchmarkExtractDatadogHTTPHeaders(b *testing.B) {
	b.Setenv(envPropagationStyleExtract, "datadog")
	propagator := NewPropagator(nil)
	carrier := canonicalDatadogHeaders()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		propagator.Extract(carrier)
	}
}

// BenchmarkExtractW3CHTTPHeaders is the W3C counterpart to
// BenchmarkExtractDatadogHTTPHeaders.
func BenchmarkExtractW3CHTTPHeaders(b *testing.B) {
	b.Setenv(envPropagationStyleExtract, "tracecontext")
	propagator := NewPropagator(nil)
	carrier := canonicalW3CHeaders()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		propagator.Extract(carrier)
	}
}
