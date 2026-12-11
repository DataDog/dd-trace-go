// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package pprof2otlp

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/pprof/profile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pprofile"
	"go.opentelemetry.io/collector/pdata/pprofile/pprofileotlp"

	"github.com/DataDog/dd-trace-go/v2/profiler/internal/otlplite"
)

func TestEncode(t *testing.T) {
	gnuMapping := &profile.Mapping{
		ID: 41, File: "/test/app", BuildID: "abcdef",
		Start: 100, Limit: 200, Offset: 8, HasFunctions: true,
	}
	noBuildIDMapping := &profile.Mapping{
		ID: 42, File: filepath.Join(t.TempDir(), "no-build-id"),
		Start: 390, Limit: 420,
	}
	require.NoError(t, os.WriteFile(noBuildIDMapping.File, []byte("no build ID"), 0600))

	goFn := &profile.Function{ID: 52, Name: "main.foo", SystemName: "foo", Filename: "main.go", StartLine: 10}
	externalFn := &profile.Function{ID: 53, Name: "runtime._ExternalCode", Filename: "runtime/proc.go"}

	leaf := &profile.Location{
		ID: 63, Mapping: gnuMapping, Address: 104,
		Line: []profile.Line{{Function: goFn, Line: 13}, {Function: goFn, Line: 18}},
	}
	unknown := &profile.Location{ID: 75, Address: 400, Mapping: noBuildIDMapping}
	root := &profile.Location{ID: 74, Address: 300, Line: []profile.Line{{Function: externalFn}}}

	p := &profile.Profile{
		SampleType: []*profile.ValueType{
			{Type: "samples", Unit: "count"},
			{Type: "cpu", Unit: "nanoseconds"},
		},
		TimeNanos:     123,
		DurationNanos: 456,
		PeriodType:    &profile.ValueType{Type: "cpu", Unit: "nanoseconds"},
		Period:        10,
		Mapping:       []*profile.Mapping{gnuMapping, noBuildIDMapping},
		Function:      []*profile.Function{goFn, externalFn},
		Location:      []*profile.Location{leaf, root, unknown},
		Sample: []*profile.Sample{
			{Location: []*profile.Location{leaf, unknown, root}, Value: []int64{1, 10}, Label: map[string][]string{"private": {"value"}}},
			{Location: []*profile.Location{leaf, unknown, root}, Value: []int64{2, 20}},
		},
	}

	var buf bytes.Buffer
	require.NoError(t, p.Write(&buf))

	attrs := map[string]otlplite.Value{
		"service.name": otlplite.StringValue("cart"),
		"process.pid":  otlplite.IntValue(123),
	}
	var encoder Encoder
	wire, err := encoder.Encode([][]byte{buf.Bytes()}, attrs, "dd-trace-go", "test")
	require.NoError(t, err)

	req := pprofileotlp.NewExportRequest()
	require.NoError(t, req.UnmarshalProto(wire))
	d := req.Profiles().Dictionary()
	rp := req.Profiles().ResourceProfiles().At(0)
	sp := rp.ScopeProfiles().At(0)

	str := func(idx int32) string { return d.StringTable().At(int(idx)) }
	attr := func(idx int32) (string, pprofile.KeyValueAndUnit) {
		kv := d.AttributeTable().At(int(idx))
		return str(kv.KeyStrindex()), kv
	}

	t.Run("resource and scope", func(t *testing.T) {
		service, ok := rp.Resource().Attributes().Get("service.name")
		require.True(t, ok)
		assert.Equal(t, "cart", service.Str())

		pid, ok := rp.Resource().Attributes().Get("process.pid")
		require.True(t, ok)
		assert.Equal(t, int64(123), pid.Int())

		assert.Equal(t, "dd-trace-go", sp.Scope().Name())
		assert.Equal(t, "test", sp.Scope().Version())
	})

	t.Run("profiles and summed unlinked CPU samples", func(t *testing.T) {
		require.Equal(t, 2, sp.Profiles().Len())
		require.Equal(t, 2, d.StackTable().Len(), "stack shared by all samples and profiles")

		for i, wantType := range []string{"cpu-samples", "cpu-time"} {
			out := sp.Profiles().At(i)
			assert.Equal(t, wantType, str(out.SampleType().TypeStrindex()))
			assert.Equal(t, p.SampleType[i].Unit, str(out.SampleType().UnitStrindex()))
			assert.EqualValues(t, 123, out.Time())
			assert.EqualValues(t, 456, out.DurationNano())
			assert.EqualValues(t, 10, out.Period())
			assert.Equal(t, "cpu", str(out.PeriodType().TypeStrindex()))

			require.Equal(t, 1, out.Samples().Len())
			s := out.Samples().At(0)
			assert.Equal(t, []int64{p.Sample[0].Value[i] + p.Sample[1].Value[i]}, s.Values().AsRaw())
			assert.EqualValues(t, 1, s.StackIndex())
			assert.Zero(t, s.AttributeIndices().Len())
		}
	})

	t.Run("stack locations, mappings, and frame types", func(t *testing.T) {
		stack := d.StackTable().At(1).LocationIndices()
		require.Equal(t, 3, stack.Len())

		// Frame 0: Go function with GNU build ID mapping and inlined lines.
		loc := d.LocationTable().At(int(stack.At(0)))
		assert.EqualValues(t, 104, loc.Address())
		require.Equal(t, 1, loc.AttributeIndices().Len())
		k, kv := attr(loc.AttributeIndices().At(0))
		assert.Equal(t, "profile.frame.type", k)
		assert.Equal(t, "go", kv.Value().Str())

		mapping := d.MappingTable().At(int(loc.MappingIndex()))
		assert.EqualValues(t, 100, mapping.MemoryStart())
		require.Equal(t, 2, mapping.AttributeIndices().Len())
		k, kv = attr(mapping.AttributeIndices().At(0))
		assert.Equal(t, "process.executable.build_id.gnu", k)
		assert.Equal(t, "abcdef", kv.Value().Str())
		k, kv = attr(mapping.AttributeIndices().At(1))
		assert.Equal(t, "pprof.mapping.has_functions", k)
		assert.True(t, kv.Value().Bool())

		require.Equal(t, 2, loc.Lines().Len())
		assert.EqualValues(t, 13, loc.Lines().At(0).Line())
		fn := d.FunctionTable().At(int(loc.Lines().At(0).FunctionIndex()))
		assert.Equal(t, "main.foo", str(fn.NameStrindex()))

		// Frame 1: mapping without GNU build ID is dropped (index 0).
		rawPC := d.LocationTable().At(int(stack.At(1)))
		assert.EqualValues(t, 400, rawPC.Address())
		assert.Zero(t, rawPC.MappingIndex(), "a readable file without a build ID should not get a synthetic ID")
		assert.Zero(t, rawPC.AttributeIndices().Len())

		// Frame 2: runtime marker is not tagged as a Go frame.
		externalLoc := d.LocationTable().At(int(stack.At(2)))
		assert.EqualValues(t, 300, externalLoc.Address())
		assert.Zero(t, externalLoc.MappingIndex())
		assert.Zero(t, externalLoc.AttributeIndices().Len(), "a runtime marker does not identify the compiler of the sampled code")
	})
}

func TestEncodeInternsReachableDictionaryEntries(t *testing.T) {
	mapping := &profile.Mapping{ID: 1, File: "/app", BuildID: "abcd", Start: 100, Limit: 200}
	duplicateMapping := *mapping
	duplicateMapping.ID = 2
	otherMapping := *mapping
	otherMapping.ID, otherMapping.BuildID = 3, "def0"
	unusedMapping := &profile.Mapping{ID: 4, File: "/unused", BuildID: "unused-id"}

	fn := &profile.Function{ID: 1, Name: "app.run", Filename: "app.go", StartLine: 12}
	duplicateFn := *fn
	duplicateFn.ID = 2
	otherFn := *fn
	otherFn.ID, otherFn.StartLine = 3, 14
	unusedFn := &profile.Function{ID: 4, Name: "unused.fn"}

	loc := &profile.Location{ID: 1, Address: 120, Mapping: mapping, Line: []profile.Line{
		{Function: fn, Line: 20}, {Function: &otherFn, Line: 21},
	}}
	duplicateLoc := *loc
	duplicateLoc.ID, duplicateLoc.Mapping = 2, &duplicateMapping
	duplicateLoc.Line = []profile.Line{{Function: &duplicateFn, Line: 20}, loc.Line[1]}
	reversedLoc := *loc
	reversedLoc.ID, reversedLoc.Line = 3, []profile.Line{loc.Line[1], loc.Line[0]}
	otherLoc := *loc
	otherLoc.ID, otherLoc.Mapping = 4, &otherMapping
	unusedLoc := &profile.Location{ID: 5, Address: 999, Mapping: unusedMapping, Line: []profile.Line{{Function: unusedFn}}}

	stack := []*profile.Location{loc, &duplicateLoc, &reversedLoc, &otherLoc}
	p := &profile.Profile{
		SampleType: []*profile.ValueType{{Type: "inuse_space", Unit: "bytes"}},
		Sample:     []*profile.Sample{{Location: stack, Value: []int64{42}}},
		Mapping:    []*profile.Mapping{mapping, &duplicateMapping, &otherMapping, unusedMapping},
		Function:   []*profile.Function{fn, &duplicateFn, &otherFn, unusedFn},
		Location:   append(append([]*profile.Location{}, stack...), unusedLoc),
	}
	var buf bytes.Buffer
	require.NoError(t, p.Write(&buf))

	var encoder Encoder
	wire, err := encoder.Encode([][]byte{buf.Bytes(), buf.Bytes()}, nil, "test", "")
	require.NoError(t, err)

	req := pprofileotlp.NewExportRequest()
	require.NoError(t, req.UnmarshalProto(wire))
	data := req.Profiles()
	d := data.Dictionary()

	require.Equal(t, 3, d.MappingTable().Len())  // sentinel and two build IDs
	require.Equal(t, 3, d.FunctionTable().Len()) // sentinel and two start lines
	require.Equal(t, 4, d.LocationTable().Len()) // sentinel and three distinct locations
	require.Equal(t, 2, d.StackTable().Len())
	assert.Equal(t, 4, d.AttributeTable().Len()) // sentinel, two build IDs, and frame type
	assert.NotContains(t, d.StringTable().AsRaw(), "/unused")
	assert.NotContains(t, d.StringTable().AsRaw(), "unused.fn")

	indices := d.StackTable().At(1).LocationIndices().AsRaw()
	require.Len(t, indices, len(stack))
	assert.Equal(t, indices[0], indices[1])
	assert.ElementsMatch(t, []int32{1, 2, 3}, []int32{indices[0], indices[2], indices[3]})

	base := d.LocationTable().At(int(indices[0]))
	reversed := d.LocationTable().At(int(indices[2]))
	assert.Equal(t, base.Lines().At(0).FunctionIndex(), reversed.Lines().At(1).FunctionIndex())
	assert.Equal(t, base.Lines().At(1).FunctionIndex(), reversed.Lines().At(0).FunctionIndex())
	assert.NotEqual(t, base.MappingIndex(), d.LocationTable().At(int(indices[3])).MappingIndex())

	scopes := data.ResourceProfiles().At(0).ScopeProfiles()
	require.Equal(t, 1, scopes.Len())
	profiles := scopes.At(0).Profiles()
	require.Equal(t, 2, profiles.Len())
	first, second := profiles.At(0), profiles.At(1)
	assert.EqualValues(t, 1, first.Samples().At(0).StackIndex())
	assert.Equal(t, first.Samples().At(0).StackIndex(), second.Samples().At(0).StackIndex())
}

func TestIsGoFrame(t *testing.T) {
	for _, tc := range []struct {
		name, file string
		wantGo     bool
	}{
		{"net/http.ListenAndServe", "net/http/server.go", true},
		{"runtime.goexit", "runtime/asm_arm64.s", true},
		{"internal/runtime/atomic.Load", "internal/runtime/atomic/atomic_amd64.s", true},
		{"_External", "runtime/proc.go", false},
		{"runtime._LostExternalCode", "runtime/proc.go", false},
		{"foreign_dispatch", "dispatch.c", false},
		{"foreign_asm", "dispatch.s", false},
		{"unknown", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.wantGo, isGoFrame(tc.name, tc.file))
		})
	}
}

func TestEncoderRecoversAfterInvalidBatch(t *testing.T) {
	var encoder Encoder
	truncatedGzip := []byte{0x1f, 0x8b} // gzip magic bytes with no remaining header or data
	wire, err := encoder.Encode([][]byte{truncatedGzip}, nil, "test", "")
	require.ErrorContains(t, err, "decode pprof payload 0: decompressing: unexpected EOF")
	require.Nil(t, wire)

	p := &profile.Profile{
		SampleType: []*profile.ValueType{{Type: "samples", Unit: "count"}},
		Sample:     []*profile.Sample{{Value: []int64{42}}},
	}
	var valid bytes.Buffer
	require.NoError(t, p.Write(&valid))
	wire, err = encoder.Encode([][]byte{valid.Bytes()}, nil, "test", "")
	require.NoError(t, err)
	req := pprofileotlp.NewExportRequest()
	require.NoError(t, req.UnmarshalProto(wire))
	profiles := req.Profiles().ResourceProfiles().At(0).ScopeProfiles().At(0).Profiles()
	require.Equal(t, []int64{42}, profiles.At(0).Samples().At(0).Values().AsRaw())
}

func BenchmarkEncode(b *testing.B) {
	for _, fixture := range []string{"../pprofutils/test-fixtures/pprof.samples.cpu.001.pb.gz", "../fastdelta/testdata/big-heap.pprof"} {
		b.Run(filepath.Base(fixture), func(b *testing.B) {
			data, err := os.ReadFile(fixture)
			require.NoError(b, err)
			payloads := [][]byte{data}
			attrs := map[string]otlplite.Value{"service.name": otlplite.StringValue("my-service")}
			b.ReportAllocs()
			b.SetBytes(int64(len(data)))
			var encoder Encoder
			for b.Loop() {
				if _, err := encoder.Encode(payloads, attrs, "dd-trace-go", "test"); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
