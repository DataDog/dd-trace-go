// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package pprof2otlp

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/google/pprof/profile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pprofile/pprofileotlp"

	"github.com/DataDog/dd-trace-go/v2/internal/traceprof"
)

func TestEncodeSampleLinks(t *testing.T) {
	const (
		traceA = "0123456789abcdef1023456789abcdef"
		traceB = "fedcba98765432101023456789abcdef" // differs only in the upper 64 bits
		spanA  = "72623859790382856"                // 0x0102030405060708
		spanB  = "18446744073709551615"             // 0xffffffffffffffff (math.MaxUint64)
	)
	labels := func(trace, span string) map[string][]string {
		return map[string][]string{
			traceprof.TraceID: {trace},
			traceprof.SpanID:  {span},
			"custom":          {"not exported"},
		}
	}

	loc := &profile.Location{ID: 1, Address: 42}
	cpu := &profile.Profile{
		SampleType: []*profile.ValueType{
			{Type: "samples", Unit: "count"},
			{Type: "cpu", Unit: "nanoseconds"},
		},
		Location: []*profile.Location{loc},
	}

	cases := []struct {
		desc   string
		labels map[string][]string
		linked bool
	}{
		// Valid trace/span pairs become OTLP links (with duplicate pairs sharing one link entry).
		{"valid pair A/A (1st)", labels(traceA, spanA), true},
		{"valid pair A/A (2nd, reuses link 1)", labels(traceA, spanA), true},
		{"valid pair B/A (upper 64 bits differ)", labels(traceB, spanA), true},
		{"valid pair A/B (max uint64 span)", labels(traceA, spanB), true},

		// Missing, ambiguous, or malformed pairs fall back to link 0 and are summed.
		{"no labels", nil, false},
		{"missing span ID", map[string][]string{traceprof.TraceID: {traceA}}, false},
		{"multiple trace IDs", map[string][]string{traceprof.TraceID: {traceA, traceB}, traceprof.SpanID: {spanA}}, false},
		{"invalid trace ID", labels("0123456789abcdef", spanA), false},
		{"zero span ID", labels(traceA, "0"), false},
	}

	var unlinkedSampleSum int64
	for i, tc := range cases {
		val := int64(i + 1)
		if !tc.linked {
			unlinkedSampleSum += val
		}
		cpu.Sample = append(cpu.Sample, &profile.Sample{
			Location: []*profile.Location{loc},
			Label:    tc.labels,
			Value:    []int64{val, val * 10},
		})
	}

	heap := &profile.Profile{
		SampleType: []*profile.ValueType{{Type: "inuse_space", Unit: "bytes"}},
		Location:   []*profile.Location{loc},
		Sample: []*profile.Sample{
			{Location: []*profile.Location{loc}, Label: labels(traceA, spanA), Value: []int64{100}},
			{Location: []*profile.Location{loc}, Value: []int64{200}},
		},
	}

	var cpuPayload, heapPayload bytes.Buffer
	require.NoError(t, cpu.Write(&cpuPayload))
	require.NoError(t, heap.Write(&heapPayload))

	var encoder Encoder
	wire, err := encoder.Encode([][]byte{cpuPayload.Bytes(), heapPayload.Bytes()}, nil, "dd-trace-go", "test")
	require.NoError(t, err)

	req := pprofileotlp.NewExportRequest()
	require.NoError(t, req.UnmarshalProto(wire))
	data := req.Profiles()

	t.Run("link dictionary", func(t *testing.T) {
		links := data.Dictionary().LinkTable()
		require.Equal(t, 4, links.Len(), "same pair should reuse the same dictionary entry")
		for i, want := range []struct{ trace, span string }{
			{traceA, "0102030405060708"},
			{traceB, "0102030405060708"},
			{traceA, "ffffffffffffffff"},
		} {
			link := links.At(i + 1)
			trace, span := link.TraceID(), link.SpanID()
			assert.Equal(t, want.trace, hex.EncodeToString(trace[:]))
			assert.Equal(t, want.span, hex.EncodeToString(span[:]))
		}
	})

	scopes := data.ResourceProfiles().At(0).ScopeProfiles()
	require.Equal(t, 1, scopes.Len())
	profiles := scopes.At(0).Profiles()
	require.Equal(t, 3, profiles.Len(), "2 CPU profiles + 1 heap profile in the same scope")

	t.Run("CPU samples preserve linked observations and sum unlinked ones", func(t *testing.T) {
		for typeIdx := 0; typeIdx < 2; typeIdx++ {
			samples := profiles.At(typeIdx).Samples()
			require.Equal(t, 4, samples.Len(), "same stack with different links must remain separate")
			for sampleIdx, want := range []struct {
				link   int32
				values []int64
			}{
				{1, []int64{1, 2}},
				{2, []int64{3}},
				{3, []int64{4}},
				{0, []int64{unlinkedSampleSum}},
			} {
				if typeIdx == 1 {
					for i := range want.values {
						want.values[i] *= 10
					}
				}
				sample := samples.At(sampleIdx)
				assert.Equal(t, want.link, sample.LinkIndex())
				assert.EqualValues(t, 1, sample.StackIndex())
				assert.Equal(t, want.values, sample.Values().AsRaw())
				assert.Zero(t, sample.AttributeIndices().Len())
			}
		}
	})

	t.Run("heap samples are not linked and not summed", func(t *testing.T) {
		heapSamples := profiles.At(2).Samples()
		require.Equal(t, 1, heapSamples.Len())
		assert.Zero(t, heapSamples.At(0).LinkIndex(), "heap samples must not be linked")
		assert.Equal(t, []int64{100, 200}, heapSamples.At(0).Values().AsRaw(), "heap values must not be summed")
	})
}
