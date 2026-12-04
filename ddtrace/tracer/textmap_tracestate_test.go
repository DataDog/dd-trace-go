// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTracestateSizeBounded covers the tracestate header: the header as a
// whole, and each non-dd vendor entry within it, must be size-bounded both
// when a header is first extracted and stored, and when it is later
// recomposed for injection.
func TestTracestateSizeBounded(t *testing.T) {
	t.Run("extract_bounds_oversized_vendor", func(t *testing.T) {
		t.Setenv(envPropagationStyle, "tracecontext")
		tr, err := newTracer()
		require.NoError(t, err)
		defer tr.Stop()

		oversizedVendor := strings.Repeat("A", 65000)
		headers := TextMapCarrier{
			traceparentHeader: "00-00000000000000000000000000000004-2222222222222222-01",
			tracestateHeader:  "vendor=" + oversizedVendor,
		}
		sctx, err := tr.Extract(headers)
		require.NoError(t, err)

		stored := sctx.trace.propagatingTag(tracestateHeader)
		assert.NotContains(t, stored, oversizedVendor)
	})

	t.Run("extract_bounds_oversized_member_under_total_cap", func(t *testing.T) {
		t.Setenv(envPropagationStyle, "tracecontext")
		tr, err := newTracer()
		require.NoError(t, err)
		defer tr.Stop()

		oversizedMember := "vendor=" + strings.Repeat("B", 520)
		raw := "dd=s:2;o:rum," + oversizedMember + ",othervendor=t61rcWkgMzE"
		require.Less(t, len(raw), tracestateMaxSize)
		require.Greater(t, len(oversizedMember), tracestateMemberMaxSize)

		headers := TextMapCarrier{
			traceparentHeader: "00-00000000000000000000000000000004-2222222222222222-01",
			tracestateHeader:  raw,
		}
		sctx, err := tr.Extract(headers)
		require.NoError(t, err)

		stored := sctx.trace.propagatingTag(tracestateHeader)
		assert.NotContains(t, stored, oversizedMember)
		assert.Contains(t, stored, "dd=s:2;o:rum")
		assert.Contains(t, stored, "othervendor=t61rcWkgMzE")
	})

	t.Run("extract_keeps_valid_small_tracestate", func(t *testing.T) {
		t.Setenv(envPropagationStyle, "tracecontext")
		tr, err := newTracer()
		require.NoError(t, err)
		defer tr.Stop()

		raw := "dd=s:2;o:rum,othervendor=t61rcWkgMzE"
		headers := TextMapCarrier{
			traceparentHeader: "00-00000000000000000000000000000004-2222222222222222-01",
			tracestateHeader:  raw,
		}
		sctx, err := tr.Extract(headers)
		require.NoError(t, err)
		assert.Equal(t, raw, sctx.trace.propagatingTag(tracestateHeader))
	})

	t.Run("inject_bounds_oversized_member", func(t *testing.T) {
		t.Setenv(envPropagationStyle, "tracecontext")
		tr, err := newTracer()
		require.NoError(t, err)
		defer tr.Stop()

		oversizedVendor := strings.Repeat("A", 65000)
		ctx := &SpanContext{traceID: traceIDFrom64Bits(1), spanID: 1, isRemote: true}
		setPropagatingTag(ctx, tracestateHeader, "vendor="+oversizedVendor)

		out := TextMapCarrier{}
		require.NoError(t, tr.Inject(ctx, out))
		assert.NotContains(t, out[tracestateHeader], oversizedVendor)
	})

	t.Run("inject_bounds_total_recomposed_size", func(t *testing.T) {
		t.Setenv(envPropagationStyle, "tracecontext")
		tr, err := newTracer()
		require.NoError(t, err)
		defer tr.Stop()

		members := make([]string, 0, 8)
		for range 8 {
			members = append(members, "v="+strings.Repeat("A", 500))
		}
		oldState := strings.Join(members, ",")
		require.LessOrEqual(t, len(oldState), tracestateMaxSize)

		ctx := &SpanContext{traceID: traceIDFrom64Bits(1), spanID: 1, isRemote: true}
		ctx.origin = strings.Repeat("x", 100)
		setPropagatingTag(ctx, tracestateHeader, oldState)

		out := TextMapCarrier{}
		require.NoError(t, tr.Inject(ctx, out))
		assert.LessOrEqual(t, len(out[tracestateHeader]), tracestateMaxSize)
		assert.True(t, strings.HasPrefix(out[tracestateHeader], "dd=s:"))
	})
}
