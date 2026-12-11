// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/httpmem"
	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/samplernames"

	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const otelHeaderPropagationStyle = "OTEL_PROPAGATORS"

func traceIDFrom64Bits(i uint64) traceID {
	t := traceID{}
	t.SetLower(i)
	t.cacheHex()
	return t
}

func traceIDFrom128Bits(u, l uint64) traceID {
	t := traceID{}
	t.SetLower(l)
	t.SetUpper(u)
	t.cacheHex()
	return t
}

func TestHTTPHeadersCarrierSet(t *testing.T) {
	h := http.Header{}
	c := HTTPHeadersCarrier(h)
	c.Set("A", "x")
	assert.Equal(t, "x", h.Get("A"))
}

func TestHTTPHeadersCarrierForeachKey(t *testing.T) {
	h := http.Header{}
	h.Add("A", "x")
	h.Add("B", "y")
	got := map[string]string{}
	err := HTTPHeadersCarrier(h).ForeachKey(func(k, v string) error {
		got[k] = v
		return nil
	})
	assert := assert.New(t)
	assert.Nil(err)
	assert.Equal("x", h.Get("A"))
	assert.Equal("y", h.Get("B"))
}

func TestHTTPHeadersCarrierForeachKeyError(t *testing.T) {
	want := errors.New("random error")
	h := http.Header{}
	h.Add("A", "x")
	h.Add("B", "y")
	got := HTTPHeadersCarrier(h).ForeachKey(func(k, _ string) error {
		if k == "B" {
			return want
		}
		return nil
	})
	assert.Equal(t, want, got)
}

func TestTextMapCarrierSet(t *testing.T) {
	m := map[string]string{}
	c := TextMapCarrier(m)
	c.Set("a", "b")
	assert.Equal(t, "b", m["a"])
}

func TestTextMapCarrierForeachKey(t *testing.T) {
	want := map[string]string{"A": "x", "B": "y"}
	got := map[string]string{}
	err := TextMapCarrier(want).ForeachKey(func(k, v string) error {
		got[k] = v
		return nil
	})
	assert := assert.New(t)
	assert.Nil(err)
	assert.Equal(got, want)
}

func TestTextMapCarrierForeachKeyError(t *testing.T) {
	m := map[string]string{"A": "x", "B": "y"}
	want := errors.New("random error")
	got := TextMapCarrier(m).ForeachKey(func(_, _ string) error {
		return want
	})
	assert.Equal(t, got, want)
}

func TestTextMapExtractTracestatePropagation(t *testing.T) {
	tests := []struct {
		name, propagationStyle, traceparent string
		onlyExtractFirst                    bool // value of DD_TRACE_PROPAGATION_EXTRACT_FIRST
		wantTracestatePropagation           bool
		conflictingParentID                 bool
	}{
		{
			/*
				With only Datadog propagation set, the tracestate header should
				be ignored, and not propagated to the returned trace context.
			*/
			name:             "datadog-only",
			propagationStyle: "datadog",
			traceparent:      "00-00000000000000000000000000000004-2222222222222222-01",
		},
		{
			/*
				With Datadog, B3, AND w3c propagation set, the tracestate header should
				be propagated to the returned trace context. This test also verifies that
				b3 extraction doesn't override the local context value.
			*/
			name:                      "datadog-b3-w3c",
			propagationStyle:          "datadog,b3,tracecontext",
			traceparent:               "00-00000000000000000000000000000004-2222222222222222-01",
			wantTracestatePropagation: true,
			conflictingParentID:       true,
		},
		{
			/*
				With Datadog AND w3c propagation set, the tracestate header should
				be propagated to the returned trace context.
			*/
			name:                      "datadog-and-w3c",
			propagationStyle:          "datadog,tracecontext",
			traceparent:               "00-00000000000000000000000000000004-2222222222222222-01",
			wantTracestatePropagation: true,
			conflictingParentID:       true,
		},
		{
			/*
				With Datadog AND w3c propagation set, but mismatching trace-ids,
				the tracestate header should be ignored and not propagated to
				the returned trace context.
			*/
			name:             "datadog-and-w3c-mismatching-ids",
			propagationStyle: "datadog,tracecontext",
			traceparent:      "00-00000000000000000000000000000088-2222222222222222-01",
		},
		{
			/*
				With Datadog AND w3c propagation set, but the traceparent is malformed,
				the tracestate header should be ignored and not propagated to
				the returned trace context.
			*/
			name:             "datadog-and-w3c-malformed",
			propagationStyle: "datadog,tracecontext",
			traceparent:      "00-00000000000000000000000000000004-22asdf!2-01",
		},
		{
			/*
				With Datadog AND w3c propagation set, but there is no traceparent,
				the tracestate header should be ignored and not propagated to
				the returned trace context.
			*/
			name:             "datadog-and-w3c-no-traceparent",
			propagationStyle: "datadog,tracecontext",
		},
		{
			/*
				With Datadog AND w3c propagation set, but DD_TRACE_PROPAGATION_EXTRACT_FIRST
				is true, the tracestate header should be ignored and not propagated to
				the returned trace context.
			*/
			name:             "datadog-and-w3c-only-extract-first",
			propagationStyle: "datadog,tracecontext",
			traceparent:      "00-00000000000000000000000000000004-2222222222222222-01",
			onlyExtractFirst: true,
		},
	}
	for _, tc := range tests {
		t.Run("TestTextMapExtractTracestatePropagation-"+tc.name, func(t *testing.T) {
			t.Setenv(envPropagationStyle, tc.propagationStyle)
			if tc.onlyExtractFirst {
				t.Setenv("DD_TRACE_PROPAGATION_EXTRACT_FIRST", "true")
			}
			tracer, err := newTracer()
			defer tracer.Stop()
			assert := assert.New(t)
			assert.NoError(err)
			headers := TextMapCarrier(map[string]string{
				DefaultTraceIDHeader:  "4",
				DefaultParentIDHeader: "1",
				originHeader:          "synthetics",
				b3TraceIDHeader:       "0021dc1807524785",
				traceparentHeader:     tc.traceparent,
				tracestateHeader:      "dd=s:2;o:rum;p:0000000000000001;t.tid:1230000000000000~~,othervendor=t61rcWkgMzE",
			})

			sctx, err := tracer.Extract(headers)
			assert.Nil(err)
			assert.Equal("00000000000000000000000000000004", sctx.traceID.HexEncoded())
			if tc.conflictingParentID == true {
				// tracecontext span id should be used
				assert.Equal(uint64(0x2222222222222222), sctx.spanID)
			} else {
				// should use x-datadog-parent-id, not the id in the tracestate
				assert.Equal(uint64(1), sctx.spanID)
			}
			assert.Equal("synthetics", sctx.origin) // should use x-datadog-origin, not the origin in the tracestate
			if tc.wantTracestatePropagation {
				assert.Equal("0000000000000001", sctx.reparentID)
				assert.Equal("dd=s:0;o:synthetics;p:0000000000000001,othervendor=t61rcWkgMzE", sctx.trace.propagatingTag(tracestateHeader))
			} else if sctx.trace != nil {
				assert.False(sctx.trace.hasPropagatingTag(tracestateHeader))
			}
		})
	}
}

// On the dual-header path (Datadog and W3C headers, same trace ID) the Datadog
// context wins extraction, so the inbound ot= sampling decision parsed onto the
// throwaway W3C context must be carried over. Otherwise re-composition strips it
// and the OTel threshold is lost across the hop.
func TestTextMapExtractDualHeaderPreservesOtel(t *testing.T) {
	t.Setenv(envPropagationStyle, "datadog,tracecontext")
	tracer, err := newTracer()
	defer tracer.Stop()
	assert := assert.New(t)
	assert.NoError(err)

	headers := TextMapCarrier(map[string]string{
		DefaultTraceIDHeader:  "4",
		DefaultParentIDHeader: "1",
		traceparentHeader:     "00-00000000000000000000000000000004-2222222222222222-01",
		tracestateHeader:      "dd=s:1;p:2222222222222222,ot=rv:ef284ace7a91e1;th:e6666666666668,othervendor=t61rcWkgMzE",
	})

	sctx, err := tracer.Extract(headers)
	assert.Nil(err)
	assert.Equal("00000000000000000000000000000004", sctx.traceID.HexEncoded())

	// Inject into a fresh carrier and confirm the inbound ot= survives the hop.
	out := TextMapCarrier(map[string]string{})
	assert.NoError(tracer.Inject(sctx, out))
	assert.Contains(out[tracestateHeader], "ot=rv:ef284ace7a91e1;th:e6666666666668")
	assert.Contains(out[tracestateHeader], "othervendor=t61rcWkgMzE")
}

// OTel defines only rv/th in the `ot=` member today but reserves room for more
// sub-keys. An inherited unknown sub-key must be forwarded verbatim rather than
// dropped, so DD stays transparent to future additions.
func TestTextMapForwardsUnknownOtelSubkeys(t *testing.T) {
	t.Setenv(envPropagationStyle, "tracecontext")
	tracer, err := newTracer()
	defer tracer.Stop()
	assert := assert.New(t)
	assert.NoError(err)

	headers := TextMapCarrier(map[string]string{
		traceparentHeader: "00-00000000000000000000000000000004-2222222222222222-01",
		tracestateHeader:  "dd=s:1;p:2222222222222222,ot=rv:ef284ace7a91e1;th:e6666666666668;foo:bar",
	})

	sctx, err := tracer.Extract(headers)
	assert.Nil(err)

	out := TextMapCarrier(map[string]string{})
	assert.NoError(tracer.Inject(sctx, out))
	assert.Contains(out[tracestateHeader], "ot=rv:ef284ace7a91e1;th:e6666666666668;foo:bar")
}

func TestTextMapPropagatorErrors(t *testing.T) {
	t.Setenv(envPropagationStyleExtract, "datadog")
	propagator := NewPropagator(nil)
	assert := assert.New(t)

	err := propagator.Inject(&SpanContext{}, 2)
	assert.Equal(ErrInvalidCarrier, err)
	err = propagator.Inject(nil, TextMapCarrier(map[string]string{}))
	assert.Equal(ErrInvalidSpanContext, err)
	err = propagator.Inject(&SpanContext{}, TextMapCarrier(map[string]string{}))
	assert.Equal(ErrInvalidSpanContext, err) // no traceID and spanID
	err = propagator.Inject(&SpanContext{traceID: traceIDFrom64Bits(1)}, TextMapCarrier(map[string]string{}))
	assert.Equal(ErrInvalidSpanContext, err) // no spanID

	_, err = propagator.Extract(2)
	assert.Equal(ErrInvalidCarrier, err)

	_, err = propagator.Extract(TextMapCarrier(map[string]string{
		DefaultTraceIDHeader:  "1",
		DefaultParentIDHeader: "A",
	}))
	assert.Equal(ErrSpanContextCorrupted, err)

	_, err = propagator.Extract(TextMapCarrier(map[string]string{
		DefaultTraceIDHeader:  "A",
		DefaultParentIDHeader: "2",
	}))
	assert.Equal(ErrSpanContextCorrupted, err)

	_, err = propagator.Extract(TextMapCarrier(map[string]string{
		DefaultTraceIDHeader:  "0",
		DefaultParentIDHeader: "0",
	}))
	assert.Equal(ErrSpanContextNotFound, err)

	_, err = propagator.Extract(TextMapCarrier(map[string]string{
		DefaultTraceIDHeader:  "3",
		DefaultParentIDHeader: "0",
	}))
	assert.Equal(ErrSpanContextNotFound, err)
}

func TestTextMapPropagatorInjectHeader(t *testing.T) {
	assert := assert.New(t)

	propagator := NewPropagator(&PropagatorConfig{
		BaggagePrefix: "bg-",
		TraceHeader:   "tid",
		ParentHeader:  "pid",
	})
	tracer, err := newTracer(WithPropagator(propagator))
	defer tracer.Stop()
	assert.NoError(err)

	root := tracer.StartSpan("web.request")
	root.SetBaggageItem("item", "x")
	root.setSamplingPriority(ext.PriorityAutoReject, samplernames.Default)
	ctx := root.Context()
	headers := http.Header{}

	carrier := HTTPHeadersCarrier(headers)
	err = tracer.Inject(ctx, carrier)
	assert.Nil(err)

	tid := strconv.FormatUint(root.traceID, 10)
	pid := strconv.FormatUint(root.spanID, 10)

	assert.Equal(headers.Get("tid"), tid)
	assert.Equal(headers.Get("pid"), pid)
	assert.Equal(headers.Get("bg-item"), "x")
	assert.Equal(headers.Get(DefaultPriorityHeader), "0")
}

func TestTextMapPropagatorOrigin(t *testing.T) {
	t.Setenv(envPropagationStyleExtract, "datadog")
	t.Setenv(envPropagationStyleInject, "datadog")
	src := TextMapCarrier(map[string]string{
		originHeader:          "synthetics",
		DefaultTraceIDHeader:  "1",
		DefaultParentIDHeader: "1",
	})
	tracer, err := newTracer()
	defer tracer.Stop()
	assert.NoError(t, err)
	ctx, err := tracer.Extract(src)
	if err != nil {
		t.Fatal(err)
	}
	if ctx.origin != "synthetics" {
		t.Fatalf("didn't propagate origin, got: %q", ctx.origin)
	}
	dst := map[string]string{}
	if err := tracer.Inject(ctx, TextMapCarrier(dst)); err != nil {
		t.Fatal(err)
	}
	if dst[originHeader] != "synthetics" {
		t.Fatal("didn't inject header")
	}
}

func TestTextMapPropagatorTraceTagsWithPriority(t *testing.T) {
	t.Setenv(envPropagationStyleExtract, "datadog")
	t.Setenv(envPropagationStyleInject, "datadog")
	src := TextMapCarrier(map[string]string{
		DefaultPriorityHeader: "1",
		DefaultTraceIDHeader:  "1",
		DefaultParentIDHeader: "1",
		traceTagsHeader:       "hello=world=,_dd.p.dm=934086a6-4",
	})
	tracer, err := newTracer()
	defer tracer.Stop()
	assert.NoError(t, err)
	ctx, err := tracer.Extract(src)
	assert.Nil(t, err)
	child := tracer.StartSpan("test", ChildOf(ctx))
	childSpanID := child.Context().spanID
	assert.Equal(t, "world=", ctx.trace.propagatingTag("hello"))
	assert.Equal(t, "934086a6-4", ctx.trace.propagatingTag("_dd.p.dm"))
	dst := map[string]string{}
	err = tracer.Inject(child.Context(), TextMapCarrier(dst))
	assert.Nil(t, err)
	assert.Len(t, dst, 4)
	assert.Equal(t, strconv.Itoa(int(childSpanID)), dst["x-datadog-parent-id"])
	assert.Equal(t, "1", dst["x-datadog-trace-id"])
	assert.Equal(t, "1", dst["x-datadog-sampling-priority"])
	assertTraceTags(t, "hello=world=,_dd.p.dm=934086a6-4", dst["x-datadog-tags"])
}

func TestTextMapPropagatorTraceTagsWithoutPriority(t *testing.T) {
	t.Setenv(envPropagationStyleExtract, "datadog")
	t.Setenv(envPropagationStyleInject, "datadog")
	src := TextMapCarrier(map[string]string{
		DefaultTraceIDHeader:  "1",
		DefaultParentIDHeader: "1",
		traceTagsHeader:       "hello=world,_dd.p.dm=934086a6-4",
	})
	tracer, err := newTracer()
	defer tracer.Stop()
	assert.NoError(t, err)
	ctx, err := tracer.Extract(src)
	assert.Nil(t, err)
	child := tracer.StartSpan("test", ChildOf(ctx))
	childSpanID := child.Context().spanID
	assert.Equal(t, "world", ctx.trace.propagatingTag("hello"))
	assert.Equal(t, "-1", ctx.trace.propagatingTag("_dd.p.dm"))
	dst := map[string]string{}
	err = tracer.Inject(child.Context(), TextMapCarrier(dst))
	assert.Nil(t, err)
	assert.Len(t, dst, 4)
	assert.Equal(t, strconv.Itoa(int(childSpanID)), dst["x-datadog-parent-id"])
	assert.Equal(t, "1", dst["x-datadog-trace-id"])
	assert.Equal(t, "1", dst["x-datadog-sampling-priority"])
	assertTraceTags(t, "hello=world,_dd.p.dm=-1", dst["x-datadog-tags"])
}

func TestExtractOriginSynthetics(t *testing.T) {
	t.Setenv(envPropagationStyleExtract, "datadog")
	src := TextMapCarrier(map[string]string{
		originHeader:          "synthetics",
		DefaultTraceIDHeader:  "3",
		DefaultParentIDHeader: "0",
	})
	tracer, err := newTracer()
	defer tracer.Stop()
	assert.NoError(t, err)
	ctx, err := tracer.Extract(src)
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, ctx.spanID, uint64(0))
	assert.Equal(t, ctx.traceID.Lower(), uint64(3))
	assert.Equal(t, ctx.origin, "synthetics")
}

func Test257CharacterDDTracestateLengh(t *testing.T) {
	t.Setenv(envPropagationStyle, "tracecontext")

	tracer, err := newTracer()
	require.NoError(t, err)
	defer tracer.Stop()
	assert := assert.New(t)
	root := tracer.StartSpan("web.request")
	root.SetTag(ext.ManualKeep, true)
	ctx := root.Context()
	ctx.origin = "rum"
	ctx.traceID = traceIDFrom64Bits(1)
	ctx.spanID = 2
	ctx.trace.replacePropagatingTags(map[string]string{
		"tracestate": "valid_vendor=a:1",
	})
	// need to create a tracestate where the dd portion will be 257 chars long
	// we currently have:
	// 3 chars ->  dd=
	// 4 chars ->  s:2;
	// 6 chars ->  o:rum;
	// 13 in total - so 244 characters left
	// shortest propagated key/val is `t.a:0` 5 chars
	// plus 1 for the `;` between tags
	// so 19 including a propagated tag, leaving 238 chars to hit 257
	// acount for the t._:0 characters, leaves us with 234 characters for the key
	// this will give us a tracestate 257 characters long
	// note that there is no ending `;`
	longKey := strings.Repeat("a", 234) // 234 is correct num for 257
	shortKey := "a"

	ctx.trace.setPropagatingTag("_dd.p."+shortKey, "0")
	ctx.trace.setPropagatingTag("_dd.p."+longKey, "0")

	headers := TextMapCarrier(map[string]string{})
	err = tracer.Inject(ctx, headers)
	assert.Nil(err)
	assert.Contains(headers[tracestateHeader], "valid_vendor=a:1")
	// iterating through propagatingTags map doesn't guarantee order in tracestate header
	ddTag, _, _ := strings.Cut(headers[tracestateHeader], ",")
	assert.Contains(ddTag, "s:2")
	assert.Regexp(regexp.MustCompile(`dd=[\w:,]+`), ddTag)
	assert.LessOrEqual(len(ddTag), tracestateDDMaxSize) // one of the propagated tags will not be propagated
}

func TestExtractTracestateDropsOversizedDD(t *testing.T) {
	t.Setenv(envPropagationStyle, "tracecontext")
	tracer, err := newTracer()
	require.NoError(t, err)
	defer tracer.Stop()

	// Build a dd= entry that exceeds tracestateDDMaxSize.
	ddEntry := "dd=s:1;o:rum;p:0000000000000001;t.foo:" + strings.Repeat("a", tracestateDDMaxSize)
	require.Greater(t, len(ddEntry), tracestateDDMaxSize)
	rawTracestate := ddEntry + ",vendor1=v1,vendor2=v2"

	headers := TextMapCarrier(map[string]string{
		traceparentHeader: "00-00000000000000000000000000000004-2222222222222222-01",
		tracestateHeader:  rawTracestate,
	})
	sctx, err := tracer.Extract(headers)
	require.NoError(t, err)

	// Oversized dd entry must not appear in the stored propagating tag.
	stored := sctx.trace.propagatingTag(tracestateHeader)
	assert.NotContains(t, stored, "dd=")
	assert.Contains(t, stored, "vendor1=v1")
	assert.Contains(t, stored, "vendor2=v2")
	// dd entry was not parsed, so its origin/reparentID were not extracted.
	assert.Empty(t, sctx.origin)
	assert.Empty(t, sctx.reparentID)
	// And no _dd.p.foo propagating tag was created from t.foo.
	assert.False(t, sctx.trace.hasPropagatingTag("_dd.p.foo"))
}

func TestExtractTracestateKeepsDDAtBoundary(t *testing.T) {
	t.Setenv(envPropagationStyle, "tracecontext")
	tracer, err := newTracer()
	require.NoError(t, err)
	defer tracer.Stop()

	// dd= entry exactly at the limit should be kept and parsed.
	prefix := "dd=s:1;t.foo:"
	ddEntry := prefix + strings.Repeat("a", tracestateDDMaxSize-len(prefix))
	require.Equal(t, tracestateDDMaxSize, len(ddEntry))

	headers := TextMapCarrier(map[string]string{
		traceparentHeader: "00-00000000000000000000000000000004-2222222222222222-01",
		tracestateHeader:  ddEntry + ",vendor1=v1",
	})
	sctx, err := tracer.Extract(headers)
	require.NoError(t, err)

	stored := sctx.trace.propagatingTag(tracestateHeader)
	assert.Contains(t, stored, "dd=")
	assert.Contains(t, stored, "vendor1=v1")
	assert.True(t, sctx.trace.hasPropagatingTag("_dd.p.foo"))
}

func TestExtractTracestateDropsOversizedOT(t *testing.T) {
	t.Setenv(envPropagationStyle, "tracecontext")
	tracer, err := newTracer()
	require.NoError(t, err)
	defer tracer.Stop()

	// Build an ot= entry whose value is one character over the limit.
	prefix := "ot=rv:ef284ace7a91e1;th:8;zz:"
	otEntry := prefix + strings.Repeat("a", tracestateOTValueMaxSize+1-len(strings.TrimPrefix(prefix, "ot=")))
	require.Equal(t, tracestateOTValueMaxSize+1, len(strings.TrimPrefix(otEntry, "ot=")))

	headers := TextMapCarrier(map[string]string{
		traceparentHeader: "00-00000000000000000000000000000004-2222222222222222-01",
		tracestateHeader:  "dd=s:1," + otEntry + ",vendor1=v1",
	})
	sctx, err := tracer.Extract(headers)
	require.NoError(t, err)

	// The oversized ot= is treated as absent: nothing inherited from it.
	rv, th, unknown := sctx.trace.otelTracestate()
	assert.Nil(t, rv)
	assert.Nil(t, th)
	assert.Empty(t, unknown)
	assert.Nil(t, sctx.trace.otel)

	// It is stripped from the stored tag, other members are kept.
	stored := sctx.trace.propagatingTag(tracestateHeader)
	assert.NotContains(t, stored, "ot=")
	assert.Contains(t, stored, "dd=")
	assert.Contains(t, stored, "vendor1=v1")

	// And it is not re-emitted by an inject that reuses the cached tag.
	assert.NotContains(t, injectTracestate(t, sctx), "ot=")
}

func TestExtractTracestateKeepsOTAtBoundary(t *testing.T) {
	t.Setenv(envPropagationStyle, "tracecontext")
	tracer, err := newTracer()
	require.NoError(t, err)
	defer tracer.Stop()

	// ot= entry whose value is exactly at the limit (key excluded) should be
	// kept and parsed.
	prefix := "ot=rv:ef284ace7a91e1;th:8;zz:"
	otEntry := prefix + strings.Repeat("a", tracestateOTValueMaxSize-len(strings.TrimPrefix(prefix, "ot=")))
	require.Equal(t, tracestateOTValueMaxSize, len(strings.TrimPrefix(otEntry, "ot=")))

	headers := TextMapCarrier(map[string]string{
		traceparentHeader: "00-00000000000000000000000000000004-2222222222222222-01",
		tracestateHeader:  "dd=s:1," + otEntry + ",vendor1=v1",
	})
	sctx, err := tracer.Extract(headers)
	require.NoError(t, err)

	rv, th, _ := sctx.trace.otelTracestate()
	require.NotNil(t, rv)
	require.NotNil(t, th)
	assert.Equal(t, uint64(0xef284ace7a91e1), *rv)
	assert.Equal(t, uint64(0x80000000000000), *th)

	stored := sctx.trace.propagatingTag(tracestateHeader)
	assert.Contains(t, stored, otEntry)
	assert.Contains(t, stored, "vendor1=v1")
}

func TestExtractTracestateDropsOversizedOTWithWhitespace(t *testing.T) {
	t.Setenv(envPropagationStyle, "tracecontext")
	tracer, err := newTracer()
	require.NoError(t, err)
	defer tracer.Stop()

	otEntry := "ot=rv:ef284ace7a91e1;th:8;zz:" + strings.Repeat("a", tracestateOTValueMaxSize)
	headers := TextMapCarrier(map[string]string{
		traceparentHeader: "00-00000000000000000000000000000004-2222222222222222-01",
		// Optional whitespace around the oversized member.
		tracestateHeader: "dd=s:1,\t " + otEntry + " \t,vendor1=v1",
	})
	sctx, err := tracer.Extract(headers)
	require.NoError(t, err)

	assert.Nil(t, sctx.trace.otel)
	stored := sctx.trace.propagatingTag(tracestateHeader)
	assert.NotContains(t, stored, "ot=")
	assert.Contains(t, stored, "vendor1=v1")
}

func TestExtractTracestateOversizedOTNotInSpanLink(t *testing.T) {
	t.Setenv(envPropagationStyle, "tracecontext")
	t.Setenv(envPropagationBehaviorExtract, "restart")
	tracer, err := newTracer()
	require.NoError(t, err)
	defer tracer.Stop()

	otEntry := "ot=rv:ef284ace7a91e1;th:8;zz:" + strings.Repeat("a", tracestateOTValueMaxSize)
	headers := TextMapCarrier(map[string]string{
		traceparentHeader: "00-00000000000000000000000000000004-2222222222222222-01",
		tracestateHeader:  "dd=s:1," + otEntry + ",vendor1=v1",
	})
	sctx, err := tracer.Extract(headers)
	require.NoError(t, err)

	links := sctx.SpanLinks()
	require.Len(t, links, 1)
	assert.NotContains(t, links[0].Tracestate, "ot=")
	assert.Contains(t, links[0].Tracestate, "vendor1=v1")
}

func TestExtractTracestateDropsOversizedDDWithWhitespace(t *testing.T) {
	t.Setenv(envPropagationStyle, "tracecontext")
	tracer, err := newTracer()
	require.NoError(t, err)
	defer tracer.Stop()

	// Same as the basic oversized-dd case but with leading OWS on the dd entry.
	// W3C list-member parsing allows surrounding whitespace, so the prefix and
	// length check must trim each entry before evaluating it.
	ddEntry := " dd=s:1;o:rum;p:0000000000000001;t.foo:" + strings.Repeat("a", tracestateDDMaxSize)
	rawTracestate := "vendor1=v1," + ddEntry + ",vendor2=v2"

	headers := TextMapCarrier(map[string]string{
		traceparentHeader: "00-00000000000000000000000000000004-2222222222222222-01",
		tracestateHeader:  rawTracestate,
	})
	sctx, err := tracer.Extract(headers)
	require.NoError(t, err)

	stored := sctx.trace.propagatingTag(tracestateHeader)
	assert.NotContains(t, stored, "dd=")
	assert.Contains(t, stored, "vendor1=v1")
	assert.Contains(t, stored, "vendor2=v2")
	assert.Empty(t, sctx.origin)
	assert.False(t, sctx.trace.hasPropagatingTag("_dd.p.foo"))
}

func TestTextMapPropagator(t *testing.T) {
	bigMap := make(map[string]string)
	for i := range 100 {
		bigMap[fmt.Sprintf("someKey%d", i)] = fmt.Sprintf("someValue%d", i)
	}
	tests := []struct {
		name, injectStyle          string
		tags                       map[string]string
		xDatadogTagsHeader, errStr string
	}{
		{
			name:        "InjectTooManyTags",
			injectStyle: "datadog",
			tags:        bigMap,
			errStr:      "inject_max_size",
		}, {
			name:               "InvalidComma",
			injectStyle:        "datadog",
			tags:               map[string]string{"_dd.p.hello1": "world", "_dd.p.hello2": "malformed,"},
			xDatadogTagsHeader: "_dd.p.dm=-1,_dd.p.hello1=world",
			errStr:             "encoding_error",
		}, {
			name:               "InvalidChar",
			injectStyle:        "datadog",
			tags:               map[string]string{"_dd.p.hello": "ÜwÜ"},
			xDatadogTagsHeader: "_dd.p.dm=-1",
			errStr:             "encoding_error",
		}, {
			name:               "Tracestate-Datadog",
			injectStyle:        "datadog",
			tags:               map[string]string{"_dd.p.hello1": "world", tracestateHeader: "shouldbe=ignored"},
			xDatadogTagsHeader: "_dd.p.dm=-1,_dd.p.hello1=world",
		}, {
			name:               "Traceparent-Datadog",
			injectStyle:        "datadog",
			tags:               map[string]string{"_dd.p.hello1": "world", traceparentHeader: "00-00000000000000001111111111111111-2222222222222222-01"},
			xDatadogTagsHeader: "_dd.p.dm=-1,_dd.p.hello1=world",
		}, {
			name:               "Tracestate-Datadog",
			injectStyle:        "datadog,tracecontext",
			tags:               map[string]string{"_dd.p.hello1": "world", tracestateHeader: "shouldbe=kept"},
			xDatadogTagsHeader: "_dd.p.dm=-1,_dd.p.hello1=world",
		},
	}
	for _, tc := range tests {
		t.Run("Inject-"+tc.name, func(t *testing.T) {
			t.Setenv(envPropagationStyleInject, tc.injectStyle)
			tracer, err := newTracer()
			defer tracer.Stop()
			assert.NoError(t, err)
			setGlobalTracer(tracer)
			child := tracer.StartSpan("test")
			for k, v := range tc.tags {
				child.Context().trace.setPropagatingTag(k, v)
			}
			childSpanID := child.Context().spanID
			dst := map[string]string{}
			err = tracer.Inject(child.Context(), TextMapCarrier(dst))
			assert.Nil(t, err)
			ddHeadersLen := 3 // x-datadog-parent-id, x-datadog-trace-id, x-datadog-sampling-priority
			if tc.xDatadogTagsHeader != "" {
				ddHeadersLen++ // x-datadog-tags
			}
			if strings.Contains(tc.injectStyle, "tracecontext") {
				ddHeadersLen += 2 // tracestate, traceparent
			}
			assert.Len(t, dst, ddHeadersLen) // ensure that no extra headers exist that shouldn't
			assert.Equal(t, strconv.Itoa(int(childSpanID)), dst["x-datadog-parent-id"])
			assert.Equal(t, strconv.Itoa(int(childSpanID)), dst["x-datadog-trace-id"])
			assert.Equal(t, "1", dst["x-datadog-sampling-priority"])
			if tc.xDatadogTagsHeader != "" {
				tc.xDatadogTagsHeader += ",_dd.p.tid=" + child.Context().TraceID()[:16]
			}
			assertTraceTags(t, tc.xDatadogTagsHeader, dst["x-datadog-tags"])
			if strings.Contains(tc.injectStyle, "tracecontext") {
				// other unit tests check the value of these W3C headers, so just make sure they're present
				assert.NotEmpty(t, dst[tracestateHeader])
				assert.NotEmpty(t, dst[traceparentHeader])
			}
			assert.Equal(t, tc.errStr, child.Context().trace.tags["_dd.propagation_error"])
		})
	}
	t.Run("Extract-InvalidTraceTagsHeader", func(t *testing.T) {
		t.Setenv(envPropagationStyleExtract, "datadog")
		src := TextMapCarrier(map[string]string{
			DefaultTraceIDHeader:  "1",
			DefaultParentIDHeader: "1",
			traceTagsHeader:       "hello=world,=", // invalid value
		})
		tracer, err := newTracer()
		defer tracer.Stop()
		assert.NoError(t, err)
		ctx, err := tracer.Extract(src)
		assert.Nil(t, err)
		assert.Equal(t, "decoding_error", ctx.trace.tags["_dd.propagation_error"])
	})

	t.Run("Extract-TooManyTags", func(t *testing.T) {
		t.Setenv(envPropagationStyleExtract, "datadog")
		src := TextMapCarrier(map[string]string{
			DefaultTraceIDHeader:  "1",
			DefaultParentIDHeader: "1",
			traceTagsHeader:       fmt.Sprintf("%s", bigMap),
		})
		tracer, err := newTracer()
		defer tracer.Stop()
		assert.NoError(t, err)
		ctx, err := tracer.Extract(src)
		assert.Nil(t, err)
		assert.Equal(t, "extract_max_size", ctx.trace.tags["_dd.propagation_error"])
	})

	t.Run("InjectExtract", func(t *testing.T) {
		old := traceID128BitEnabled.Swap(true)
		defer func(v bool) { traceID128BitEnabled.Store(v) }(old)
		t.Setenv(envPropagationStyleExtract, "datadog")
		t.Setenv(envPropagationStyleInject, "datadog")
		propagator := NewPropagator(&PropagatorConfig{
			BaggagePrefix:    "bg-",
			TraceHeader:      "tid",
			ParentHeader:     "pid",
			MaxTagsHeaderLen: internalconfig.DefaultMaxTagsHeaderLen,
		})
		tracer, err := newTracer(WithPropagator(propagator))
		defer tracer.Stop()
		assert.NoError(t, err)
		root := tracer.StartSpan("web.request")
		root.SetTag(ext.ManualDrop, true)
		root.SetBaggageItem("item", "x")
		ctx := root.Context()
		headers := TextMapCarrier(map[string]string{})
		err = tracer.Inject(ctx, headers)

		assert := assert.New(t)
		assert.Nil(err)

		xctx, err := tracer.Extract(headers)
		assert.Nil(err)
		assert.Equal(xctx.traceID.HexEncoded(), ctx.traceID.HexEncoded())
		assert.Equal(xctx.spanID, ctx.spanID)
		assert.Equal(xctx.baggage, ctx.baggage)
		assert.Equal(xctx.trace.priority.Load(), ctx.trace.priority.Load())
	})
}

func TestExtractTraceTagsHeaderUsesMaxTagsHeaderLen(t *testing.T) {
	t.Setenv(envPropagationStyleExtract, "datadog")
	const customMax = 200
	propagator := NewPropagator(&PropagatorConfig{
		MaxTagsHeaderLen: customMax,
	})

	// Header is longer than the configured cap but shorter than the previous
	// hardcoded 512 cap, to confirm extract now honors the configured maxLen.
	tags := "_dd.p.k=" + strings.Repeat("a", customMax)
	require.Greater(t, len(tags), customMax)
	require.Less(t, len(tags), 512)

	src := TextMapCarrier(map[string]string{
		DefaultTraceIDHeader:  "1",
		DefaultParentIDHeader: "1",
		traceTagsHeader:       tags,
	})
	ctx, err := propagator.Extract(src)
	require.NoError(t, err)
	assert.Equal(t, "extract_max_size", ctx.trace.tags["_dd.propagation_error"])
}

func TestExtractTraceTagsHeaderDisabled(t *testing.T) {
	t.Setenv(envPropagationStyleExtract, "datadog")
	propagator := NewPropagator(&PropagatorConfig{
		MaxTagsHeaderLen: 0, // disable, mirroring inject
	})

	src := TextMapCarrier(map[string]string{
		DefaultTraceIDHeader:  "1",
		DefaultParentIDHeader: "1",
		traceTagsHeader:       "_dd.p.k=v",
	})
	ctx, err := propagator.Extract(src)
	require.NoError(t, err)
	// Disabled extract: no propagating tags, no error tag.
	_, hasErr := ctx.trace.tags["_dd.propagation_error"]
	assert.False(t, hasErr)
	assert.Zero(t, ctx.trace.propagatingTagsLen())
}

func TestEnvVars(t *testing.T) {
	var testEnvs []map[string]string

	s, c := httpmem.ServerAndClient(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(404)
	}))
	defer s.Close()

	t.Run("b3/b3multi inject", func(t *testing.T) {
		testEnvs = []map[string]string{
			{envPropagationStyleInject: "b3"},
			{envPropagationStyle: "b3"},
			{otelHeaderPropagationStyle: "b3multi"},
			{envPropagationStyleInject: "b3multi", envPropagationStyle: "none" /* none should have no affect */},
		}
		for _, testEnv := range testEnvs {
			for k, v := range testEnv {
				t.Setenv(k, v)
			}
			var tests = []struct {
				tid    traceID
				spanID uint64
				out    map[string]string
			}{
				{
					tid:    traceIDFrom128Bits(9863134987902842, 1412508178991881),
					spanID: 1842642739201064,
					out: map[string]string{
						b3TraceIDHeader: "00230a7811535f7a000504ab30404b09",
						b3SpanIDHeader:  "00068bdfb1eb0428",
					},
				},
				{
					tid:    traceIDFrom64Bits(1412508178991881),
					spanID: 1842642739201064,
					out: map[string]string{
						b3TraceIDHeader: "000504ab30404b09",
						b3SpanIDHeader:  "00068bdfb1eb0428",
					},
				},
				{
					tid:    traceIDFrom64Bits(9530669991610245),
					spanID: 9455715668862222,
					out: map[string]string{
						b3TraceIDHeader: "0021dc1807524785",
						b3SpanIDHeader:  "002197ec5d8a250e",
					},
				},
				{
					tid:    traceIDFrom128Bits(1, 1),
					spanID: 1,
					out: map[string]string{
						b3TraceIDHeader: "00000000000000010000000000000001",
						b3SpanIDHeader:  "0000000000000001",
					},
				},
			}
			for _, test := range tests {
				t.Run(fmt.Sprintf("inject with env=%q", testEnv), func(t *testing.T) {
					tracer, err := newTracer(WithHTTPClient(c), withStatsdClient(&statsd.NoOpClientDirect{}))
					defer tracer.Stop()
					assert.NoError(t, err)
					root := tracer.StartSpan("web.request")
					ctx := root.Context()
					ctx.traceID = test.tid
					ctx.spanID = test.spanID
					headers := TextMapCarrier(map[string]string{})
					err = tracer.Inject(ctx, headers)

					assert := assert.New(t)
					assert.Nil(err)
					assert.Equal(test.out[b3TraceIDHeader], headers[b3TraceIDHeader])
					assert.Equal(test.out[b3SpanIDHeader], headers[b3SpanIDHeader])
				})
			}
		}
	})

	t.Run("b3/b3multi extract", func(t *testing.T) {
		testEnvs = []map[string]string{
			{envPropagationStyleExtract: "b3"},
			{envPropagationStyle: "b3,none" /* none should have no affect */},
			{otelHeaderPropagationStyle: "b3multi"},
			{envPropagationStyleExtract: "b3multi", envPropagationStyle: "none" /* none should have no affect */},
		}
		for _, testEnv := range testEnvs {
			for k, v := range testEnv {
				t.Setenv(k, v)
			}
			var tests = []struct {
				in  TextMapCarrier
				tid traceID
				sid uint64
			}{
				{
					TextMapCarrier{
						b3TraceIDHeader: "1",
						b3SpanIDHeader:  "1",
					},
					traceIDFrom64Bits(1),
					1,
				},
				{
					TextMapCarrier{
						b3TraceIDHeader: "20000000000000001",
						b3SpanIDHeader:  "1",
					},
					traceIDFrom128Bits(2, 1),
					1,
				},
				{
					TextMapCarrier{
						b3TraceIDHeader: "feeb0599801f4700",
						b3SpanIDHeader:  "f8f5c76089ad8da5",
					},
					traceIDFrom64Bits(18368781661998368512),
					17939463908140879269,
				},
				{
					TextMapCarrier{
						b3TraceIDHeader: "feeb0599801f4700a21ba1551789e3f5",
						b3SpanIDHeader:  "a1eb5bf36e56e50e",
					},
					traceIDFrom128Bits(18368781661998368512, 11681107445354718197),
					11667520360719770894,
				},
			}
			for _, test := range tests {
				t.Run(fmt.Sprintf("extract with env=%q", testEnv), func(t *testing.T) {
					tracer, err := newTracer(WithHTTPClient(c), withStatsdClient(&statsd.NoOpClientDirect{}))
					defer tracer.Stop()
					assert := assert.New(t)
					assert.NoError(err)
					ctx, err := tracer.Extract(test.in)
					assert.Nil(err)
					assert.Equal(test.tid.value, ctx.traceID.value)
					assert.Equal(test.sid, ctx.spanID)
				})
			}
		}
	})

	t.Run("b3/b3multi extract invalid", func(t *testing.T) {
		testEnvs = []map[string]string{
			{envPropagationStyleExtract: "b3"},
			{envPropagationStyle: "b3,none" /* none should have no affect */},
			{otelHeaderPropagationStyle: "b3multi"},
			{envPropagationStyleExtract: "b3multi", envPropagationStyle: "none" /* none should have no affect */},
		}
		for _, testEnv := range testEnvs {
			for k, v := range testEnv {
				t.Setenv(k, v)
			}
			var tests = []struct {
				in TextMapCarrier
			}{
				{
					TextMapCarrier{
						b3TraceIDHeader: "0",
						b3SpanIDHeader:  "0",
					},
				},
			}
			for _, tc := range tests {
				t.Run(fmt.Sprintf("extract with env=%q", testEnv), func(t *testing.T) {
					tracer, err := newTracer(WithHTTPClient(c), withStatsdClient(&statsd.NoOpClientDirect{}))
					defer tracer.Stop()
					assert := assert.New(t)
					assert.NoError(err)
					_, err = tracer.Extract(tc.in)
					assert.NotNil(err)
				})
			}
		}
	})

	t.Run("b3 single header extract", func(t *testing.T) {
		testEnvs = []map[string]string{
			{envPropagationStyleExtract: "B3 single header"},
			{envPropagationStyle: "B3 single header,none" /* none should have no affect */},
			{otelHeaderPropagationStyle: "b3"},
		}
		for _, testEnv := range testEnvs {
			for k, v := range testEnv {
				t.Setenv(k, v)
			}
			var tests = []struct {
				in         TextMapCarrier
				traceID128 string
				out        []uint64 // contains [<trace_id>, <span_id>, <sampling_decision>]
			}{
				{
					TextMapCarrier{
						b3SingleHeader: "1-2",
					},
					"",
					[]uint64{1, 2},
				},
				{
					TextMapCarrier{
						b3SingleHeader: "feeb0599801f4700-f8f5c76089ad8da5-1",
					},
					"",
					[]uint64{18368781661998368512, 17939463908140879269, 1},
				},
				{
					TextMapCarrier{
						b3SingleHeader: "6e96719ded9c1864a21ba1551789e3f5-a1eb5bf36e56e50e-0",
					},
					"",
					[]uint64{11681107445354718197, 11667520360719770894, 0},
				},
				{
					TextMapCarrier{
						b3SingleHeader: "6e96719ded9c1864a21ba1551789e3f5-a1eb5bf36e56e50e-d",
					},
					"",
					[]uint64{11681107445354718197, 11667520360719770894, 1},
				},
			}
			for _, tc := range tests {
				t.Run(fmt.Sprintf("extract with env=%q", testEnv), func(t *testing.T) {
					tracer, err := newTracer(WithHTTPClient(c), withStatsdClient(&statsd.NoOpClientDirect{}))
					defer tracer.Stop()
					assert := assert.New(t)
					assert.NoError(err)
					ctx, err := tracer.Extract(tc.in)
					require.Nil(t, err)

					assert.Equal(tc.out[0], ctx.traceID.Lower())
					assert.Equal(tc.out[1], ctx.spanID)
					// assert.Equal(tc.traceID128, id128FromSpan(assert, ctx)) // add when 128-bit trace id support is enabled
					if len(tc.out) > 2 {
						require.NotNil(t, ctx.trace)
						assert.Equal(float64(tc.out[2]), *ctx.trace.priority.Load())
					}
				})
			}
		}
	})

	t.Run("b3 single header inject", func(t *testing.T) {
		t.Setenv(envPropagationStyleInject, "b3 single header")
		var tests = []struct {
			in  []uint64 // contains [<trace_id_lower_bits>, <span_id>, <sampling_decision>]
			out string
		}{
			{
				[]uint64{18368781661998368512, 17939463908140879269, 1},
				"feeb0599801f4700-f8f5c76089ad8da5-1",
			},
			{
				[]uint64{11681107445354718197, 11667520360719770894, 0},
				"a21ba1551789e3f5-a1eb5bf36e56e50e-0",
			},
		}
		for i, tc := range tests {
			t.Run(fmt.Sprintf("b3 single header inject #%d", i), func(t *testing.T) {
				tracer, err := newTracer(WithHTTPClient(c), withStatsdClient(&statsd.NoOpClientDirect{}))
				defer tracer.Stop()
				assert.NoError(t, err)
				root := tracer.StartSpan("myrequest")
				ctx := root.Context()
				ctx.traceID = traceIDFrom64Bits(tc.in[0])
				ctx.spanID = tc.in[1]
				ctx.setSamplingPriority(int(tc.in[2]), samplernames.Unknown)
				headers := TextMapCarrier(map[string]string{})
				err = tracer.Inject(ctx, headers)
				require.Nil(t, err)
				assert.Equal(t, tc.out, headers[b3SingleHeader])
			})
		}
	})

	t.Run("datadog inject", func(t *testing.T) {
		testEnvs = []map[string]string{
			{envPropagationStyleInject: "datadog"},
			{envPropagationStyle: "datadog"},
			{otelHeaderPropagationStyle: "datadog"},
			{envPropagationStyleInject: "datadog", envPropagationStyle: "none" /* none should have no affect */},
		}

		for _, testEnv := range testEnvs {
			for k, v := range testEnv {
				t.Setenv(k, v)
			}
			var tests = []struct {
				in  []uint64 // contains [<trace_id_lower_bits>, <span_id>]
				out map[string]string
			}{
				{
					[]uint64{1412508178991881, 1842642739201064},
					map[string]string{
						b3TraceIDHeader: "000504ab30404b09",
						b3SpanIDHeader:  "00068bdfb1eb0428",
					},
				},
				{
					[]uint64{9530669991610245, 9455715668862222},
					map[string]string{
						b3TraceIDHeader: "0021dc1807524785",
						b3SpanIDHeader:  "002197ec5d8a250e",
					},
				},
				{
					[]uint64{1, 1},
					map[string]string{
						b3TraceIDHeader: "0000000000000001",
						b3SpanIDHeader:  "0000000000000001",
					},
				},
			}
			for _, tc := range tests {
				t.Run(fmt.Sprintf("inject with env=%q", testEnv), func(t *testing.T) {
					tracer, err := newTracer(WithPropagator(NewPropagator(&PropagatorConfig{B3: true})), WithHTTPClient(c), withStatsdClient(&statsd.NoOpClientDirect{}))
					assert.NoError(t, err)
					defer tracer.Stop()
					root := tracer.StartSpan("web.request")
					ctx := root.Context()
					ctx.traceID = traceIDFrom64Bits(tc.in[0])
					ctx.spanID = tc.in[1]
					headers := TextMapCarrier(map[string]string{})
					err = tracer.Inject(ctx, headers)

					assert := assert.New(t)
					assert.Nil(err)
					assert.Equal(tc.out[b3TraceIDHeader], headers[b3TraceIDHeader])
					assert.Equal(tc.out[b3SpanIDHeader], headers[b3SpanIDHeader])
				})
			}
		}
	})

	t.Run("datadog/b3 extract", func(t *testing.T) {
		testEnvs = []map[string]string{
			{envPropagationStyleExtract: "Datadog,b3"},
			{envPropagationStyle: "Datadog,b3"},
			{envPropagationStyle: "none,Datadog,b3" /* none should have no affect */},
			{otelHeaderPropagationStyle: "Datadog,b3multi"},
		}
		for _, testEnv := range testEnvs {
			for k, v := range testEnv {
				t.Setenv(k, v)
			}
			var tests = []struct {
				in             TextMapCarrier
				traceID128Full string
				out            []uint64 // contains [<trace_id>, <span_id>, <sampling_decision>]
			}{
				{
					TextMapCarrier{
						b3TraceIDHeader: "1",
						b3SpanIDHeader:  "1",
						b3SampledHeader: "1",
					},
					"",
					[]uint64{1, 1, 1},
				},
				{
					TextMapCarrier{
						b3TraceIDHeader: "20000000000000001",
						b3SpanIDHeader:  "1",
						b3SampledHeader: "2",
					},
					"0000000000000002",
					[]uint64{1, 1, 2},
				},
				{
					TextMapCarrier{
						b3TraceIDHeader: "feeb0599801f4700",
						b3SpanIDHeader:  "f8f5c76089ad8da5",
						b3SampledHeader: "1",
					},
					"",
					[]uint64{18368781661998368512, 17939463908140879269, 1},
				},
				{
					TextMapCarrier{
						b3TraceIDHeader: "feeb0599801f4700a21ba1551789e3f5",
						b3SpanIDHeader:  "a1eb5bf36e56e50e",
						b3SampledHeader: "0",
					},
					"feeb0599801f4700",
					[]uint64{11681107445354718197, 11667520360719770894, 0},
				},
			}
			for _, tc := range tests {
				t.Run(fmt.Sprintf("extract with env=%q", testEnv), func(t *testing.T) {
					tracer, err := newTracer(WithHTTPClient(c), withStatsdClient(&statsd.NoOpClientDirect{}))
					defer tracer.Stop()
					assert := assert.New(t)
					assert.NoError(err)

					ctx, err := tracer.Extract(tc.in)
					assert.Nil(err)

					// assert.Equal(tc.traceID128Full, id128FromSpan(assert, ctx)) // add when 128-bit trace id support is enabled
					assert.Equal(tc.out[0], ctx.traceID.Lower())
					assert.Equal(tc.out[1], ctx.spanID)
					p, ok := ctx.SamplingPriority()
					assert.True(ok)
					assert.Equal(int(tc.out[2]), p)
				})
			}
		}
	})

	t.Run("datadog inject/extract", func(t *testing.T) {
		testEnvs = []map[string]string{
			{envPropagationStyleInject: "datadog", envPropagationStyleExtract: "datadog"},
			{envPropagationStyleInject: "datadog", envPropagationStyle: "datadog"},
			{envPropagationStyle: "datadog"},
			{otelHeaderPropagationStyle: "datadog"},
		}
		for _, testEnv := range testEnvs {
			for k, v := range testEnv {
				t.Setenv(k, v)
			}
			var tests = []struct {
				in  []uint64 // contains [<trace_id_lower_bits>, <span_id>]
				out map[string]string
			}{
				{
					[]uint64{1412508178991881, 1842642739201064},
					map[string]string{
						b3TraceIDHeader: "000504ab30404b09",
						b3SpanIDHeader:  "00068bdfb1eb0428",
					},
				},
				{
					[]uint64{9530669991610245, 9455715668862222},
					map[string]string{
						b3TraceIDHeader: "0021dc1807524785",
						b3SpanIDHeader:  "002197ec5d8a250e",
					},
				},
				{
					[]uint64{1, 1},
					map[string]string{
						b3TraceIDHeader: "0000000000000001",
						b3SpanIDHeader:  "0000000000000001",
					},
				},
			}
			for _, tc := range tests {
				t.Run(fmt.Sprintf("inject and extract with env=%q", testEnv), func(t *testing.T) {
					tracer, err := newTracer(WithHTTPClient(c), withStatsdClient(&statsd.NoOpClientDirect{}))
					defer tracer.Stop()
					assert.NoError(t, err)
					root := tracer.StartSpan("web.request")
					root.SetTag(ext.ManualDrop, true)
					root.SetBaggageItem("item", "x")
					ctx := root.Context()
					ctx.traceID = traceIDFrom64Bits(tc.in[0])
					ctx.spanID = tc.in[1]
					headers := TextMapCarrier(map[string]string{})
					err = tracer.Inject(ctx, headers)

					assert := assert.New(t)
					assert.Nil(err)

					xctx, err := tracer.Extract(headers)
					require.Nil(t, err)

					assert.Equal(ctx.traceID.value, xctx.traceID.value)
					assert.Equal(ctx.spanID, xctx.spanID)
					assert.Equal(ctx.baggage, xctx.baggage)
					assert.Equal(ctx.trace.priority.Load(), xctx.trace.priority.Load())
				})
			}
		}
	})

	t.Run("w3c extract", func(t *testing.T) {
		testEnvs = []map[string]string{
			{envPropagationStyleExtract: "traceContext"},
			{envPropagationStyle: "traceContext"},
			{otelHeaderPropagationStyle: "traceContext"},
			{envPropagationStyleExtract: "traceContext", envPropagationStyle: "none" /* none should have no affect */},
		}
		for _, testEnv := range testEnvs {
			for k, v := range testEnv {
				t.Setenv(k, v)
			}
			var tests = []struct {
				in              TextMapCarrier
				out             []uint64 // contains [<span_id>, <sampling_decision>]
				tid             traceID
				origin          string
				propagatingTags map[string]string
			}{
				{
					in: TextMapCarrier{
						traceparentHeader: "00-00000000000000001111111111111111-2222222222222222-01",
						// no tracestate header, shouldn't put an empty tracestate in propagatingTags
					},
					tid:             traceIDFrom64Bits(1229782938247303441),
					out:             []uint64{2459565876494606882, 1},
					origin:          "",
					propagatingTags: *(new(map[string]string)),
				},
				{
					in: TextMapCarrier{
						traceparentHeader: "00-00000000000000001111111111111111-2222222222222222-01",
						tracestateHeader:  "dd=s:2;o:rum;t.dm:-4;t.usr.id:baz64~~,othervendor=t61rcWkgMzE",
					},
					tid:    traceIDFrom64Bits(1229782938247303441),
					out:    []uint64{2459565876494606882, 2},
					origin: "rum",
					propagatingTags: map[string]string{
						"_dd.p.dm":     "-4",
						"_dd.p.usr.id": "baz64==",
						"tracestate":   "dd=s:2;o:rum;t.dm:-4;t.usr.id:baz64~~,othervendor=t61rcWkgMzE",
					},
				},
				{
					in: TextMapCarrier{
						traceparentHeader: "00-10000000000000000000000000000000-2222222222222222-01",
						tracestateHeader:  "dd=s:2;o:rum;t.dm:-4;t.usr.id:baz64~~,othervendor=t61rcWkgMzE",
					},
					out:    []uint64{2459565876494606882, 2},
					tid:    traceIDFrom128Bits(1152921504606846976, 0),
					origin: "rum",
					propagatingTags: map[string]string{
						"_dd.p.dm":     "-4",
						"_dd.p.usr.id": "baz64==",
						"tracestate":   "dd=s:2;o:rum;t.dm:-4;t.usr.id:baz64~~,othervendor=t61rcWkgMzE",
					},
				},
				{
					in: TextMapCarrier{
						traceparentHeader: "00-00000000000000001111111111111111-2222222222222222-03",
						tracestateHeader:  "dd=s:0;o:rum;t.dm:-2;t.usr.id:baz64~~,othervendor=t61rcWkgMzE",
					},
					out:    []uint64{2459565876494606882, 1},
					tid:    traceIDFrom64Bits(1229782938247303441),
					origin: "rum",
					propagatingTags: map[string]string{
						"_dd.p.dm":     "-0",
						"_dd.p.usr.id": "baz64==",
						"tracestate":   "dd=s:0;o:rum;t.dm:-2;t.usr.id:baz64~~,othervendor=t61rcWkgMzE"},
				},
				{
					in: TextMapCarrier{
						traceparentHeader: "00-00000000000000001111111111111111-2222222222222222-00",
						tracestateHeader:  "dd=s:1;o:rum;t.usr.id:baz64~~,othervendor=t61rcWkgMzE",
					},
					out:    []uint64{2459565876494606882, 0},
					tid:    traceIDFrom64Bits(1229782938247303441),
					origin: "rum",
					propagatingTags: map[string]string{
						"_dd.p.usr.id": "baz64==",
						"tracestate":   "dd=s:1;o:rum;t.usr.id:baz64~~,othervendor=t61rcWkgMzE"},
				},
				{
					in: TextMapCarrier{
						traceparentHeader: "00-00000000000000001111111111111111-2222222222222222-00",
						tracestateHeader:  "dd=s:1;o:rum;t.dm:-2;t.usr.id:baz64~~,othervendor=t61rcWkgMzE",
					},
					out:    []uint64{2459565876494606882, 0},
					tid:    traceIDFrom64Bits(1229782938247303441),
					origin: "rum",
					propagatingTags: map[string]string{
						"_dd.p.usr.id": "baz64==",
						"tracestate":   "dd=s:1;o:rum;t.dm:-2;t.usr.id:baz64~~,othervendor=t61rcWkgMzE"},
				},
				{
					in: TextMapCarrier{
						traceparentHeader: "00-00000000000000001111111111111111-2222222222222222-01",
						tracestateHeader:  "dd=s:2;o:rum:rum;t.dm:-4;t.usr.id:baz64~~,othervendor=t61rcWkgMzE",
					},
					out:    []uint64{2459565876494606882, 2}, // tracestate priority takes precedence
					tid:    traceIDFrom64Bits(1229782938247303441),
					origin: "rum:rum",
					propagatingTags: map[string]string{
						"_dd.p.dm":     "-4",
						"_dd.p.usr.id": "baz64==",
						"tracestate":   "dd=s:2;o:rum:rum;t.dm:-4;t.usr.id:baz64~~,othervendor=t61rcWkgMzE",
					},
				},
				{
					in: TextMapCarrier{
						traceparentHeader: "00-00000000000000001111111111111111-2222222222222222-01",
						tracestateHeader:  "dd=s:;o:rum:rum;t.dm:-4;t.usr.id:baz64~~,othervendor=t61rcWkgMzE",
					},
					out:    []uint64{2459565876494606882, 1}, // tracestate priority takes precedence
					tid:    traceIDFrom64Bits(1229782938247303441),
					origin: "rum:rum",
					propagatingTags: map[string]string{
						"_dd.p.dm":     "-4",
						"_dd.p.usr.id": "baz64==",
						"tracestate":   "dd=s:;o:rum:rum;t.dm:-4;t.usr.id:baz64~~,othervendor=t61rcWkgMzE",
					},
				},
				{
					in: TextMapCarrier{
						traceparentHeader: " \t-00-00000000000000001111111111111111-2222222222222222-01 \t-",
						tracestateHeader:  "othervendor=t61rcWkgMzE,dd=o:rum:rum;s:;t.dm:-4;t.usr.id:baz64~~",
					},
					out: []uint64{2459565876494606882, 1}, // tracestate priority takes precedence
					tid: traceIDFrom64Bits(1229782938247303441),

					origin: "rum:rum",
					propagatingTags: map[string]string{
						"tracestate":   "othervendor=t61rcWkgMzE,dd=o:rum:rum;s:;t.dm:-4;t.usr.id:baz64~~",
						"_dd.p.dm":     "-4",
						"_dd.p.usr.id": "baz64==",
					},
				},
				{
					in: TextMapCarrier{
						traceparentHeader: "00-00000000000000001111111111111111-2222222222222222-01",
						tracestateHeader:  "othervendor=t61rcWkgMzE,dd=o:2;s:fake_origin;t.dm:-4;t.usr.id:baz64~~,",
					},
					out:    []uint64{2459565876494606882, 1}, // tracestate priority takes precedence
					tid:    traceIDFrom64Bits(1229782938247303441),
					origin: "2",
					propagatingTags: map[string]string{
						"tracestate":   "othervendor=t61rcWkgMzE,dd=o:2;s:fake_origin;t.dm:-4;t.usr.id:baz64~~,",
						"_dd.p.dm":     "-4",
						"_dd.p.usr.id": "baz64==",
					},
				},
				{
					in: TextMapCarrier{
						traceparentHeader: "00-00000000000000001111111111111111-2222222222222222-01",
						tracestateHeader:  "othervendor=t61rcWkgMzE,dd=o:~_~;s:fake_origin;t.dm:-4;t.usr.id:baz64~~,",
					},
					out:    []uint64{2459565876494606882, 1}, // tracestate priority takes precedence
					tid:    traceIDFrom64Bits(1229782938247303441),
					origin: "=_=",
					propagatingTags: map[string]string{
						"tracestate":   "othervendor=t61rcWkgMzE,dd=o:~_~;s:fake_origin;t.dm:-4;t.usr.id:baz64~~,",
						"_dd.p.dm":     "-4",
						"_dd.p.usr.id": "baz64==",
					},
				},
				{
					in: TextMapCarrier{
						traceparentHeader: "cc-00000000000000001111111111111111-2222222222222222-01-what-the-future-will-be-like",
						tracestateHeader:  "othervendor=t61rcWkgMzE,dd=o:~_~;s:fake_origin;t.dm:-4;t.usr.id:baz64~~,",
					},
					out:    []uint64{2459565876494606882, 1}, // tracestate priority takes precedence
					tid:    traceIDFrom64Bits(1229782938247303441),
					origin: "=_=",
					propagatingTags: map[string]string{
						"tracestate":   "othervendor=t61rcWkgMzE,dd=o:~_~;s:fake_origin;t.dm:-4;t.usr.id:baz64~~,",
						"_dd.p.dm":     "-4",
						"_dd.p.usr.id": "baz64==",
					},
				},
			}
			for i, tc := range tests {
				t.Run(fmt.Sprintf("#%v extract/valid  with env=%q", i, testEnv), func(t *testing.T) {
					tracer, err := newTracer(WithHTTPClient(c), withStatsdClient(&statsd.NoOpClientDirect{}))
					defer tracer.Stop()
					assert := assert.New(t)
					assert.NoError(err)
					ctx, err := tracer.Extract(tc.in)
					if err != nil {
						t.Fatal(err)
					}

					assert.Equal(tc.tid.value, ctx.traceID.value)
					assert.Equal(tc.out[0], ctx.spanID)
					assert.Equal(tc.origin, ctx.origin)
					p, ok := ctx.SamplingPriority()
					assert.True(ok)
					assert.Equal(int(tc.out[1]), p)

					if tc.propagatingTags != nil {
						var got map[string]string
						if snap := ctx.trace.propagatingTags.Load(); snap != nil {
							got = snap.(map[string]string)
						}
						assert.Equal(tc.propagatingTags, got)
					}
				})
			}
		}
		for _, testEnv := range testEnvs {
			for k, v := range testEnv {
				t.Setenv(k, v)
			}
			var tests = []TextMapCarrier{
				{tracestateHeader: "dd=s:2;o:rum;t.dm:-4;t.usr.id:baz64~~,othervendor=t61rcWkgMzE"},
				{traceparentHeader: "00-.2345678901234567890123456789012-1234567890123456-01"}, // invalid length
				{traceparentHeader: "00-1234567890123456789012345678901.-1234567890123456-01"}, // invalid length
				{traceparentHeader: "00-00000000000000001111111111111111-0000000000000000-01"}, // invalid length
				{traceparentHeader: "00-00000000000000000000000000000000-0001000000000000-01"}, // invalid length
				{traceparentHeader: "00-0000000000000.000000000000000000-0001000000000000-01"}, // invalid length
				{traceparentHeader: "00-1234567890123---ffffffffffffffff--fffffffffffffff-01"}, // invalid length
				{traceparentHeader: "00-_234567890123---ffffffffffffffff--fffffffffffffff-01"}, // invalid length
				{traceparentHeader: "00-12345678901234567890123456789011-1234567890123456-0."}, // invalid length
				{traceparentHeader: "00--2345678901234567890123456789011-1234567890123456-00"}, // invalid length
				{traceparentHeader: "00-2345678-901234567890123456789011-1234567890123456-00"}, // invalid length
				{traceparentHeader: "------------------------------------1234567890123456---"}, // invalid length
				{traceparentHeader: "0"},       // invalid length
				{traceparentHeader: "\t- -\t"}, // invalid length
				{
					traceparentHeader: "00-000000000000000011111111111121111-2222222222222222-01", // invalid length
					tracestateHeader:  "dd=s:2;o:rum;t.dm:-4;t.usr.id:baz64~~,othervendor=t61rcWkgMzE",
				},
				{
					traceparentHeader: "100-00000000000000001111111111111111-2222222222222222-01", // invalid length
					tracestateHeader:  "dd=s:2;o:rum;t.dm:-4;t.usr.id:baz64~~,othervendor=t61rcWkgMzE",
				},
				{
					traceparentHeader: "ff-00000000000000001111111111111111-2222222222222222-01", // invalid version
					tracestateHeader:  "dd=s:2;o:rum;t.dm:-4;t.usr.id:baz64~~,othervendor=t61rcWkgMzE",
				},
			}

			for i, tc := range tests {
				t.Run(fmt.Sprintf("#%v extract/invalid  with env=%q", i, testEnv), func(t *testing.T) {
					tracer, err := newTracer(WithHTTPClient(c), withStatsdClient(&statsd.NoOpClientDirect{}))
					defer tracer.Stop()
					assert := assert.New(t)
					assert.NoError(err)
					ctx, err := tracer.Extract(tc)
					assert.NotNil(err)
					assert.Nil(ctx)
				})
			}
		}
	})

	t.Run("w3c extract / w3c,datadog inject", func(t *testing.T) {
		testEnvs = []map[string]string{
			{envPropagationStyleExtract: "traceContext"},
			{envPropagationStyle: "traceContext"},
			{otelHeaderPropagationStyle: "traceContext"},
		}
		for _, testEnv := range testEnvs {
			for k, v := range testEnv {
				t.Setenv(k, v)
			}
			var tests = []struct {
				inHeaders  TextMapCarrier
				outHeaders TextMapCarrier
				sid        uint64
				tid        traceID
				priority   int
				traceID128 string
				origin     string
			}{
				{
					inHeaders: TextMapCarrier{
						traceparentHeader: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00",
						tracestateHeader:  "foo=1,dd=s:-1;p:00f067aa0ba902b7",
					},
					outHeaders: TextMapCarrier{
						traceparentHeader:     "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00",
						tracestateHeader:      "dd=s:-1;o:synthetics;p:00f067aa0ba902b7;t.tid:4bf92f3577b34da6,foo=1",
						DefaultPriorityHeader: "-1",
						DefaultTraceIDHeader:  "4bf92f3577b34da6a3ce929d0e0e4736",
						DefaultParentIDHeader: "00f067aa0ba902b7",
					},
					sid:        67667974448284343,
					tid:        traceIDFrom128Bits(5474458728733560230, 11803532876627986230),
					priority:   -1,
					traceID128: "4bf92f3577b34da6",
					origin:     "synthetics",
				},
			}
			for i, tc := range tests {
				t.Run(fmt.Sprintf("#%v extract/valid  with env=%q", i, testEnv), func(t *testing.T) {
					tracer, err := newTracer(WithHTTPClient(c), withStatsdClient(&statsd.NoOpClientDirect{}))
					assert.NoError(t, err)
					defer tracer.Stop()
					assert := assert.New(t)
					ctx, err := tracer.Extract(tc.inHeaders)
					if err != nil {
						t.Fatal(err)
					}
					root := tracer.StartSpan("web.request", ChildOf(ctx))
					defer root.Finish()
					ctx.origin = tc.origin

					assert.Equal(tc.tid.value, ctx.traceID.value)
					assert.Equal(tc.sid, ctx.spanID)
					p, ok := ctx.SamplingPriority()
					assert.True(ok)
					assert.Equal(tc.priority, p)

					headers := TextMapCarrier(map[string]string{})
					err = tracer.Inject(ctx, headers)

					assert.True(ok)
					assert.Nil(err)
					checkSameElements(assert, tc.outHeaders[traceparentHeader], headers[traceparentHeader])
					checkSameElements(assert, tc.outHeaders[tracestateHeader], headers[tracestateHeader])
					ddTag, _, _ := strings.Cut(headers[tracestateHeader], ",")
					assert.LessOrEqual(len(ddTag), 256)
				})
			}
		}
	})

	t.Run("w3c inject", func(t *testing.T) {
		testEnvs = []map[string]string{
			{envPropagationStyleInject: "tracecontext", envPropagationStyleExtract: "tracecontext"},
			{envPropagationStyleInject: "datadog,tracecontext", envPropagationStyleExtract: "datadog,tracecontext"},
			{envPropagationStyleInject: "datadog,tracecontext", envPropagationStyle: "datadog,tracecontext"},
			{envPropagationStyle: "datadog,tracecontext"},
			{otelHeaderPropagationStyle: "datadog,traceContext"},
		}
		for _, testEnv := range testEnvs {
			for k, v := range testEnv {
				t.Setenv(k, v)
			}
			var tests = []struct {
				tid             traceID
				sid             uint64
				out             TextMapCarrier
				priority        int
				origin          string
				lastParent      string
				propagatingTags map[string]string
			}{
				{
					out: TextMapCarrier{
						traceparentHeader: "00-00000000000000001111111111111111-2222222222222222-01",
						tracestateHeader:  "dd=s:2;o:rum;p:2222222222222222;t.usr.id: baz64 ~~,othervendor=t61rcWkgMzE",
					},
					tid:        traceIDFrom64Bits(1229782938247303441),
					sid:        2459565876494606882,
					priority:   2,
					origin:     "rum",
					lastParent: "2222222222222222",
					propagatingTags: map[string]string{
						"_dd.p.usr.id": " baz64 ==",
						"tracestate":   "othervendor=t61rcWkgMzE,dd=s:2;o:rum;t.dm:-4;t.usr.id:baz64~~",
					},
				},
				{
					out: TextMapCarrier{
						traceparentHeader: "00-00000000000000001111111111111111-2222222222222222-01",
						tracestateHeader:  "dd=s:1;o:rum;p:2222222222222222;t.usr.id:baz64~~",
					},
					tid:        traceIDFrom64Bits(1229782938247303441),
					sid:        2459565876494606882,
					priority:   1,
					origin:     "rum",
					lastParent: "2222222222222222",
					propagatingTags: map[string]string{
						"_dd.p.usr.id": "baz64==",
					},
				},
				{
					out: TextMapCarrier{
						traceparentHeader: "00-12300000000000001111111111111111-2222222222222222-01",
						tracestateHeader:  "dd=s:2;o:rum:rum;p:2222222222222222;t.tid:1230000000000000;t.usr.id:baz64~~,othervendor=t61rcWkgMzE",
					},
					tid:        traceIDFrom128Bits(1310547491564814336, 1229782938247303441),
					sid:        2459565876494606882,
					priority:   2, // tracestate priority takes precedence
					origin:     "rum:rum",
					lastParent: "2222222222222222",
					propagatingTags: map[string]string{
						"_dd.p.usr.id": "baz64==",
						"tracestate":   "dd=s:2;o:rum_rum;t.usr.id:baz64~~,othervendor=t61rcWkgMzE",
					},
				},
				{
					out: TextMapCarrier{
						traceparentHeader: "00-00000000000000001111111111111111-2222222222222222-01",
						tracestateHeader:  "dd=s:1;o:rum:rum;p:2222222222222222;t.usr.id:baz64~~,othervendor=t61rcWkgMzE",
					},
					tid:        traceIDFrom64Bits(1229782938247303441),
					sid:        2459565876494606882,
					priority:   1, // traceparent priority takes precedence
					origin:     "rum:rum",
					lastParent: "2222222222222222",
					propagatingTags: map[string]string{
						"_dd.p.usr.id": "baz64==",
						"tracestate":   "dd=s:1;o:rum:rum;t.usr.id:baz64~~,othervendor=t61rcWkgMzE",
					},
				},
				{
					out: TextMapCarrier{
						traceparentHeader: "00-00000000000000001111111111111111-2222222222222222-00",
						tracestateHeader:  "dd=s:-1;o:rum:rum;p:2222222222222222;t.usr.id:baz:64~~,othervendor=t61rcWkgMzE",
					},
					tid:        traceIDFrom64Bits(1229782938247303441),
					sid:        2459565876494606882,
					priority:   -1, // traceparent priority takes precedence
					origin:     "rum:rum",
					lastParent: "2222222222222222",
					propagatingTags: map[string]string{
						"_dd.p.usr.id": "baz:64==",
						"tracestate":   "dd=s:1;o:rum:rum;t.usr.id:baz64~~,othervendor=t61rcWkgMzE",
					},
				},
				{
					out: TextMapCarrier{
						traceparentHeader: "00-00000000000000001111111111111112-2222222222222222-00",
						tracestateHeader:  "dd=s:0;o:old_tracestate;p:2222222222222222;t.usr.id:baz:64~~ ,a0=a:1,a1=a:1,a2=a:1,a3=a:1,a4=a:1,a5=a:1,a6=a:1,a7=a:1,a8=a:1,a9=a:1,a10=a:1,a11=a:1,a12=a:1,a13=a:1,a14=a:1,a15=a:1,a16=a:1,a17=a:1,a18=a:1,a19=a:1,a20=a:1,a21=a:1,a22=a:1,a23=a:1,a24=a:1,a25=a:1,a26=a:1,a27=a:1,a28=a:1,a29=a:1,a30=a:1",
					},
					tid:        traceIDFrom64Bits(1229782938247303442),
					sid:        2459565876494606882,
					origin:     "old_tracestate",
					lastParent: "2222222222222222",
					propagatingTags: map[string]string{
						"_dd.p.usr.id": "baz:64== ",
						"tracestate":   "dd=o:very_long_origin_tag,a0=a:1,a1=a:1,a2=a:1,a3=a:1,a4=a:1,a5=a:1,a6=a:1,a7=a:1,a8=a:1,a9=a:1,a10=a:1,a11=a:1,a12=a:1,a13=a:1,a14=a:1,a15=a:1,a16=a:1,a17=a:1,a18=a:1,a19=a:1,a20=a:1,a21=a:1,a22=a:1,a23=a:1,a24=a:1,a25=a:1,a26=a:1,a27=a:1,a28=a:1,a29=a:1,a30=a:1,a31=a:1,a32=a:1",
					},
				},
				{
					out: TextMapCarrier{
						traceparentHeader: "00-00000000000000001111111111111112-2222222222222222-00",
						tracestateHeader:  "dd=s:0;o:old_tracestate;p:2222222222222222;t.usr.id:baz:64~~,a0=a:1,a1=a:1,a2=a:1,a3=a:1,a4=a:1,a5=a:1,a6=a:1,a7=a:1,a8=a:1,a9=a:1,a10=a:1,a11=a:1,a12=a:1,a13=a:1,a14=a:1,a15=a:1,a16=a:1,a17=a:1,a18=a:1,a19=a:1,a20=a:1,a21=a:1,a22=a:1,a23=a:1,a24=a:1,a25=a:1,a26=a:1,a27=a:1,a28=a:1,a29=a:1,a30=a:1",
					},
					tid:        traceIDFrom64Bits(1229782938247303442),
					sid:        2459565876494606882,
					origin:     "old_tracestate",
					lastParent: "2222222222222222",
					propagatingTags: map[string]string{
						"_dd.p.usr.id": "baz:64==",
						"tracestate":   "dd=o:very_long_origin_tag,a0=a:1,a1=a:1,a2=a:1,a3=a:1,a4=a:1,a5=a:1,a6=a:1,a7=a:1,a8=a:1,a9=a:1,a10=a:1,a11=a:1,a12=a:1,a13=a:1,a14=a:1,a15=a:1,a16=a:1,a17=a:1,a18=a:1,a19=a:1,a20=a:1,a21=a:1,a22=a:1,a23=a:1,a24=a:1,a25=a:1,a26=a:1,a27=a:1,a28=a:1,a29=a:1,a30=a:1,a31=a:1,a32=a:1",
					},
				},
				{
					out: TextMapCarrier{
						traceparentHeader: "00-00000000000000001111111111111112-2222222222222222-00",
						tracestateHeader:  "dd=s:0;o:old_tracestate;p:2222222222222222;t.usr.id:baz:64~~,foo=bar",
					},
					tid:        traceIDFrom64Bits(1229782938247303442),
					sid:        2459565876494606882,
					origin:     "old_tracestate",
					lastParent: "2222222222222222",
					propagatingTags: map[string]string{
						"_dd.p.usr.id": "baz:64==",
						"tracestate":   "foo=bar ",
					},
				},
				{
					out: TextMapCarrier{
						traceparentHeader: "00-00000000000000001111111111111112-2222222222222222-00",
						tracestateHeader:  "dd=s:0;o:old_tracestate;p:2222222222222222;t.usr.id:baz:64__,foo=bar",
					},
					tid:        traceIDFrom64Bits(1229782938247303442),
					sid:        2459565876494606882,
					origin:     "old_tracestate",
					lastParent: "2222222222222222",
					propagatingTags: map[string]string{
						"_dd.p.usr.id": "baz:64~~",
						"tracestate":   "\tfoo=bar\t",
					},
				},
				{
					out: TextMapCarrier{
						traceparentHeader: "00-00000000000000001111111111111112-2222222222222222-00",
						tracestateHeader:  "dd=s:0;o:~~_;p:2222222222222222;t.usr.id:baz:64__,foo=bar",
					},
					tid:        traceIDFrom64Bits(1229782938247303442),
					sid:        2459565876494606882,
					origin:     "==~",
					lastParent: "2222222222222222",
					propagatingTags: map[string]string{
						"_dd.p.usr.id": "baz:64~~",
						"tracestate":   "\tfoo=bar\t",
					},
				},
			}
			for i, tc := range tests {
				t.Run(fmt.Sprintf("#%d w3c inject with env=%q", i, testEnv), func(t *testing.T) {
					tracer, err := newTracer(WithHTTPClient(c), withStatsdClient(&statsd.NoOpClientDirect{}))
					defer tracer.Stop()
					assert := assert.New(t)
					assert.Nil(err)
					root := tracer.StartSpan("web.request")
					root.setSamplingPriority(tc.priority, samplernames.Default)
					ctx := root.Context()
					ctx.origin = tc.origin
					ctx.traceID = tc.tid
					ctx.spanID = tc.sid
					ctx.trace.replacePropagatingTags(tc.propagatingTags)
					ctx.reparentID = "0123456789abcdef"
					headers := TextMapCarrier(map[string]string{})
					err = tracer.Inject(ctx, headers)

					assert.Nil(err)
					checkSameElements(assert, tc.out[traceparentHeader], headers[traceparentHeader])
					if strings.HasSuffix(tc.out[tracestateHeader], ",othervendor=t61rcWkgMzE") {
						assert.True(strings.HasSuffix(headers[tracestateHeader], ",othervendor=t61rcWkgMzE"))
						// Remove the suffixes for the following check
						headers[tracestateHeader] = strings.TrimSuffix(headers[tracestateHeader], ",othervendor=t61rcWkgMzE")
						tc.out[tracestateHeader] = strings.TrimSuffix(tc.out[tracestateHeader], ",othervendor=t61rcWkgMzE")
					}
					checkSameElements(assert, tc.out[tracestateHeader], headers[tracestateHeader])
					ddTag, _, _ := strings.Cut(headers[tracestateHeader], ",")
					// -3 as we don't count dd= as part of the "value" length limit
					assert.LessOrEqual(len(ddTag)-3, 256)
				})

				t.Run(fmt.Sprintf("w3c inject with env=%q / testing tag list-member limit", testEnv), func(t *testing.T) {
					tracer, err := newTracer(WithHTTPClient(c), withStatsdClient(&statsd.NoOpClientDirect{}))
					defer tracer.Stop()
					assert := assert.New(t)
					assert.Nil(err)
					root := tracer.StartSpan("web.request")
					root.SetTag(ext.ManualKeep, true)
					ctx := root.Context()
					ctx.origin = "old_tracestate"
					ctx.traceID = traceIDFrom64Bits(1229782938247303442)
					ctx.spanID = 2459565876494606882
					ctx.trace.replacePropagatingTags(map[string]string{
						"tracestate": "valid_vendor=a:1",
					})
					// dd part of the tracestate must not exceed 256 characters
					for i := range 32 {
						ctx.trace.setPropagatingTag(fmt.Sprintf("_dd.p.a%v", i), "i")
					}
					headers := TextMapCarrier(map[string]string{})
					err = tracer.Inject(ctx, headers)

					assert.Nil(err)
					assert.Equal("00-00000000000000001111111111111112-2222222222222222-01", headers[traceparentHeader])
					assert.Contains(headers[tracestateHeader], "valid_vendor=a:1")
					// iterating through propagatingTags map doesn't guarantee order in tracestate header
					ddTag, _, _ := strings.Cut(headers[tracestateHeader], ",")
					assert.Contains(ddTag, "s:2")
					assert.Contains(ddTag, "s:2")
					assert.Regexp(regexp.MustCompile(`dd=[\w:,]+`), ddTag)
					assert.LessOrEqual(len(ddTag), 256)
				})
			}
		}
	})

	t.Run("datadog extract / w3c,datadog inject", func(t *testing.T) {
		t.Setenv(envPropagationStyleInject, "datadog,tracecontext")
		t.Setenv(envPropagationStyleExtract, "datadog")
		var tests = []struct {
			outHeaders TextMapCarrier
			inHeaders  TextMapCarrier
		}{
			{
				outHeaders: TextMapCarrier{
					traceparentHeader: "00-000000000000000000000000075bcd15-000000003ade68b1-00",
					tracestateHeader:  "dd=s:-2;o:test.origin;p:000000003ade68b1",
				},
				inHeaders: TextMapCarrier{
					DefaultTraceIDHeader:  "123456789",
					DefaultParentIDHeader: "987654321",
					DefaultPriorityHeader: "-2",
					originHeader:          "test.origin",
				},
			},
			{
				outHeaders: TextMapCarrier{
					traceparentHeader: "00-000000000000000000000000075bcd15-000000003ade68b1-00",
					tracestateHeader:  "dd=s:-2;o:synthetics___web;p:000000003ade68b1",
				},
				inHeaders: TextMapCarrier{
					DefaultTraceIDHeader:  "123456789",
					DefaultParentIDHeader: "987654321",
					DefaultPriorityHeader: "-2",
					originHeader:          "synthetics;,~web",
				},
			},
		}
		for i, tc := range tests {
			t.Run(fmt.Sprintf("#%d", i), func(t *testing.T) {
				tracer, err := newTracer(WithHTTPClient(c), withStatsdClient(&statsd.NoOpClientDirect{}))
				defer tracer.Stop()
				assert := assert.New(t)
				assert.NoError(err)
				ctx, err := tracer.Extract(tc.inHeaders)
				assert.Nil(err)

				root := tracer.StartSpan("web.request", ChildOf(ctx))
				defer root.Finish()
				headers := TextMapCarrier(map[string]string{})
				err = tracer.Inject(ctx, headers)

				assert.Nil(err)
				checkSameElements(assert, tc.outHeaders[traceparentHeader], headers[traceparentHeader])
				checkSameElements(assert, tc.outHeaders[tracestateHeader], headers[tracestateHeader])

				// NOTE: this will be set for phase 3
				v, _ := root.meta.Get("_dd.parent_id")
				assert.Empty(v, "extraction happened from DD headers, so _dd.parent_id mustn't be set")

				ddTag, _, _ := strings.Cut(headers[tracestateHeader], ",")
				// -3 as we don't count dd= as part of the "value" length limit
				assert.LessOrEqual(len(ddTag)-3, 256)
			})
		}
	})

	t.Run("w3c inject/extract", func(t *testing.T) {
		testEnvs = []map[string]string{
			{envPropagationStyleInject: "tracecontext", envPropagationStyleExtract: "tracecontext"},
			{envPropagationStyleInject: "datadog,tracecontext", envPropagationStyleExtract: "datadog,tracecontext"},
		}
		for _, testEnv := range testEnvs {
			for k, v := range testEnv {
				t.Setenv(k, v)
			}
			var tests = []struct {
				in         TextMapCarrier
				outMap     TextMapCarrier
				out        []uint64 // contains [<trace_id>, <span_id>]
				priority   float64
				origin     string
				lastParent string
			}{
				{
					in: TextMapCarrier{
						traceparentHeader: "00-12345678901234567890123456789012-1234567890123456-01",
						tracestateHeader:  "dd=s:2;o:rum;p:0123456789abcdef;t.tid:1234567890123456;t.usr.id:baz64~~",
					},
					outMap: TextMapCarrier{
						traceparentHeader: "00-12345678901234567890123456789012-1234567890123456-01",
						tracestateHeader:  "dd=s:2;o:rum;p:0123456789abcdef;t.tid:1234567890123456;t.usr.id:baz64~~",
					},
					out:        []uint64{8687463697196027922, 1311768467284833366},
					priority:   2,
					origin:     "rum",
					lastParent: "0123456789abcdef",
				},
				{
					in: TextMapCarrier{
						traceparentHeader: "00-12345678901234567890123456789012-1234567890123456-01",
						tracestateHeader:  "foo=1",
					},
					outMap: TextMapCarrier{
						traceparentHeader: "00-12345678901234567890123456789012-1234567890123456-01",
						tracestateHeader:  "dd=s:1;t.tid:1234567890123456,foo=1",
					},
					out:        []uint64{8687463697196027922, 1311768467284833366},
					priority:   1,
					lastParent: "",
				},
			}
			for i, tc := range tests {
				t.Run(fmt.Sprintf("#%d w3c inject/extract with env=%q", i, testEnv), func(t *testing.T) {
					tracer, err := newTracer(WithHTTPClient(c), withStatsdClient(&statsd.NoOpClientDirect{}))
					defer tracer.Stop()
					assert := assert.New(t)
					assert.NoError(err)
					ctx, err := tracer.Extract(tc.in)
					if err != nil {
						t.FailNow()
					}

					assert.Equal(tc.out[0], ctx.traceID.Lower())
					assert.Equal(tc.out[1], ctx.spanID)
					assert.Equal(tc.origin, ctx.origin)
					assert.Equal(tc.priority, *ctx.trace.priority.Load())

					headers := TextMapCarrier(map[string]string{})
					err = tracer.Inject(ctx, headers)
					assert.Nil(err)

					checkSameElements(assert, tc.outMap[traceparentHeader], headers[traceparentHeader])
					checkSameElements(assert, tc.outMap[tracestateHeader], headers[tracestateHeader])
					ddTag, _, _ := strings.Cut(headers[tracestateHeader], ",")
					assert.LessOrEqual(len(ddTag), 256)
				})
			}
		}
	})

	t.Run("w3c extract,update span with UserID, inject", func(t *testing.T) {
		testEnvs = []map[string]string{
			{envPropagationStyleInject: "tracecontext", envPropagationStyleExtract: "tracecontext"},
			{envPropagationStyleInject: "datadog,tracecontext", envPropagationStyleExtract: "datadog,tracecontext"},
		}
		for _, testEnv := range testEnvs {
			for k, v := range testEnv {
				t.Setenv(k, v)
			}
			var tests = []struct {
				in         TextMapCarrier
				outMap     TextMapCarrier
				out        []uint64 // contains [<parent_id>, <span_id>]
				tid        traceID
				origin     string
				lastParent string
				userID     string
			}{
				{
					in: TextMapCarrier{
						traceparentHeader: "00-12345678901234567890123456789012-1234567890123456-01",
						tracestateHeader:  "dd=s:2;p:0123456789abcdef;o:rum;t.usr.id:baz64~~",
					},
					outMap: TextMapCarrier{
						traceparentHeader: "00-12345678901234567890123456789012-0000000000000001-01",
						// Note: tracestate will be recomposed due to updated=true from SetUserID
						tracestateHeader: "dd=s:2;o:rum;p:0000000000000001;t.usr.id:dGVzdDEyMw__,", // base64 of "test123"
					},
					out:        []uint64{1311768467284833366, 1},
					tid:        traceIDFrom128Bits(1311768467284833366, 8687463697196027922),
					origin:     "rum",
					lastParent: "0123456789abcdef",
					userID:     "test123",
				},
			}
			for i, tc := range tests {
				t.Run(fmt.Sprintf("#%d w3c extract,set userID,inject with env=%q", i, testEnv), func(t *testing.T) {
					tracer, err := newTracer(WithHTTPClient(c), withStatsdClient(&statsd.NoOpClientDirect{}))
					defer tracer.Stop()
					assert := assert.New(t)
					assert.NoError(err)
					pCtx, err := tracer.Extract(tc.in)
					if err != nil {
						t.FailNow()
					}

					// Verify the extracted trace is locked
					assert.True(pCtx.trace.isLocked())

					s := tracer.StartSpan("op", ChildOf(pCtx), WithSpanID(1))
					sctx := s.Context()

					// Initially, the child span context should not be marked as updated
					assert.False(sctx.updated)

					// Setting User modifies propagating tags, so updated=true
					if tc.userID != "" {
						s.SetUser(tc.userID, WithPropagation())
						assert.True(sctx.updated)
					}

					if tc.lastParent == "" {
						v, _ := s.meta.Get("_dd.parent_id")
						assert.Empty(v)
					} else {
						v, _ := s.meta.Get("_dd.parent_id")
						assert.Equal(v, tc.lastParent)
					}

					headers := TextMapCarrier(map[string]string{})
					err = tracer.Inject(s.Context(), headers)
					assert.NoError(err)
					assert.Equal(tc.tid.value, sctx.traceID.value)
					assert.Equal(tc.out[0], s.parentID)
					assert.Equal(tc.out[1], sctx.spanID)

					checkSameElements(assert, tc.outMap[traceparentHeader], headers[traceparentHeader])
					// The tracestate should be recomposed because updated=true
					assert.Contains(headers[tracestateHeader], "dd=")
					ddTag, _, _ := strings.Cut(headers[tracestateHeader], ",")
					// -3 as we don't count dd= as part of the "value" length limit
					assert.LessOrEqual(len(ddTag)-3, 256)
				})
			}
		}
	})
	t.Run("datadog extract precedence", func(t *testing.T) {
		testEnvs = []map[string]string{
			{envPropagationStyleExtract: "datadog,tracecontext"},
			{envPropagationStyleExtract: "datadog,b3"},
			{envPropagationStyleExtract: "datadog,b3multi"},
		}
		for _, testEnv := range testEnvs {
			for k, v := range testEnv {
				t.Setenv(k, v)
			}
			var tests = []struct {
				in  TextMapCarrier
				out []uint64 // contains [<span_id>, <sampling_decision>]
				tid traceID
			}{
				{
					in: TextMapCarrier{
						DefaultTraceIDHeader:  "1",
						DefaultParentIDHeader: "1",
						DefaultPriorityHeader: "1",
						traceparentHeader:     "00-00000000000000000000000000000002-0000000000000002-00",
						b3SingleHeader:        "3-3",
						b3TraceIDHeader:       "0000000000000004",
						b3SpanIDHeader:        "0000000000000004",
						b3SampledHeader:       "4",
					},
					out: []uint64{1, 1},
					tid: traceIDFrom64Bits(1),
				},
				{
					in: TextMapCarrier{
						traceparentHeader: "00-00000000000000000000000000000001-0000000000000001-01",
						b3SingleHeader:    "1-1",
						b3TraceIDHeader:   "0000000000000001",
						b3SpanIDHeader:    "0000000000000001",
						b3SampledHeader:   "1",
					},
					out: []uint64{1, 1},
					tid: traceIDFrom64Bits(1),
				},
			}
			for i, tc := range tests {
				t.Run(fmt.Sprintf("#%v extract with env=%q", i, testEnv), func(t *testing.T) {
					assert := assert.New(t)
					tracer, err := newTracer(WithHTTPClient(c), withStatsdClient(&statsd.NoOpClientDirect{}))
					assert.NoError(err)
					defer tracer.Stop()
					ctx, err := tracer.Extract(tc.in)
					if err != nil {
						t.Fatal(err)
					}

					assert.Equal(tc.tid.value, ctx.traceID.value)
					assert.Equal(tc.out[0], ctx.spanID)
					p, ok := ctx.SamplingPriority()
					assert.True(ok)
					assert.Equal(int(tc.out[1]), p)
				})
			}
		}
	})
}

func checkSameElements(assert *assert.Assertions, want, got string) {
	gotInner, wantInner := strings.TrimPrefix(got, "dd="), strings.TrimPrefix(want, "dd=")
	gotInnerList, wantInnerList := strings.Split(gotInner, ";"), strings.Split(wantInner, ";")
	assert.ElementsMatch(gotInnerList, wantInnerList)
}

func TestTraceContextPrecedence(t *testing.T) {
	t.Setenv(envPropagationStyleExtract, "datadog,b3,tracecontext")
	tracer, err := newTracer()
	assert.NoError(t, err)
	defer tracer.Stop()
	sctx, err := tracer.Extract(TextMapCarrier{
		traceparentHeader:     "00-00000000000000000000000000000001-0000000000000001-01",
		DefaultTraceIDHeader:  "1",
		DefaultParentIDHeader: "22",
		DefaultPriorityHeader: "2",
		b3SingleHeader:        "1-333",
	})
	assert.NoError(t, err)

	assert := assert.New(t)
	assert.Equal(traceIDFrom64Bits(1).value, sctx.traceID.value)
	assert.Equal(uint64(0x1), sctx.spanID)
	p, _ := sctx.SamplingPriority()
	assert.Equal(2, p)
}

// Assert that span links are generated only when trace headers contain divergent trace IDs
func TestSpanLinks(t *testing.T) {
	s, c := httpmem.ServerAndClient(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(404)
	}))
	defer s.Close()
	t.Run("Links on divergent trace IDs", func(t *testing.T) {
		carrier := TextMapCarrier{
			DefaultTraceIDHeader:  "1",
			DefaultParentIDHeader: "1",
			DefaultPriorityHeader: "3",
			traceparentHeader:     "00-00000000000000000000000000000002-0000000000000002-01",
			tracestateHeader:      "dd=s:1;o:rum;t.usr.id:baz64~~",
			b3TraceIDHeader:       "3",
			b3SpanIDHeader:        "3",
		}
		w3cLink := SpanLink{TraceID: 2, TraceIDHigh: 0, SpanID: 2, Tracestate: "dd=s:1;o:rum;t.usr.id:baz64~~", Flags: 1, Attributes: map[string]string{"reason": "terminated_context", "context_headers": "tracecontext"}}
		ddLink := SpanLink{TraceID: 1, TraceIDHigh: 0, SpanID: 1, Flags: 1, Attributes: map[string]string{"reason": "terminated_context", "context_headers": "datadog"}}
		b3Link := SpanLink{TraceID: 3, TraceIDHigh: 0, SpanID: 3, Tracestate: "", Flags: 0, Attributes: map[string]string{"reason": "terminated_context", "context_headers": "b3multi"}}
		tests := []struct {
			name   string
			envVal string
			out    []SpanLink
			tid    traceID
		}{
			{
				name:   "datadog first",
				envVal: "datadog,tracecontext,b3",
				out:    []SpanLink{w3cLink, b3Link},
				tid:    traceIDFrom64Bits(1),
			},
			{
				name:   "tracecontext first",
				envVal: "tracecontext,datadog,b3",
				out:    []SpanLink{ddLink, b3Link},
				tid:    traceIDFrom64Bits(2),
			},
			{
				name:   "b3 first",
				envVal: "b3,tracecontext,datadog",
				out:    []SpanLink{w3cLink, ddLink},
				tid:    traceIDFrom64Bits(3),
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				if tt.envVal != "" {
					t.Setenv(envPropagationStyleExtract, tt.envVal)
				}
				tracer, err := newTracer(WithHTTPClient(c))
				assert.NoError(t, err)
				defer tracer.Stop()
				assert := assert.New(t)
				sctx, err := tracer.Extract(carrier)
				if err != nil {
					t.Fatal(err)
				}

				assert.Equal(tt.tid.value, sctx.traceID.value)
				assert.Len(sctx.spanLinks, 2)
				assert.Contains(sctx.spanLinks, tt.out[0])
				assert.Contains(sctx.spanLinks, tt.out[1])
			})
		}
	})
	t.Run("No links on equal trace IDs", func(t *testing.T) {
		carrier := TextMapCarrier{
			DefaultTraceIDHeader:  "1",
			DefaultParentIDHeader: "1",
			DefaultPriorityHeader: "3",
			traceparentHeader:     "00-00000000000000000000000000000001-0000000000000002-01",
			tracestateHeader:      "dd=s:1;o:rum;t.usr.id:baz64~~",
		}
		tracer, err := newTracer(WithHTTPClient(c))
		assert.NoError(t, err)
		defer tracer.Stop()
		assert := assert.New(t)
		sctx, err := tracer.Extract(carrier)
		if err != nil {
			t.Fatal(err)
		}

		assert.Equal(traceIDFrom64Bits(1).value, sctx.traceID.value)
		assert.Len(sctx.spanLinks, 0)
	})
}

func TestPropagationBehaviorExtract(t *testing.T) {
	s, c := httpmem.ServerAndClient(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(404)
	}))
	defer s.Close()

	// Carrier with DD and W3C headers sharing the same trace ID and span ID.
	sameIDCarrier := TextMapCarrier{
		DefaultTraceIDHeader:  "1",
		DefaultParentIDHeader: "1",
		DefaultPriorityHeader: "1",
		traceparentHeader:     "00-00000000000000000000000000000001-0000000000000001-01",
		tracestateHeader:      "dd=s:1",
		"baggage":             "key=val",
	}

	// Carrier with DD and W3C headers carrying different trace IDs.
	diffIDCarrier := TextMapCarrier{
		DefaultTraceIDHeader:  "1",
		DefaultParentIDHeader: "1",
		DefaultPriorityHeader: "1",
		traceparentHeader:     "00-00000000000000000000000000000002-0000000000000002-01",
		tracestateHeader:      "dd=s:1",
		"baggage":             "key=val",
	}

	t.Run("continue/same-trace-id", func(t *testing.T) {
		// Default behavior: trace is continued from the incoming Datadog context.
		// Same trace ID across propagators means no conflicting span link is created.
		tr, err := newTracer(WithHTTPClient(c))
		require.NoError(t, err)
		defer tr.Stop()

		sctx, err := tr.Extract(sameIDCarrier)
		require.NoError(t, err)
		require.NotNil(t, sctx)

		span := tr.StartSpan("test", ChildOf(sctx))
		defer span.Finish()

		assert.Equal(t, uint64(1), span.traceID)
		assert.Empty(t, sctx.spanLinks)
		assert.Equal(t, map[string]string{"key": "val"}, sctx.baggage)
	})

	t.Run("continue/unique-trace-ids", func(t *testing.T) {
		// Default behavior: trace is continued from the incoming Datadog context (first propagator).
		// W3C context has a different trace ID, so a terminated_context span link is created for it.
		tr, err := newTracer(WithHTTPClient(c))
		require.NoError(t, err)
		defer tr.Stop()

		sctx, err := tr.Extract(diffIDCarrier)
		require.NoError(t, err)
		require.NotNil(t, sctx)

		span := tr.StartSpan("test", ChildOf(sctx))
		defer span.Finish()

		assert.Equal(t, uint64(1), span.traceID)
		require.Len(t, sctx.spanLinks, 1)
		assert.Equal(t, SpanLink{
			TraceID:    2,
			SpanID:     2,
			Tracestate: "dd=s:1",
			Flags:      1,
			Attributes: map[string]string{"reason": "terminated_context", "context_headers": "tracecontext"},
		}, sctx.spanLinks[0])
		assert.Equal(t, map[string]string{"key": "val"}, sctx.baggage)
	})

	t.Run("continue/extract-first/same-trace-id", func(t *testing.T) {
		// Default behavior + extract-first: extraction stops after Datadog (the first
		// configured extractor), so W3C never runs. Baggage is still propagated: it is
		// extracted independently of the trace-context extractor loop.
		t.Setenv(envPropagationExtractFirst, "true")
		tr, err := newTracer(WithHTTPClient(c))
		require.NoError(t, err)
		defer tr.Stop()

		sctx, err := tr.Extract(sameIDCarrier)
		require.NoError(t, err)
		require.NotNil(t, sctx)

		span := tr.StartSpan("test", ChildOf(sctx))
		defer span.Finish()

		assert.Equal(t, uint64(1), span.traceID)
		assert.Empty(t, sctx.spanLinks)
		assert.Equal(t, map[string]string{"key": "val"}, sctx.baggage)
	})

	t.Run("continue/extract-first/unique-trace-ids", func(t *testing.T) {
		// Default behavior + extract-first, with unique trace IDs: unlike
		// continue/unique-trace-ids, no terminated_context span link is created here,
		// because extraction stops after Datadog and the conflicting W3C context is
		// never seen. Baggage is still propagated.
		t.Setenv(envPropagationExtractFirst, "true")
		tr, err := newTracer(WithHTTPClient(c))
		require.NoError(t, err)
		defer tr.Stop()

		sctx, err := tr.Extract(diffIDCarrier)
		require.NoError(t, err)
		require.NotNil(t, sctx)

		span := tr.StartSpan("test", ChildOf(sctx))
		defer span.Finish()

		assert.Equal(t, uint64(1), span.traceID)
		assert.Empty(t, sctx.spanLinks)
		assert.Equal(t, map[string]string{"key": "val"}, sctx.baggage)
	})

	t.Run("restart/same-trace-id", func(t *testing.T) {
		// restart mode: a new local trace context is created regardless of the incoming
		// trace ID. The incoming context is referenced via a span link with
		// reason=propagation_behavior_extract. Baggage is propagated.
		//
		// Tracestate is enriched by the Datadog propagator with the p: sub-key (parent
		// span ID). Flags=1 because sampling priority > 0.
		t.Setenv(envPropagationBehaviorExtract, "restart")
		tr, err := newTracer(WithHTTPClient(c))
		require.NoError(t, err)
		defer tr.Stop()

		sctx, err := tr.Extract(sameIDCarrier)
		require.NoError(t, err)
		require.NotNil(t, sctx)

		// WithSpanLinks is required here: ChildOf does not transfer span links from the context.
		// StartSpanFromPropagatedContext handles this automatically; plain StartSpan does not.
		span := tr.StartSpan("test", ChildOf(sctx), WithSpanLinks(sctx.SpanLinks()))
		defer span.Finish()

		assert.NotEqual(t, uint64(1), span.traceID)
		assert.Equal(t, uint64(0), span.parentID)
		require.Len(t, span.spanLinks, 1)
		assert.Equal(t, SpanLink{
			TraceID:    1,
			SpanID:     1,
			Tracestate: "dd=s:1;p:0000000000000001",
			Flags:      1,
			Attributes: map[string]string{"reason": "propagation_behavior_extract", "context_headers": "datadog"},
		}, span.spanLinks[0])
		assert.Equal(t, map[string]string{"key": "val"}, sctx.baggage)
	})

	t.Run("restart/unique-trace-ids", func(t *testing.T) {
		// restart mode with unique trace IDs: a new trace is started, span link points to
		// the Datadog context (first propagator). The W3C conflicting context is not
		// included because restart applies before conflicting-trace span links are generated.
		//
		// Tracestate is empty: the W3C traceparent has a different trace ID, so
		// propagateTracestate is never called and no p: sub-key is added to propagating tags.
		t.Setenv(envPropagationBehaviorExtract, "restart")
		tr, err := newTracer(WithHTTPClient(c))
		require.NoError(t, err)
		defer tr.Stop()

		sctx, err := tr.Extract(diffIDCarrier)
		require.NoError(t, err)
		require.NotNil(t, sctx)

		// WithSpanLinks is required here: ChildOf does not transfer span links from the context.
		// StartSpanFromPropagatedContext handles this automatically; plain StartSpan does not.
		span := tr.StartSpan("test", ChildOf(sctx), WithSpanLinks(sctx.SpanLinks()))
		defer span.Finish()

		assert.NotEqual(t, uint64(1), span.traceID)
		assert.Equal(t, uint64(0), span.parentID)
		require.Len(t, span.spanLinks, 1)
		assert.Equal(t, SpanLink{
			TraceID:    1,
			SpanID:     1,
			Tracestate: "",
			Flags:      1,
			Attributes: map[string]string{"reason": "propagation_behavior_extract", "context_headers": "datadog"},
		}, span.spanLinks[0])
		assert.Equal(t, map[string]string{"key": "val"}, sctx.baggage)
	})

	t.Run("restart/extract-first/same-trace-id", func(t *testing.T) {
		// restart + extract_first with same trace ID: extraction stops after Datadog,
		// so the W3C propagator never runs. One span link to the Datadog context. Baggage propagated.
		//
		// Tracestate is empty: the W3C propagator (which would add the p: sub-key via
		// propagateTracestate) never runs because onlyExtractFirst stops the loop early.
		// Flags=1 because sampling priority > 0.
		t.Setenv(envPropagationBehaviorExtract, "restart")
		t.Setenv(envPropagationExtractFirst, "true")
		tr, err := newTracer(WithHTTPClient(c))
		require.NoError(t, err)
		defer tr.Stop()

		sctx, err := tr.Extract(sameIDCarrier)
		require.NoError(t, err)
		require.NotNil(t, sctx)

		// WithSpanLinks is required here: ChildOf does not transfer span links from the context.
		// StartSpanFromPropagatedContext handles this automatically; plain StartSpan does not.
		span := tr.StartSpan("test", ChildOf(sctx), WithSpanLinks(sctx.SpanLinks()))
		defer span.Finish()

		assert.NotEqual(t, uint64(1), span.traceID)
		assert.Equal(t, uint64(0), span.parentID)
		require.Len(t, span.spanLinks, 1)
		assert.Equal(t, SpanLink{
			TraceID:    1,
			SpanID:     1,
			Tracestate: "",
			Flags:      1,
			Attributes: map[string]string{"reason": "propagation_behavior_extract", "context_headers": "datadog"},
		}, span.spanLinks[0])
		assert.Equal(t, map[string]string{"key": "val"}, sctx.baggage)
	})

	t.Run("restart/extract-first/unique-trace-ids", func(t *testing.T) {
		// restart + extract_first with unique trace IDs: extraction stops after Datadog,
		// so the W3C conflicting context is never seen. One span link to the Datadog context.
		// Baggage is still propagated: it is extracted independently of the trace-context
		// extractor loop.
		//
		// Tracestate is empty because the Datadog propagator does not carry W3C tracestate.
		// Flags=1 because sampling priority > 0.
		t.Setenv(envPropagationBehaviorExtract, "restart")
		t.Setenv(envPropagationExtractFirst, "true")
		tr, err := newTracer(WithHTTPClient(c))
		require.NoError(t, err)
		defer tr.Stop()

		sctx, err := tr.Extract(diffIDCarrier)
		require.NoError(t, err)
		require.NotNil(t, sctx)

		// WithSpanLinks is required here: ChildOf does not transfer span links from the context.
		// StartSpanFromPropagatedContext handles this automatically; plain StartSpan does not.
		span := tr.StartSpan("test", ChildOf(sctx), WithSpanLinks(sctx.SpanLinks()))
		defer span.Finish()

		assert.NotEqual(t, uint64(1), span.traceID)
		assert.Equal(t, uint64(0), span.parentID)
		require.Len(t, span.spanLinks, 1)
		assert.Equal(t, SpanLink{
			TraceID:    1,
			SpanID:     1,
			Tracestate: "",
			Flags:      1,
			Attributes: map[string]string{"reason": "propagation_behavior_extract", "context_headers": "datadog"},
		}, span.spanLinks[0])
		assert.Equal(t, map[string]string{"key": "val"}, sctx.baggage)
	})

	t.Run("restart/extract-first/ot-baggage", func(t *testing.T) {
		// restart + extract-first with legacy OpenTracing "ot-baggage-*" items and no
		// "baggage" header: the restart branch used to replace incomingCtx.baggage with
		// a fresh extraction instead of using it, silently dropping ot-baggage-* items
		// that only the Datadog propagator populates.
		t.Setenv(envPropagationBehaviorExtract, "restart")
		t.Setenv(envPropagationExtractFirst, "true")
		tr, err := newTracer(WithHTTPClient(c))
		require.NoError(t, err)
		defer tr.Stop()

		otBaggageCarrier := TextMapCarrier{
			DefaultTraceIDHeader:  "1",
			DefaultParentIDHeader: "1",
			DefaultPriorityHeader: "1",
			"ot-baggage-foo":      "bar",
		}

		sctx, err := tr.Extract(otBaggageCarrier)
		require.NoError(t, err)
		require.NotNil(t, sctx)

		assert.Equal(t, map[string]string{"foo": "bar"}, sctx.baggage)
	})

	t.Run("ignore/same-trace-id", func(t *testing.T) {
		// ignore mode: the entire incoming trace context is discarded. Returns nil, nil —
		// no error, no context — so callers produce a fresh root span with no parent,
		// no span links, and no baggage.
		t.Setenv(envPropagationBehaviorExtract, "ignore")
		tr, err := newTracer(WithHTTPClient(c))
		require.NoError(t, err)
		defer tr.Stop()

		sctx, err := tr.Extract(sameIDCarrier)
		require.NoError(t, err)
		require.Nil(t, sctx)

		span := tr.StartSpan("test")
		defer span.Finish()

		assert.NotEqual(t, uint64(1), span.traceID)
		assert.Equal(t, uint64(0), span.parentID)
		assert.Empty(t, span.spanLinks)
	})

	t.Run("ignore/unique-trace-ids", func(t *testing.T) {
		// ignore mode with unique trace IDs: same result as same-trace-id.
		// All incoming context is discarded regardless of what headers are present.
		t.Setenv(envPropagationBehaviorExtract, "ignore")
		tr, err := newTracer(WithHTTPClient(c))
		require.NoError(t, err)
		defer tr.Stop()

		sctx, err := tr.Extract(diffIDCarrier)
		require.NoError(t, err)
		require.Nil(t, sctx)

		span := tr.StartSpan("test")
		defer span.Finish()

		assert.NotEqual(t, uint64(1), span.traceID)
		assert.Equal(t, uint64(0), span.parentID)
		assert.Empty(t, span.spanLinks)
	})

	t.Run("restart/w3c-only", func(t *testing.T) {
		// restart mode where only W3C headers are present: the Datadog propagator
		// is configured first but finds nothing, so W3C is the propagator that
		// produces the incoming context. The span link's context_headers must
		// reflect that — not the first configured propagator.
		t.Setenv(envPropagationBehaviorExtract, "restart")
		tr, err := newTracer(WithHTTPClient(c))
		require.NoError(t, err)
		defer tr.Stop()

		w3cOnlyCarrier := TextMapCarrier{
			traceparentHeader: "00-00000000000000000000000000000003-0000000000000003-01",
			tracestateHeader:  "dd=s:1",
		}

		sctx, err := tr.Extract(w3cOnlyCarrier)
		require.NoError(t, err)
		require.NotNil(t, sctx)

		span := tr.StartSpan("test", ChildOf(sctx), WithSpanLinks(sctx.SpanLinks()))
		defer span.Finish()

		require.Len(t, span.spanLinks, 1)
		assert.Equal(t, "tracecontext", span.spanLinks[0].Attributes["context_headers"])
		assert.Equal(t, uint64(3), span.spanLinks[0].SpanID)
	})
}

func TestPropagationBehaviorExtractDefault(t *testing.T) {
	// Regression test: the config source's default must be "continue" itself,
	// not rely on NewPropagator's fallback switch to paper over an empty value.
	cfg, err := newTestConfig()
	require.NoError(t, err)
	assert.Equal(t, propagationBehaviorExtractContinue, cfg.internalConfig.PropagationBehaviorExtract())
}

func TestW3CExtractsBaggage(t *testing.T) {
	tracer, err := newTracer()
	defer tracer.Stop()
	assert.NoError(t, err)
	headers := TextMapCarrier{
		traceparentHeader:      "00-12345678901234567890123456789012-1234567890123456-01",
		tracestateHeader:       "dd=s:2;o:rum;t.usr.id:baz64~~",
		"ot-baggage-something": "someVal",
	}
	s, err := tracer.Extract(headers)
	assert.NoError(t, err)
	found := false
	s.ForeachBaggageItem(func(k, _ string) bool {
		if k == "something" {
			found = true
			return false
		}
		return true
	})
	assert.True(t, found)
}

func TestNonePropagator(t *testing.T) {
	t.Run("inject/none", func(t *testing.T) {
		t.Setenv(envPropagationStyleInject, "none")
		tracer, err := newTracer()
		defer tracer.Stop()
		assert.NoError(t, err)
		root := tracer.StartSpan("web.request")
		root.SetTag(ext.ManualDrop, true)
		root.SetBaggageItem("item", "x")
		ctx := root.Context()
		ctx.traceID = traceIDFrom64Bits(1)
		ctx.spanID = 1
		headers := TextMapCarrier(map[string]string{})
		err = tracer.Inject(ctx, headers)

		assert := assert.New(t)
		assert.Nil(err)
		assert.Len(headers, 0)
	})

	t.Run("inject/none,b3", func(t *testing.T) {
		t.Setenv(envPropagationStyleInject, "none,b3")
		tp := new(log.RecordLogger)
		tp.Ignore(commonLogIgnore...)
		tracer, err := newTracer(WithLogger(tp), WithEnv("test"))
		assert.Nil(t, err)
		defer tracer.Stop()
		assert.NoError(t, err)
		// reinitializing to capture log output, since propagators are parsed before logger is set
		tracer.config.propagator = NewPropagator(&PropagatorConfig{})
		root := tracer.StartSpan("web.request")
		root.SetTag(ext.ManualDrop, true)
		root.SetBaggageItem("item", "x")
		ctx := root.Context()
		ctx.traceID = traceIDFrom64Bits(1)
		ctx.spanID = 1
		headers := TextMapCarrier(map[string]string{})
		err = tracer.Inject(ctx, headers)

		assert := assert.New(t)
		assert.Nil(err)
		assert.Equal("0000000000000001", headers[b3TraceIDHeader])
		assert.Equal("0000000000000001", headers[b3SpanIDHeader])
		assert.Contains(tp.Logs()[0], "Propagator \"none\" has no effect when combined with other propagators. "+
			"To disable the propagator, set to `none`")
	})

	t.Run("extract/none", func(t *testing.T) {
		t.Setenv(envPropagationStyleExtract, "none")
		assert := assert.New(t)
		tracer, err := newTracer()
		defer tracer.Stop()
		assert.NoError(err)
		root := tracer.StartSpan("web.request")
		root.SetTag(ext.ManualDrop, true)
		root.SetBaggageItem("item", "x")
		headers := TextMapCarrier(map[string]string{})

		_, err = tracer.Extract(headers)

		assert.Equal(err, ErrSpanContextNotFound)
		assert.Len(headers, 0)
	})

	t.Run("inject,extract/none", func(t *testing.T) {
		t.Run("", func(t *testing.T) {
			t.Setenv(envPropagationStyle, "NoNe")
			tracer, err := newTracer()
			defer tracer.Stop()
			assert.NoError(t, err)
			root := tracer.StartSpan("web.request")
			root.SetTag(ext.ManualDrop, true)
			root.SetBaggageItem("item", "x")
			ctx := root.Context()
			ctx.traceID = traceIDFrom64Bits(1)
			ctx.spanID = 1
			headers := TextMapCarrier(map[string]string{})
			err = tracer.Inject(ctx, headers)

			assert := assert.New(t)
			assert.Nil(err)
			assert.Len(headers, 0)

			_, err = tracer.Extract(headers)
			assert.Equal(err, ErrSpanContextNotFound)
		})
		t.Run("", func(t *testing.T) {
			t.Setenv(otelHeaderPropagationStyle, "NoNe")
			tracer, err := newTracer()
			assert.NoError(t, err)
			defer tracer.Stop()
			root := tracer.StartSpan("web.request")
			root.SetTag(ext.ManualDrop, true)
			root.SetBaggageItem("item", "x")
			ctx := root.Context()
			ctx.traceID = traceIDFrom64Bits(1)
			ctx.spanID = 1
			headers := TextMapCarrier(map[string]string{})
			err = tracer.Inject(ctx, headers)

			assert := assert.New(t)
			assert.Nil(err)
			assert.Len(headers, 0)

			_, err = tracer.Extract(headers)
			assert.Equal(err, ErrSpanContextNotFound)
		})
		t.Run("", func(t *testing.T) {
			t.Setenv(envPropagationStyleExtract, "NoNe")
			t.Setenv(envPropagationStyleInject, "NoNe")
			tracer, err := newTracer()
			defer tracer.Stop()
			assert.NoError(t, err)
			root := tracer.StartSpan("web.request")
			root.SetTag(ext.ManualDrop, true)
			root.SetBaggageItem("item", "x")
			ctx := root.Context()
			ctx.traceID = traceIDFrom64Bits(1)
			ctx.spanID = 1
			headers := TextMapCarrier(map[string]string{})
			err = tracer.Inject(ctx, headers)

			assert := assert.New(t)
			assert.Nil(err)
			assert.Len(headers, 0)

			_, err = tracer.Extract(headers)
			assert.Equal(err, ErrSpanContextNotFound)
		})
	})
}

func assertTraceTags(t *testing.T, expected, actual string) {
	assert.ElementsMatch(t, strings.Split(expected, ","), strings.Split(actual, ","))
}

func TestOtelPropagator(t *testing.T) {
	tests := []struct {
		env    string
		result string
	}{
		{
			env:    "tracecontext, b3",
			result: "tracecontext,b3 single header",
		},
		{
			env:    "b3multi , jaegar , datadog ",
			result: "b3multi,datadog",
		},
		{
			env:    "none",
			result: "",
		},
		{
			env:    "nonesense",
			result: "datadog,tracecontext,baggage",
		},
		{
			env:    "jaegar",
			result: "datadog,tracecontext,baggage",
		},
	}
	for _, test := range tests {
		t.Setenv(otelHeaderPropagationStyle, test.env)
		t.Run(fmt.Sprintf("inject with %v=%v", otelHeaderPropagationStyle, test.env), func(t *testing.T) {
			assert := assert.New(t)
			c, err := newTestConfig()
			assert.NoError(err)
			cp, ok := c.propagator.(*chainedPropagator)
			assert.True(ok)
			assert.Equal(test.result, cp.injectorNames)
			assert.Equal(test.result, cp.extractorsNames)
		})
	}
}

// Assert that extraction returns a ErrSpanContextNotFound error when no trace context headers are found
func TestExtractNoHeaders(t *testing.T) {
	tests := []struct {
		name         string
		extractEnv   string
		extractFirst bool
	}{
		{
			name:         "single header",
			extractEnv:   "datadog",
			extractFirst: false,
		},
		{
			name:         "single header - extractFirst",
			extractEnv:   "datadog",
			extractFirst: true,
		},
		{
			name:         "multi header",
			extractEnv:   "datadog,tracecontext",
			extractFirst: false,
		},
		{
			name:         "multi header - extractFirst",
			extractEnv:   "datadog,tracecontext",
			extractFirst: true,
		},
		{
			name:         "baggage only",
			extractEnv:   "baggage",
			extractFirst: false,
		},
		{
			name:         "baggage only - extractFirst",
			extractEnv:   "baggage",
			extractFirst: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(envPropagationStyleExtract, tt.extractEnv)
			if tt.extractFirst {
				t.Setenv("DD_TRACE_PROPAGATION_EXTRACT_FIRST", "true")
			}
			tracer, err := newTracer()
			assert.NoError(t, err)
			defer tracer.Stop()
			ctx, err := tracer.Extract(TextMapCarrier{})
			assert.Equal(t, ErrSpanContextNotFound, err)
			assert.Nil(t, ctx)
		})
	}
}

func BenchmarkInjectDatadog(b *testing.B) {
	b.Setenv(envPropagationStyleInject, "datadog")
	tracer, err := newTracer()
	defer tracer.Stop()
	assert.NoError(b, err)
	root := tracer.StartSpan("test")
	defer root.Finish()
	for i := range 20 {
		setPropagatingTag(root.Context(), strconv.Itoa(i), strconv.Itoa(i))
	}
	dst := map[string]string{}
	b.ResetTimer()
	for b.Loop() {
		tracer.Inject(root.Context(), TextMapCarrier(dst))
	}
}

func BenchmarkInjectW3C(b *testing.B) {
	b.Setenv(envPropagationStyleInject, "tracecontext")
	tracer, err := newTracer()
	defer tracer.Stop()
	assert.NoError(b, err)
	root := tracer.StartSpan("test")
	defer root.Finish()

	ctx := root.Context()

	setPropagatingTag(ctx, tracestateHeader,
		"othervendor=t61rcWkgMzE,dd=s:2;o:rum;t.dm:-4;t.usr.id:baz64~~")

	for i := range 100 {
		// _dd.p. prefix is needed for w3c
		k := fmt.Sprintf("_dd.p.k%d", i)
		v := fmt.Sprintf("v%d", i)
		setPropagatingTag(ctx, k, v)
	}
	dst := map[string]string{}

	b.ResetTimer()
	for b.Loop() {
		tracer.Inject(root.Context(), TextMapCarrier(dst))
	}
}

// BenchmarkInjectW3COtel mirrors BenchmarkInjectW3C with a sampling rule, so the
// root span records an (rv, th) pair and the inject emits an ot= member.
func BenchmarkInjectW3COtel(b *testing.B) {
	b.Setenv(envPropagationStyleInject, "tracecontext")
	b.Setenv("DD_TRACE_SAMPLING_RULES", `[{"sample_rate": 0.5}]`)
	tracer, err := newTracer()
	defer tracer.Stop()
	assert.NoError(b, err)
	// The span ID is also the trace ID's lower 64 bits, which the 0.5 rule hashes
	// to decide keep or drop. Pin it so every run measures the same branch.
	root := tracer.StartSpan("test", WithSpanID(0xfff972474538efff))
	defer root.Finish()

	ctx := root.Context()
	p, ok := ctx.SamplingPriority()
	require.True(b, ok)
	require.Equal(b, ext.PriorityUserKeep, p, "the pinned span ID must be kept by the 0.5 rule")

	setPropagatingTag(ctx, tracestateHeader,
		"othervendor=t61rcWkgMzE,dd=s:2;o:rum;t.dm:-4;t.usr.id:baz64~~")

	for i := range 100 {
		// _dd.p. prefix is needed for w3c
		k := fmt.Sprintf("_dd.p.k%d", i)
		v := fmt.Sprintf("v%d", i)
		setPropagatingTag(ctx, k, v)
	}
	dst := map[string]string{}

	// Fail instead of measuring the wrong thing if the fixture stops producing ot=.
	require.NoError(b, tracer.Inject(ctx, TextMapCarrier(dst)))
	require.Contains(b, dst[tracestateHeader], "ot=rv:")

	b.ResetTimer()
	for b.Loop() {
		tracer.Inject(root.Context(), TextMapCarrier(dst))
	}
}

func BenchmarkExtractDatadog(b *testing.B) {
	b.Setenv(envPropagationStyleExtract, "datadog")
	propagator := NewPropagator(nil)
	carrier := TextMapCarrier(map[string]string{
		DefaultTraceIDHeader:  "1123123132131312313123123",
		DefaultParentIDHeader: "1212321131231312312312312",
		DefaultPriorityHeader: "-1",
		traceTagsHeader: `adad=ada2,adad=ada2,ad1d=ada2,adad=ada2,adad=ada2,
								adad=ada2,adad=aad2,adad=ada2,adad=ada2,adad=ada2,adad=ada2`,
	})
	b.ResetTimer()
	for b.Loop() {
		propagator.Extract(carrier)
	}
}

func BenchmarkExtractW3C(b *testing.B) {
	b.Setenv(envPropagationStyleExtract, "tracecontext")
	propagator := NewPropagator(nil)
	carrier := TextMapCarrier(map[string]string{
		traceparentHeader: "00-00000000000000001111111111111111-2222222222222222-01",
		tracestateHeader:  "dd=s:2;o:rum;t.dm:-4;t.usr.id:baz64~~,othervendor=t61rcWkgMzE",
	})
	b.ResetTimer()
	defer log.SetLevel(log.GetLevel())
	log.SetLevel(log.LevelError)
	for b.Loop() {
		propagator.Extract(carrier)
	}
}

// BenchmarkExtractW3COtel mirrors BenchmarkExtractW3C with an ot= member in the
// tracestate, so the extract parses rv/th.
func BenchmarkExtractW3COtel(b *testing.B) {
	b.Setenv(envPropagationStyleExtract, "tracecontext")
	propagator := NewPropagator(nil)
	carrier := TextMapCarrier(map[string]string{
		traceparentHeader: "00-00000000000000001111111111111111-2222222222222222-01",
		tracestateHeader:  "dd=s:2;o:rum;t.dm:-4;t.usr.id:baz64~~,ot=rv:ef284ace7a91e1;th:e6666666666666,othervendor=t61rcWkgMzE",
	})

	// Fail instead of measuring the wrong thing if the fixture stops carrying ot=.
	sctx, err := propagator.Extract(carrier)
	require.NoError(b, err)
	rv, th, _ := sctx.trace.otelTracestate()
	require.NotNil(b, rv)
	require.NotNil(b, th)

	b.ResetTimer()
	defer log.SetLevel(log.GetLevel())
	log.SetLevel(log.LevelError)
	for b.Loop() {
		propagator.Extract(carrier)
	}
}

// BenchmarkExtractW3CUppercase mirrors BenchmarkExtractW3C but with an
// uppercase-hex traceparent, the only shape that exercises the allocation
// path removed from parseTraceparent (see TestParseTraceparentCaseInsensitive).
func BenchmarkExtractW3CUppercase(b *testing.B) {
	b.Setenv(envPropagationStyleExtract, "tracecontext")
	propagator := NewPropagator(nil)
	carrier := TextMapCarrier(map[string]string{
		traceparentHeader: "00-4BF92F3577B34DA6A3CE929D0E0E4736-00F067AA0BA902B7-01",
		tracestateHeader:  "dd=s:2;o:rum;t.dm:-4;t.usr.id:baz64~~,othervendor=t61rcWkgMzE",
	})
	b.ResetTimer()
	defer log.SetLevel(log.GetLevel())
	log.SetLevel(log.LevelError)
	for b.Loop() {
		propagator.Extract(carrier)
	}
}

// edgeRequestHeaders returns a realistic set of headers seen on an inbound
// edge request, used by the baggage benchmarks below so the cost of scanning
// past non-matching keys is represented, not just the cost of matching one.
func edgeRequestHeaders() map[string]string {
	return map[string]string{
		"accept":          "application/json",
		"accept-encoding": "gzip",
		"user-agent":      "Go-http-client/1.1",
		"host":            "api.example.com",
		"x-forwarded-for": "10.0.0.1",
		"x-request-id":    "5f2c1e2a-6b3d-4c8e-9b0a-1234567890ab",
		"content-type":    "application/json",
		"authorization":   "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9",
		"traceparent":     "00-00000000000000001111111111111111-2222222222222222-01",
	}
}

// baggageHeaderValue contains a "%" escape. The escape forces
// url.PathUnescape to do real work. An all-clean value returns unchanged.
const baggageHeaderValue = "userId=amelie,session.id=789,serverNode=DF%2028,region=us1"

func BenchmarkExtractBaggage(b *testing.B) {
	b.Setenv(envPropagationStyleExtract, "baggage")

	b.Run("TextMapCarrier", func(b *testing.B) {
		propagator := NewPropagator(nil)
		headers := edgeRequestHeaders()
		headers["baggage"] = baggageHeaderValue
		carrier := TextMapCarrier(headers)
		b.ResetTimer()
		for b.Loop() {
			propagator.Extract(carrier)
		}
	})

	b.Run("HTTPHeadersCarrier", func(b *testing.B) {
		propagator := NewPropagator(nil)
		h := http.Header{}
		for k, v := range edgeRequestHeaders() {
			h.Set(k, v)
		}
		h.Set("baggage", baggageHeaderValue)
		carrier := HTTPHeadersCarrier(h)
		b.ResetTimer()
		for b.Loop() {
			propagator.Extract(carrier)
		}
	})
}

// BenchmarkExtractDatadogNoHeaders exercises the common edge-request case of
// no upstream Datadog trace headers at all, where extraction fails with
// ErrSpanContextNotFound. See CACHE/alloc backlog item #3: propagator.extractTextMap
// used to unconditionally heap-allocate a *SpanContext here even though the
// result is immediately discarded.
func BenchmarkExtractDatadogNoHeaders(b *testing.B) {
	b.Setenv(envPropagationStyleExtract, "datadog")
	propagator := NewPropagator(nil)
	carrier := TextMapCarrier(map[string]string{})
	b.ResetTimer()
	for b.Loop() {
		propagator.Extract(carrier)
	}
}

// BenchmarkExtractW3CNoHeaders is the W3C tracecontext analogue of
// BenchmarkExtractDatadogNoHeaders above.
func BenchmarkExtractW3CNoHeaders(b *testing.B) {
	b.Setenv(envPropagationStyleExtract, "tracecontext")
	propagator := NewPropagator(nil)
	carrier := TextMapCarrier(map[string]string{})
	b.ResetTimer()
	for b.Loop() {
		propagator.Extract(carrier)
	}
}

// BenchmarkExtractBaggageNoHeaders exercises the common edge-request case of
// no "baggage" header at all. propagatorBaggage.extractTextMap now returns
// (nil, nil) in that case instead of an allocated empty *SpanContext -- safe
// because propagatorBaggage is unexported and both of its callers in
// chainedPropagator already nil-check the result (extractBaggage and
// extractIncomingSpanContext). Combined with the carrier-specific fast path
// in lookupBaggageHeader that avoids the ForeachKey closure entirely, this
// benchmark is 0 allocs/op.
func BenchmarkExtractBaggageNoHeaders(b *testing.B) {
	b.Setenv(envPropagationStyleExtract, "baggage")
	propagator := NewPropagator(nil)
	carrier := TextMapCarrier(map[string]string{})
	b.ResetTimer()
	for b.Loop() {
		propagator.Extract(carrier)
	}
}

func FuzzMarshalPropagatingTags(f *testing.F) {
	f.Add("testA", "testB", "testC", "testD", "testG", "testF")
	f.Fuzz(func(t *testing.T, key1 string, val1 string,
		key2 string, val2 string, key3 string, val3 string) {

		sendCtx := new(SpanContext)
		sendCtx.trace = newTrace()
		recvCtx := new(SpanContext)
		recvCtx.trace = newTrace()

		pConfig := PropagatorConfig{MaxTagsHeaderLen: 128}
		propagator := propagator{&pConfig}
		tags := map[string]string{key1: val1, key2: val2, key3: val3}
		for key, val := range tags {
			sendCtx.trace.setPropagatingTag(key, val)
		}
		marshal := propagator.marshalPropagatingTags(sendCtx)
		if _, ok := sendCtx.trace.tags[keyPropagationError]; ok {
			t.Skipf("Skipping invalid tags")
		}
		unmarshalPropagatingTags(recvCtx, marshal, pConfig.MaxTagsHeaderLen)
		var marshaled, unmarshaled map[string]string
		if snap := sendCtx.trace.propagatingTags.Load(); snap != nil {
			marshaled = snap.(map[string]string)
		}
		if snap := recvCtx.trace.propagatingTags.Load(); snap != nil {
			unmarshaled = snap.(map[string]string)
		}
		if !reflect.DeepEqual(marshaled, unmarshaled) {
			t.Fatalf("Inconsistent marshaling/unmarshaling: (%q) is different from (%q)", marshaled, unmarshaled)
		}
	})
}

func FuzzComposeTracestate(f *testing.F) {
	testCases := []struct {
		priority                         int
		k1, v1, k2, v2, k3, v3, oldState string
	}{
		{priority: 1,
			k1: "keyOne", v1: "json",
			k2: "KeyTwo", v2: "123123",
			k3: "table", v3: "chair",
			oldState: "dd=s:-2;o:synthetics___web"},
		{priority: 1,
			k1: "0", v1: "0",
			k2: "0", v2: "=",
			k3: "1", v3: "0",
			oldState: "0"},
	}
	for _, tc := range testCases {
		f.Add(tc.priority, tc.k1, tc.v1, tc.k2, tc.v2, tc.k3, tc.v3, tc.oldState)
	}
	f.Fuzz(func(t *testing.T, priority int, key1 string, val1 string,
		key2 string, val2 string, key3 string, val3 string, oldState string) {

		sendCtx := new(SpanContext)
		sendCtx.trace = newTrace()
		recvCtx := new(SpanContext)
		recvCtx.trace = newTrace()

		tags := map[string]string{key1: val1, key2: val2, key3: val3}
		totalLen := 0
		for key, val := range tags {
			k := "_dd.p." + sanitizeTagKey(key)
			// '~' only exists on the wire as the encoding of '=', so a value
			// survives the round trip once sanitized and decoded back.
			v := strings.ReplaceAll(sanitizeTagValue(val), "~", "=")
			// parseTracestate maps any t.dm* key to the decision maker and may
			// drop it based on the traceparent priority, which isn't set here.
			if strings.HasPrefix(k, "_dd.p.dm") {
				t.Skipf("Skipping decision maker tags")
			}
			if strings.ContainsAny(k, ":;") {
				t.Skipf("Skipping invalid tags")
			}
			if strings.HasSuffix(v, " ") {
				t.Skipf("Skipping invalid tags")
			}
			totalLen += len(k) + len(v)
			if totalLen > 128 {
				break
			}
			sendCtx.trace.setPropagatingTag(k, v)
		}
		if len(strings.Split(strings.Trim(oldState, " \t"), ",")) > 31 {
			t.Skipf("Skipping invalid tags")
		}
		traceState := composeTracestate(sendCtx, priority, oldState)
		parseTracestate(recvCtx, traceState)
		setPropagatingTag(sendCtx, tracestateHeader, traceState)
		var sendPTags, recvPTags map[string]string
		if snap := sendCtx.trace.propagatingTags.Load(); snap != nil {
			sendPTags = snap.(map[string]string)
		}
		if snap := recvCtx.trace.propagatingTags.Load(); snap != nil {
			recvPTags = snap.(map[string]string)
		}
		if !reflect.DeepEqual(sendPTags, recvPTags) {
			t.Fatalf(`Inconsistent composing/parsing:
			pre compose: (%q)
			is different from
			parsed: (%q)
			for tracestate of: (%s)`, sendPTags, recvPTags, traceState)
		}
	})
}

func TestParseTraceparentCaseInsensitive(t *testing.T) {
	lower := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	upper := "00-4BF92F3577B34DA6A3CE929D0E0E4736-00F067AA0BA902B7-01"

	lowerCtx := new(SpanContext)
	lowerCtx.trace = newTrace()
	assert.NoError(t, parseTraceparent(lowerCtx, lower))

	upperCtx := new(SpanContext)
	upperCtx.trace = newTrace()
	assert.NoError(t, parseTraceparent(upperCtx, upper))

	assert.Equal(t, lowerCtx.traceID.value, upperCtx.traceID.value)
	assert.Equal(t, lowerCtx.spanID, upperCtx.spanID)
	lowerPriority, ok := lowerCtx.SamplingPriority()
	assert.True(t, ok)
	upperPriority, ok := upperCtx.SamplingPriority()
	assert.True(t, ok)
	assert.Equal(t, lowerPriority, upperPriority)
	assert.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", lowerCtx.TraceID())
	assert.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", upperCtx.TraceID())
}

func TestParseTraceparentHighFlagBits(t *testing.T) {
	// Only the lowest flag bit is defined, the rest must be ignored by the
	// parser instead of failing the whole header.
	for flags, want := range map[string]int{
		"80": 0,
		"81": 1,
		"ff": 1,
		"fe": 0,
		"FF": 1,
	} {
		t.Run(flags, func(t *testing.T) {
			ctx := new(SpanContext)
			ctx.trace = newTrace()
			header := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-" + flags
			require.NoError(t, parseTraceparent(ctx, header))
			p, ok := ctx.SamplingPriority()
			require.True(t, ok)
			assert.Equal(t, want, p)
		})
	}
	for _, flags := range []string{"+1", "-1"} {
		t.Run("signed "+flags, func(t *testing.T) {
			ctx := new(SpanContext)
			ctx.trace = newTrace()
			err := parseTraceparent(ctx, "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-"+flags)
			assert.Equal(t, ErrSpanContextCorrupted, err)
		})
	}
}

func FuzzParseTraceparent(f *testing.F) {
	testCases := []struct {
		version, traceID, spanID, flags string
	}{
		{"00", "4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7", "01"},
		{"01", "00000000000000001111111111111111", "9565876494606882", "02"},
	}
	for _, tc := range testCases {
		f.Add(tc.version, tc.traceID, tc.spanID, tc.flags)
	}
	f.Fuzz(func(t *testing.T, version string, traceID string,
		spanID string, flags string) {

		ctx := new(SpanContext)
		ctx.trace = newTrace()

		header := strings.Join([]string{version, traceID, spanID, flags}, "-")

		if parseTraceparent(ctx, header) != nil {
			t.Skipf("Error parsing parent")
		}
		parsedSamplingPriority, ok := ctx.SamplingPriority()
		if !ok {
			t.Skipf("Error retrieving sampling priority")
		}
		expectedSpanID, err := strconv.ParseUint(spanID, 16, 64)
		if err != nil {
			t.Skipf("Error parsing span ID")
		}
		expectedFlag, err := strconv.ParseUint(flags, 16, 8)
		if err != nil {
			t.Skipf("Error parsing flag")
		}
		if gotTraceID := ctx.TraceID(); gotTraceID != strings.ToLower(traceID) {
			t.Fatalf(`Inconsistent trace id parsing:
					got: %s
					wanted: %s
					for header of: %s`, gotTraceID, traceID, header)
		}
		if ctx.spanID != expectedSpanID {
			t.Fatalf(`Inconsistent span id parsing:
				got: %d
				wanted: %d
				for header of: %s`, ctx.spanID, expectedSpanID, header)
		}
		if parsedSamplingPriority != int(expectedFlag)&0x1 {
			t.Fatalf(`Inconsistent flag parsing:
					got: %d
					wanted: %d
					for header of: %s`, parsedSamplingPriority, int(expectedFlag)&0x1, header)
		}
	})
}

func FuzzExtractTraceID128(f *testing.F) {
	f.Fuzz(func(_ *testing.T, v string) {
		ctx := new(SpanContext)
		extractTraceID128(ctx, v) // make sure it doesn't panic
	})
}

// Regression test for https://github.com/DataDog/dd-trace-go/issues/1944
func TestPropagatingTagsConcurrency(t *testing.T) {
	// This test ensures Injection can be done concurrently.
	trc, err := newTracer()
	defer trc.Stop()
	assert.NoError(t, err)

	var wg sync.WaitGroup
	for range 1_000 {
		root := trc.StartSpan("test")
		wg.Add(5)
		for range 5 {
			go func() {
				defer wg.Done()
				trc.Inject(root.Context(), TextMapCarrier(make(map[string]string)))
			}()
		}
		wg.Wait()
	}
}

func TestMalformedTID(t *testing.T) {
	assert := assert.New(t)
	tracer, err := newTracer()
	assert.Nil(err)
	setGlobalTracer(tracer)
	defer tracer.Stop()
	defer setGlobalTracer(&NoopTracer{})

	t.Run("datadog, short tid", func(_ *testing.T) {
		headers := TextMapCarrier(map[string]string{
			DefaultTraceIDHeader:  "1234567890123456789",
			DefaultParentIDHeader: "987654321",
			traceTagsHeader:       "_dd.p.tid=1234567890abcde",
		})
		sctx, err := tracer.Extract(headers)
		assert.Nil(err)
		root := tracer.StartSpan("web.request", ChildOf(sctx))
		root.Finish()
		assert.False(root.meta.Has(keyTraceID128))
	})

	t.Run("datadog, malformed tid", func(_ *testing.T) {
		headers := TextMapCarrier(map[string]string{
			DefaultTraceIDHeader:  "1234567890123456789",
			DefaultParentIDHeader: "987654321",
			traceTagsHeader:       "_dd.p.tid=XXXXXXXXXXXXXXXX",
		})
		sctx, err := tracer.Extract(headers)
		assert.Nil(err)
		root := tracer.StartSpan("web.request", ChildOf(sctx))
		root.Finish()
		assert.False(root.meta.Has(keyTraceID128))
	})

	t.Run("datadog, valid tid", func(_ *testing.T) {
		headers := TextMapCarrier(map[string]string{
			DefaultTraceIDHeader:  "1234567890123456789",
			DefaultParentIDHeader: "987654321",
			traceTagsHeader:       "_dd.p.tid=640cfd8d00000000",
		})
		sctx, err := tracer.Extract(headers)
		assert.Nil(err)
		root := tracer.StartSpan("web.request", ChildOf(sctx))
		root.Finish()
		v, _ := root.meta.Get(keyTraceID128)
		assert.Equal("640cfd8d00000000", v)
	})
}

// Inbound tracestate members may carry optional whitespace (OWS) after the
// commas per the W3C spec. composeTracestate must strip the DD-managed dd= and
// ot= members regardless of that whitespace, otherwise it re-emits them and
// produces duplicate list-members (invalid tracestate).
func TestComposeTracestateDropsManagedMembersWithOWS(t *testing.T) {
	ctx := new(SpanContext)
	ctx.trace = newTrace()
	ctx.traceID = traceIDFrom64Bits(1)
	ctx.spanID = 1
	ctx.trace.setSamplingPriority(ext.PriorityAutoKeep, samplernames.Default)
	ctx.trace.setOtelUpstream(0x1234567890abcd, true, 0, false, "")

	// OWS after each comma, with the managed members not first in the list.
	oldState := "vendorA=x, ot=rv:aabbccddeeff00, dd=s:9, vendorB=y"
	got := composeTracestate(ctx, 1, oldState)

	assert.Equal(t, 1, strings.Count(got, "dd="), "exactly one dd= member: %q", got)
	assert.Equal(t, 1, strings.Count(got, "ot="), "exactly one ot= member: %q", got)
	assert.Contains(t, got, "vendorA=x")
	assert.Contains(t, got, "vendorB=y")
}

func BenchmarkComposeTracestate(b *testing.B) {
	ctx := new(SpanContext)
	ctx.trace = newTrace()
	ctx.origin = "synthetics"
	ctx.trace.setPropagatingTag("_dd.p.keyOne", "json")
	ctx.trace.setPropagatingTag("_dd.p.KeyTwo", "123123")
	ctx.trace.setPropagatingTag("_dd.p.table", "chair")
	ctx.isRemote = false
	b.ResetTimer()
	for b.Loop() {
		composeTracestate(ctx, 1, "s:-2;o:synthetics___web")
	}
}

// BenchmarkComposeTracestateOtel mirrors BenchmarkComposeTracestate with a
// recorded (rv, th) pair and an inbound ot= member, covering both the emit and
// the strip paths.
func BenchmarkComposeTracestateOtel(b *testing.B) {
	ctx := new(SpanContext)
	ctx.trace = newTrace()
	ctx.origin = "synthetics"
	ctx.trace.setPropagatingTag("_dd.p.keyOne", "json")
	ctx.trace.setPropagatingTag("_dd.p.KeyTwo", "123123")
	ctx.trace.setPropagatingTag("_dd.p.table", "chair")
	ctx.trace.setOtelProbability(0xfff972474538efff, 0.1)
	ctx.isRemote = false
	oldState := "vendorA=x, ot=rv:aabbccddeeff00, dd=s:9, vendorB=y"

	// Fail instead of measuring the wrong thing if the fixture stops emitting ot=.
	require.Contains(b, composeTracestate(ctx, 1, oldState), "ot=rv:")

	b.ResetTimer()
	for b.Loop() {
		composeTracestate(ctx, 1, oldState)
	}
}

func TestSanitizeOrigin(t *testing.T) {
	rx := regexp.MustCompile(`,|~|;|[^\x21-\x7E]+`)
	tc := []struct {
		name  string
		input string
	}{
		{
			name:  "empty",
			input: "",
		},
		{
			name:  "no special characters",
			input: "abcdef",
		},
		{
			name:  "special characters",
			input: "a,b;c~~~~d;",
		},
		{
			name:  "special characters and non-ascii",
			input: "a,b👍👍👍;c~d👍;",
		},
	}
	for _, tt := range tc {
		t.Run(tt.name, func(t *testing.T) {
			expected := rx.ReplaceAllString(tt.input, "_")
			actual := sanitizeOrigin(tt.input)
			assert.Equal(t, expected, actual)
		})
	}
	t.Run("raw string", func(t *testing.T) {
		expected := "a_b_c____d_~"
		actual := sanitizeOrigin("a,b;c~~~~d;=")
		assert.Equal(t, expected, actual)
	})
}

func FuzzSanitizeOrigin(f *testing.F) {
	rx := regexp.MustCompile(`,|~|;|[^\x21-\x7E]+`)
	f.Add("a,b;c~~~~d;")
	f.Add("a,b👍👍👍;c~d👍;")
	f.Add("=")
	f.Fuzz(func(t *testing.T, input string) {
		expected := strings.ReplaceAll(rx.ReplaceAllString(input, "_"), "=", "~")
		actual := sanitizeOrigin(input)
		if expected != actual {
			t.Fatalf("expected: %s, actual: %s", expected, actual)
		}
	})
}

func TestInjectBaggagePropagator(t *testing.T) {

	assert := assert.New(t)

	propagator := NewPropagator(&PropagatorConfig{
		BaggageHeader: "baggage",
		TraceHeader:   "tid",
		ParentHeader:  "pid",
	})
	tracer, err := newTracer(WithPropagator(propagator))
	assert.NoError(err)
	defer tracer.Stop()

	root := tracer.StartSpan("web.request")
	root.SetBaggageItem("foo", "bar")
	ctx := root.Context()
	headers := http.Header{}

	carrier := HTTPHeadersCarrier(headers)
	err = tracer.Inject(ctx, carrier)
	assert.Nil(err)

	assert.Equal(headers.Get("baggage"), "foo=bar")
}

func TestExtractBaggagePropagator(t *testing.T) {
	tracer, err := newTracer()
	assert.NoError(t, err)
	defer tracer.Stop()
	headers := TextMapCarrier{
		DefaultTraceIDHeader:  "4",
		DefaultParentIDHeader: "1",
		DefaultBaggageHeader:  "foo=bar",
	}
	s, err := tracer.Extract(headers)
	assert.NoError(t, err)
	got := make(map[string]string)
	s.ForeachBaggageItem(func(k, v string) bool {
		got[k] = v
		return true
	})
	assert.Len(t, got, 1)
	assert.Equal(t, "bar", got["foo"])
}

func TestInjectBaggagePropagatorEncoding(t *testing.T) {
	assert := assert.New(t)

	propagator := NewPropagator(&PropagatorConfig{
		BaggageHeader: "baggage",
		TraceHeader:   "tid",
		ParentHeader:  "pid",
	})
	tracer, err := newTracer(WithPropagator(propagator))
	assert.NoError(err)
	defer tracer.Stop()

	root := tracer.StartSpan("web.request")
	root.SetBaggageItem("userId", "Amélie")
	root.SetBaggageItem("serverNode", "DF 28")
	headers := http.Header{}

	carrier := HTTPHeadersCarrier(headers)
	err = tracer.Inject(root.Context(), carrier)
	assert.Nil(err)
	actualBaggage := headers.Get("baggage")
	// Instead of checking equality of the whole string, assert that both key/value pairs are present.
	assert.Contains(actualBaggage, "userId=Am%C3%A9lie")
	// A space encodes as %20, as system-tests test_baggage_inject_header_D004 expects.
	// Other tracers read "+" as a literal plus sign.
	assert.Contains(actualBaggage, "serverNode=DF%2028")
}

func TestInjectBaggagePropagatorEncodingSpecialCharacters(t *testing.T) {
	assert := assert.New(t)

	propagator := NewPropagator(&PropagatorConfig{
		BaggageHeader: "baggage",
		TraceHeader:   "tid",
		ParentHeader:  "pid",
	})
	tracer, err := newTracer(WithPropagator(propagator))
	assert.NoError(err)
	defer tracer.Stop()

	root := tracer.StartSpan("web.request")
	ctx := root.Context()
	// The W3C injector drops keys outside the RFC 7230 token set, so use a
	// token key and keep the special characters in the value.
	root.SetBaggageItem("key", ",;\\()/:<=>?@[]{}")
	headers := http.Header{}

	carrier := HTTPHeadersCarrier(headers)
	err = tracer.Inject(ctx, carrier)
	assert.Nil(err)

	assert.Equal(headers.Get("baggage"), "key=%2C%3B%5C()/:<%3D>?@[]{}")
}

func TestExtractBaggagePropagatorDecoding(t *testing.T) {
	tracer, err := newTracer()
	assert.NoError(t, err)
	defer tracer.Stop()
	headers := TextMapCarrier{
		DefaultTraceIDHeader:  "4",
		DefaultParentIDHeader: "1",
		DefaultBaggageHeader:  "userId=Am%C3%A9lie,serverNode=DF%2028,room5=DF+28",
	}
	s, err := tracer.Extract(headers)
	assert.NoError(t, err)
	got := make(map[string]string)
	s.ForeachBaggageItem(func(k, v string) bool {
		got[k] = v
		return true
	})
	assert.Len(t, got, 3)
	assert.Equal(t, "Amélie", got["userId"])
	assert.Equal(t, "DF 28", got["serverNode"])
	assert.Equal(t, "DF+28", got["room5"]) // '+' is a literal, not a space
}

func TestInjectBaggageMaxItems(t *testing.T) {
	assert := assert.New(t)

	propagator := NewPropagator(&PropagatorConfig{
		BaggageHeader: "baggage",
	})
	tracer, err := newTracer(WithPropagator(propagator))
	assert.NoError(err)
	defer tracer.Stop()

	root := tracer.StartSpan("web.request")
	ctx := root.Context()

	for i := range baggageMaxItems + 2 {
		iString := strconv.Itoa(i)
		ctx.setBaggageItem("key"+iString, "val"+iString)
	}

	headers := http.Header{}

	carrier := HTTPHeadersCarrier(headers)
	err = tracer.Inject(ctx, carrier)
	assert.Nil(err)

	headerValue := headers.Get("baggage")
	items := strings.Split(headerValue, ",")
	assert.Equal(baggageMaxItems, len(items))
}

func TestInjectBaggageMaxBytes(t *testing.T) {
	assert := assert.New(t)

	propagator := NewPropagator(&PropagatorConfig{
		BaggageHeader: "baggage",
	})
	tracer, err := newTracer(WithPropagator(propagator))
	assert.NoError(err)
	defer tracer.Stop()

	root := tracer.StartSpan("web.request")
	ctx := root.Context()

	baggageItems := map[string]string{
		"key0": "o",
		"key1": strings.Repeat("a", baggageMaxBytes/3),
		"key2": strings.Repeat("b", baggageMaxBytes/3),
		"key3": strings.Repeat("c", baggageMaxBytes/3),
	}

	ctx.baggage = baggageItems
	headers := http.Header{}

	carrier := HTTPHeadersCarrier(headers)
	err = tracer.Inject(ctx, carrier)
	assert.Nil(err)

	headerValue := headers.Get("baggage")
	headerSize := len([]byte(headerValue))
	assert.LessOrEqual(headerSize, baggageMaxBytes)
}

func TestExtractBaggagePropagatorMalformedHeader(t *testing.T) {
	t.Run("missing equal sign", func(t *testing.T) {
		tracer, err := newTracer()
		assert.NoError(t, err)
		defer tracer.Stop()
		headers := TextMapCarrier{
			DefaultTraceIDHeader:  "4",
			DefaultParentIDHeader: "1",
			DefaultBaggageHeader:  "key1,key2=value2",
		}
		s, err := tracer.Extract(headers)
		assert.NoError(t, err)
		// since the header is malformed, we should not have any baggage items
		got := make(map[string]string)
		s.ForeachBaggageItem(func(k, v string) bool {
			got[k] = v
			return true
		})
		assert.Len(t, got, 0)
	})
	t.Run("missing value", func(t *testing.T) {
		tracer, err := newTracer()
		assert.NoError(t, err)
		defer tracer.Stop()
		headers := TextMapCarrier{
			DefaultTraceIDHeader:  "4",
			DefaultParentIDHeader: "1",
			DefaultBaggageHeader:  "key1=value1,key2=",
		}
		s, err := tracer.Extract(headers)
		assert.NoError(t, err)
		// since the header is malformed, we should not have any baggage items
		got := make(map[string]string)
		s.ForeachBaggageItem(func(k, v string) bool {
			got[k] = v
			return true
		})
		assert.Len(t, got, 0)
	})
	t.Run("missing key", func(t *testing.T) {
		tracer, err := newTracer()
		assert.NoError(t, err)
		defer tracer.Stop()
		headers := TextMapCarrier{
			DefaultTraceIDHeader:  "4",
			DefaultParentIDHeader: "1",
			DefaultBaggageHeader:  "key1=value1,=value2",
		}
		s, err := tracer.Extract(headers)
		assert.NoError(t, err)
		// since the header is malformed, we should not have any baggage items
		got := make(map[string]string)
		s.ForeachBaggageItem(func(k, v string) bool {
			got[k] = v
			return true
		})
		assert.Len(t, got, 0)
	})
	t.Run("missing key and value", func(t *testing.T) {
		tracer, err := newTracer()
		assert.NoError(t, err)
		defer tracer.Stop()
		headers := TextMapCarrier{
			DefaultTraceIDHeader:  "4",
			DefaultParentIDHeader: "1",
			DefaultBaggageHeader:  "=,key1=value1",
		}
		s, err := tracer.Extract(headers)
		assert.NoError(t, err)
		// since the header is malformed, we should not have any baggage items
		got := make(map[string]string)
		s.ForeachBaggageItem(func(k, v string) bool {
			got[k] = v
			return true
		})
		assert.Len(t, got, 0)
	})
	t.Run("missing key-value pair", func(t *testing.T) {
		tracer, err := newTracer()
		assert.NoError(t, err)
		defer tracer.Stop()
		headers := TextMapCarrier{
			DefaultTraceIDHeader:  "4",
			DefaultParentIDHeader: "1",
			DefaultBaggageHeader:  "key1=value1,",
		}
		s, err := tracer.Extract(headers)
		assert.NoError(t, err)
		// since the header is malformed, we should not have any baggage items
		got := make(map[string]string)
		s.ForeachBaggageItem(func(k, v string) bool {
			got[k] = v
			return true
		})
		assert.Len(t, got, 0)
	})
}

func TestExtractBaggagePropagatorMaxItems(t *testing.T) {
	tracer, err := newTracer()
	assert.NoError(t, err)
	defer tracer.Stop()

	var b strings.Builder
	for i := range baggageMaxItems + 5 {
		if i > 0 {
			b.WriteByte(',')
		}
		iStr := strconv.Itoa(i)
		b.WriteString("key" + iStr + "=val" + iStr)
	}

	headers := TextMapCarrier{
		DefaultTraceIDHeader:  "4",
		DefaultParentIDHeader: "1",
		DefaultBaggageHeader:  b.String(),
	}
	s, err := tracer.Extract(headers)
	assert.NoError(t, err)

	got := make(map[string]string)
	s.ForeachBaggageItem(func(k, v string) bool {
		got[k] = v
		return true
	})
	assert.Len(t, got, baggageMaxItems)
	for i := range baggageMaxItems {
		iStr := strconv.Itoa(i)
		assert.Equal(t, "val"+iStr, got["key"+iStr])
	}
	for i := baggageMaxItems; i < baggageMaxItems+5; i++ {
		iStr := strconv.Itoa(i)
		_, present := got["key"+iStr]
		assert.False(t, present, "key%s should not be present", iStr)
	}
}

func TestExtractBaggagePropagatorMaxBytes(t *testing.T) {
	tracer, err := newTracer()
	assert.NoError(t, err)
	defer tracer.Stop()

	// 12 items, each "keyN=" + 1000 'a's = 1005 wire bytes. Including comma
	// separators, the first 8 fit under baggageMaxBytes (8192); the 9th would
	// push the running total to 9053 > 8192, so items 8..11 are dropped.
	const itemValLen = 1000
	const numItems = 12
	const expectedKept = 8
	val := strings.Repeat("a", itemValLen)

	var b strings.Builder
	for i := range numItems {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString("key" + strconv.Itoa(i) + "=" + val)
	}

	headers := TextMapCarrier{
		DefaultTraceIDHeader:  "4",
		DefaultParentIDHeader: "1",
		DefaultBaggageHeader:  b.String(),
	}
	s, err := tracer.Extract(headers)
	assert.NoError(t, err)

	got := make(map[string]string)
	s.ForeachBaggageItem(func(k, v string) bool {
		got[k] = v
		return true
	})
	assert.Len(t, got, expectedKept)
	for i := range expectedKept {
		assert.Equal(t, val, got["key"+strconv.Itoa(i)])
	}
	for i := expectedKept; i < numItems; i++ {
		_, present := got["key"+strconv.Itoa(i)]
		assert.False(t, present, "key%d should not be present", i)
	}
}

func TestExtractBaggagePropagatorMalformedPastLimit(t *testing.T) {
	tracer, err := newTracer()
	assert.NoError(t, err)
	defer tracer.Stop()

	// baggageMaxItems valid entries followed by a malformed entry. Because
	// the malformed entry sits past the items limit it is never inspected,
	// so the valid prefix is kept (regression check on the single-pass design).
	var b strings.Builder
	for i := range baggageMaxItems {
		if i > 0 {
			b.WriteByte(',')
		}
		iStr := strconv.Itoa(i)
		b.WriteString("key" + iStr + "=val" + iStr)
	}
	b.WriteString(",malformed_no_equals_sign")

	headers := TextMapCarrier{
		DefaultTraceIDHeader:  "4",
		DefaultParentIDHeader: "1",
		DefaultBaggageHeader:  b.String(),
	}
	s, err := tracer.Extract(headers)
	assert.NoError(t, err)

	got := make(map[string]string)
	s.ForeachBaggageItem(func(k, v string) bool {
		got[k] = v
		return true
	})
	assert.Len(t, got, baggageMaxItems)
	for i := range baggageMaxItems {
		iStr := strconv.Itoa(i)
		assert.Equal(t, "val"+iStr, got["key"+iStr])
	}
}

// TestExtractOnlyBaggage runs with extractFirst=true too, and with both a
// baggage-only propagation style and the default style (datadog,tracecontext,
// baggage): it pins that a baggage-only carrier produces the exact same
// baggage-only context whether or not DD_TRACE_PROPAGATION_EXTRACT_FIRST is
// set. The default-style case is the one that matters: with extract-first, the
// datadog extractor runs first, fails with ErrSpanContextNotFound (no trace
// headers present), and that used to short-circuit straight to an error
// instead of falling through to the baggage-only context built from
// pendingBaggage.
func TestExtractOnlyBaggage(t *testing.T) {
	for _, style := range []string{"baggage", ""} { // "" leaves DD_TRACE_PROPAGATION_STYLE unset, so the default style applies
		styleName := style
		if styleName == "" {
			styleName = "default"
		}
		for _, extractFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("style=%s/extractFirst=%v", styleName, extractFirst), func(t *testing.T) {
				if style != "" {
					t.Setenv("DD_TRACE_PROPAGATION_STYLE", style)
				}
				if extractFirst {
					t.Setenv(envPropagationExtractFirst, "true")
				}
				headers := TextMapCarrier(map[string]string{
					"baggage": "foo=bar,baz=qux",
				})

				tracer, err := newTracer()
				assert.NoError(t, err)
				defer tracer.Stop()

				ctx, err := tracer.Extract(headers)
				require.NoError(t, err)
				require.NotNil(t, ctx)

				got := make(map[string]string)
				ctx.ForeachBaggageItem(func(k, v string) bool {
					got[k] = v
					return true
				})
				assert.Len(t, got, 2)
				assert.Equal(t, "bar", got["foo"])
				assert.Equal(t, "qux", got["baz"])
			})
		}
	}
}

// TestExtractBaggageFirstThenDatadog verifies that when both baggage and trace headers are present,
// the trace context (trace ID, parent ID, etc.) is extracted from trace headers, and the baggage items are properly inherited,
// specifically when baggage has a higher precedence than trace headers in the propagation style.
//
// Runs with extractFirst=true too: it pins that extractIncomingSpanContext extracts baggage
// unconditionally, independent of extractor order or of onlyExtractFirst short-circuiting the
// trace-context loop after the baggage propagator (first in this style list).
func TestExtractBaggageFirstThenDatadog(t *testing.T) {
	for _, extractFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("extractFirst=%v", extractFirst), func(t *testing.T) {
			t.Setenv("DD_TRACE_PROPAGATION_STYLE", "baggage,datadog")
			if extractFirst {
				t.Setenv(envPropagationExtractFirst, "true")
			}

			// Set up headers with both baggage and Datadog trace context
			headers := TextMapCarrier(map[string]string{
				"baggage":             "item=xyz",
				DefaultTraceIDHeader:  "12345",
				DefaultParentIDHeader: "67890",
				DefaultPriorityHeader: "1",
			})

			tracer, err := newTracer()
			assert.NoError(t, err)
			defer tracer.Stop()

			ctx, err := tracer.Extract(headers)
			assert.NoError(t, err)

			// Verify that trace context is taken from Datadog headers, despite baggage being listed first in propagation style
			expectedTraceID := traceIDFrom64Bits(12345)
			assert.Equal(t, expectedTraceID.value, ctx.traceID.value)
			assert.Equal(t, uint64(67890), ctx.spanID)

			got := make(map[string]string)
			ctx.ForeachBaggageItem(func(k, v string) bool {
				got[k] = v
				return true
			})
			assert.Len(t, got, 1)
			assert.Equal(t, "xyz", got["item"])
		})
	}
}

// TestExtractBaggageMergesWithOTBaggagePrefix pins the merge branch in
// extractIncomingSpanContext: when the Datadog extractor has already
// populated ctx.baggage from a legacy "ot-baggage-<key>" header, the W3C
// "baggage" header's items must be merged into that map, not silently
// discarded or used to replace it wholesale.
func TestExtractBaggageMergesWithOTBaggagePrefix(t *testing.T) {
	tracer, err := newTracer()
	assert.NoError(t, err)
	defer tracer.Stop()

	headers := TextMapCarrier(map[string]string{
		DefaultTraceIDHeader:                  "12345",
		DefaultParentIDHeader:                 "67890",
		DefaultBaggageHeaderPrefix + "legacy": "old",
		"baggage":                             "item=xyz",
	})

	ctx, err := tracer.Extract(headers)
	assert.NoError(t, err)

	got := make(map[string]string)
	ctx.ForeachBaggageItem(func(k, v string) bool {
		got[k] = v
		return true
	})
	assert.Len(t, got, 2)
	assert.Equal(t, "old", got["legacy"])
	assert.Equal(t, "xyz", got["item"])
}

// TestExtractFirstContinuesPastFailedExtractor is a regression test: with the
// default datadog,tracecontext,baggage order and
// DD_TRACE_PROPAGATION_EXTRACT_FIRST=true, a request that carries a valid W3C
// traceparent and a baggage header but no x-datadog-* headers must still
// extract the W3C trace context (with baggage merged in), not a baggage-only
// context. onlyExtractFirst must only stop the loop after a successful
// extraction, never after a failed one -- the Datadog extractor's
// ErrSpanContextNotFound must not prevent the tracecontext extractor from
// running.
func TestExtractFirstContinuesPastFailedExtractor(t *testing.T) {
	for _, extractFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("extractFirst=%v", extractFirst), func(t *testing.T) {
			if extractFirst {
				t.Setenv(envPropagationExtractFirst, "true")
			}
			// Default style: datadog,tracecontext,baggage. No x-datadog-* headers.
			headers := TextMapCarrier(map[string]string{
				traceparentHeader: "00-12345678901234567890123456789012-1234567890123456-01",
				"baggage":         "item=xyz",
			})

			tracer, err := newTracer()
			assert.NoError(t, err)
			defer tracer.Stop()

			ctx, err := tracer.Extract(headers)
			require.NoError(t, err)
			require.NotNil(t, ctx)

			// Must be the real W3C-derived trace context, not a baggage-only stand-in.
			assert.False(t, ctx.baggageOnly)
			assert.Equal(t, "12345678901234567890123456789012", ctx.TraceID())
			assert.Equal(t, uint64(0x1234567890123456), ctx.SpanID())

			got := make(map[string]string)
			ctx.ForeachBaggageItem(func(k, v string) bool {
				got[k] = v
				return true
			})
			assert.Len(t, got, 1)
			assert.Equal(t, "xyz", got["item"])
		})
	}
}

// TestSpanContextDebugLoggingSecurity verifies that debug logging of span context
// does not expose sensitive data from baggage or other fields.
func TestSpanContextDebugLoggingSecurity(t *testing.T) {
	// Set up a record logger to capture debug output
	tp := new(log.RecordLogger)

	// Enable debug mode to trigger the debug logging
	tracer, err := newTracer(WithLogger(tp), WithDebugMode(true))
	assert.NoError(t, err)
	defer tracer.Stop()

	// Create headers with sensitive data in baggage
	headers := TextMapCarrier(map[string]string{
		"baggage":             "api_key=secret123,password=sensitive_password,token=bearer_token_abc",
		DefaultTraceIDHeader:  "12345",
		DefaultParentIDHeader: "67890",
		DefaultPriorityHeader: "1",
	})

	// Clear any existing logs before extraction
	tp.Reset()

	// Extract span context - this should trigger the debug log
	ctx, err := tracer.Extract(headers)
	assert.NoError(t, err)
	assert.NotNil(t, ctx)

	// Verify that baggage was extracted
	got := make(map[string]string)
	ctx.ForeachBaggageItem(func(k, v string) bool {
		got[k] = v
		return true
	})
	assert.Len(t, got, 3)
	assert.Equal(t, "secret123", got["api_key"])
	assert.Equal(t, "sensitive_password", got["password"])
	assert.Equal(t, "bearer_token_abc", got["token"])

	// Check the debug logs - they should NOT contain sensitive data
	logs := tp.Logs()

	// Find the span context debug log
	var contextLog string
	for _, logEntry := range logs {
		if strings.Contains(logEntry, "Extracted span context:") {
			contextLog = logEntry
			break
		}
	}

	// The log should exist
	assert.NotEmpty(t, contextLog, "Expected to find span context debug log")

	// The log should NOT contain sensitive baggage values
	assert.NotContains(t, contextLog, "secret123", "Debug log should not expose API key")
	assert.NotContains(t, contextLog, "sensitive_password", "Debug log should not expose password")
	assert.NotContains(t, contextLog, "bearer_token_abc", "Debug log should not expose token")

	// The log should still contain useful debug information (trace ID, span ID)
	assert.Contains(t, contextLog, "67890", "Debug log should contain span ID")
	assert.Contains(t, contextLog, "traceID=", "Debug log should contain trace ID field")
	assert.Contains(t, contextLog, "hasBaggage=true", "Debug log should indicate baggage presence")
	assert.Contains(t, contextLog, "baggageCount=3", "Debug log should show baggage count")

	// This test ensures that the SafeDebugString() method is used instead of %#v
	// to prevent sensitive baggage data from being exposed in debug logs.
}

// TestConcurrentInjectTraceIDHex reproduces the data race on
// traceID.hexEncoded reported in v2.8.0-rc.2. (*traceID).HexEncoded uses an
// unsynchronized check-then-act lazy cache, so concurrent Inject callers on
// the same SpanContext (e.g. Sarama/Kafka producer fan-out) can torn-read the
// {ptr,len} string header and panic in isValidPropagatableTag with
// "invalid memory address or nil pointer dereference".
//
// It covers both hex-cache states a shared SpanContext can be in when injected
// concurrently:
//
//   - cold cache: a locally started span. newSpanContext leaves hexEncoded empty
//     unless AppSec is enabled, so every UpperHex() takes the non-caching
//     fallback. AppSec must be off here, otherwise the cache is finalized at
//     construction and this subtest would no longer exercise that path.
//   - hot cache: an extracted context. extractTextMap finalizes the traceID via
//     cacheHex, so UpperHex() returns the cached string.
//
// Run with -race to catch the write/read race directly:
//
//	go test -race -run TestConcurrentInjectTraceIDHex -count=5 ./ddtrace/tracer/
func TestConcurrentInjectTraceIDHex(t *testing.T) {
	t.Setenv(envPropagationStyleInject, "datadog")
	t.Setenv(envPropagationStyleExtract, "datadog")
	t.Setenv("DD_TRACE_128_BIT_TRACEID_GENERATION_ENABLED", "true")

	// Disable AppSec because it precomputes the trace ID hex cache when a span is
	// created. Otherwise the "cold cache" case below would not test concurrent
	// Inject's read-only fallback for an empty cache.
	tracer, _, _, stop, err := startTestTracer(t, WithAppSecEnabled(false))
	require.NoError(t, err)
	defer stop()

	// fanOutInject runs many concurrent Inject calls on the same SpanContext.
	// Under -race this surfaces any write performed on the HexEncoded read path.
	fanOutInject := func(t *testing.T, spanCtx *SpanContext) {
		const goroutines = 64
		const iterations = 200
		var wg sync.WaitGroup
		wg.Add(goroutines)
		for range goroutines {
			go func() {
				defer wg.Done()
				for range iterations {
					if err := tracer.Inject(spanCtx, TextMapCarrier(map[string]string{})); err != nil {
						t.Errorf("Inject failed: %v", err)
						return
					}
				}
			}()
		}
		wg.Wait()
	}

	t.Run("cold cache (local span)", func(t *testing.T) {
		span := tracer.StartSpan("op")
		defer span.Finish()
		spanCtx := span.Context()

		require.True(t, spanCtx.traceID.HasUpper(), "test requires a 128-bit traceID so injectTextMap calls UpperHex()")
		require.Empty(t, spanCtx.traceID.hexEncoded, "local span is expected to have a cold hex cache")

		fanOutInject(t, spanCtx)
	})

	t.Run("hot cache (extracted context)", func(t *testing.T) {
		// Round-trip through Inject/Extract so the context is built by
		// extractTextMap, which finalizes the traceID via cacheHex.
		headers := TextMapCarrier(map[string]string{})
		src := tracer.StartSpan("op")
		defer src.Finish()
		require.NoError(t, tracer.Inject(src.Context(), headers))

		extracted, err := tracer.Extract(headers)
		require.NoError(t, err)
		spanCtx := extracted

		require.True(t, spanCtx.traceID.HasUpper(), "test requires a 128-bit traceID so injectTextMap calls UpperHex()")
		require.NotEmpty(t, spanCtx.traceID.hexEncoded, "extracted context is expected to have a hot hex cache")

		fanOutInject(t, spanCtx)
	})
}

func TestComposeTracestateLLMObsPriority(t *testing.T) {
	tracer, err := newTracer()
	require.NoError(t, err)
	defer tracer.Stop()
	root := tracer.StartSpan("web.request")
	defer root.Finish()
	ctx := root.Context()
	ctx.traceID = traceIDFrom64Bits(1)
	ctx.spanID = 2

	// More LLMObs context than fits in the 256-byte dd= member.
	ctx.trace.replacePropagatingTags(map[string]string{
		keyDecisionMaker:                     "-0",
		keyPropagatedLLMObsParentID:          "12345678901234567890",
		keyPropagatedLLMObsTraceID:           "6578a1b200000000a3ce929d0e0e4736",
		keyPropagatedLLMObsSampleRate:        "0.5",
		keyPropagatedLLMObsSamplingDecision:  "0",
		keyPropagatedLLMObsMLAPP:             "a-fairly-long-ml-app-name",
		keyPropagatedLLMObsSessionID:         "a-session-id-of-some-length",
		keyPropagatedLLMObsParentAgentSpanID: "98765432109876543210",
		keyPropagatedLLMObsParentAgentName:   "an-agent-name",
	})

	// Map iteration order is random; the outcome must not be.
	for range 50 {
		dd, _, _ := strings.Cut(composeTracestate(ctx, 1, ""), ",")
		assert.LessOrEqual(t, len(dd), tracestateDDMaxSize)
		for _, want := range []string{
			"t.dm:-0",
			"t.llmobs_parent_id:12345678901234567890",
			"t.llmobs_trace_id:6578a1b200000000a3ce929d0e0e4736",
			"t.llmobs_sd:0",
			"t.llmobs_sr:0.5",
			"t.llmobs_ml_app:a-fairly-long-ml-app-name",
			"t.llmobs_sid:a-session-id-of-some-length",
		} {
			assert.Contains(t, dd, want)
		}
		assert.NotContains(t, dd, "t.llmobs_pagent_span_id:", "agent attribution gives way first")
		assert.NotContains(t, dd, "t.llmobs_pagent_name:")
	}
}

func TestAppendLLMObsTracestateTagsKeepsSamplingPairTogether(t *testing.T) {
	var b strings.Builder
	// Leave 20 bytes: enough for the ml_app entry (18) but not the sr+sd pair (30).
	b.WriteString(strings.Repeat("x", tracestateDDMaxSize-20))
	appendLLMObsTracestateTags(&b, map[string]string{
		keyPropagatedLLMObsSampleRate:       "0.5",
		keyPropagatedLLMObsSamplingDecision: "0",
		keyPropagatedLLMObsMLAPP:            "x",
	})
	out := b.String()
	assert.NotContains(t, out, "llmobs_sd")
	assert.NotContains(t, out, "llmobs_sr")
	assert.Contains(t, out, ";t.llmobs_ml_app:x")
	assert.LessOrEqual(t, len(out), tracestateDDMaxSize)
}

func TestComposeTracestateLLMObsWithoutParentID(t *testing.T) {
	tracer, err := newTracer()
	require.NoError(t, err)
	defer tracer.Stop()
	root := tracer.StartSpan("web.request")
	defer root.Finish()
	ctx := root.Context()

	// Without the linkage the tags get no priority placement, but still propagate.
	ctx.trace.replacePropagatingTags(map[string]string{
		keyPropagatedLLMObsMLAPP: "app",
	})
	dd, _, _ := strings.Cut(composeTracestate(ctx, 1, ""), ",")
	assert.Contains(t, dd, ";t.llmobs_ml_app:app")
	assert.Equal(t, 1, strings.Count(dd, "llmobs_ml_app"))
}

func BenchmarkAppendLLMObsTracestateTags(b *testing.B) {
	tags := map[string]string{
		keyDecisionMaker:                     "-0",
		keyPropagatedLLMObsParentID:          "12345678901234567890",
		keyPropagatedLLMObsTraceID:           "6578a1b200000000a3ce929d0e0e4736",
		keyPropagatedLLMObsSampleRate:        "0.5",
		keyPropagatedLLMObsSamplingDecision:  "1",
		keyPropagatedLLMObsMLAPP:             "ml-app",
		keyPropagatedLLMObsSessionID:         "session",
		keyPropagatedLLMObsParentAgentSpanID: "98765432109876543210",
		keyPropagatedLLMObsParentAgentName:   "agent",
	}
	var sb strings.Builder
	sb.Grow(tracestateDDMaxSize)
	b.ReportAllocs()
	for b.Loop() {
		sb.Reset()
		sb.WriteString("dd=s:1;p:0000000000000002")
		appendLLMObsTracestateTags(&sb, tags)
	}
}

func TestAppendLLMObsTracestateTagsForwardsDecisionWithoutRate(t *testing.T) {
	var b strings.Builder
	b.WriteString("dd=s:1")
	appendLLMObsTracestateTags(&b, map[string]string{
		keyPropagatedLLMObsSamplingDecision: "0", // arrived without its rate
	})
	assert.Equal(t, "dd=s:1;t.llmobs_sd:0", b.String())
}
