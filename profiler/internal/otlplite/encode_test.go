// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package otlplite

import (
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pprofile/pprofileotlp"
)

func TestRequestEncoder(t *testing.T) {
	long := strings.Repeat("s", 16384) // exercises multi-byte length prefixes (>= 128 bytes)
	traceID := [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
	spanID := [8]byte{0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18}

	var enc RequestEncoder
	attrs := map[string]Value{
		"empty": StringValue(""),
		"zero":  IntValue(0),
		"false": BoolValue(false),
		"long":  StringValue(long),
	}
	enc.Reset([]byte("prefix"), attrs)

	// Encode profile data while interleaving dictionary entries across tables.
	enc.StartScope("test", "v1")
	enc.StartProfile(Profile{
		SampleType: ValueType{Type: 1, Unit: 2},
		PeriodType: ValueType{Type: 1, Unit: 2},
		Time:       math.MaxUint64,
		Duration:   999,
		Period:     -1,
	})
	enc.Sample(Sample{Stack: 1, Link: 1, Values: []int64{0, 42, -42, math.MinInt64}})
	enc.EndProfile()
	enc.EndScope()

	enc.String("one")
	enc.Mapping(Mapping{Start: 1, Limit: 2, Offset: 3, Filename: 1, Attributes: []int32{1}})
	enc.Location(Location{Mapping: 1, Address: 2, Lines: []Line{{Function: 1, Line: -3}}})
	enc.String("two")
	enc.Function(Function{Name: 1, SystemName: 2, Filename: 3, StartLine: 4})
	enc.Link(Link{TraceID: traceID, SpanID: spanID})
	enc.Attribute(DictionaryAttribute{Key: 1, Value: BoolValue(false)})
	enc.String(long)
	enc.Stack([]int32{0, 1})

	wire := enc.Finish()
	require.Equal(t, "prefix", string(wire[:6]))

	decoded := pprofileotlp.NewExportRequest()
	require.NoError(t, decoded.UnmarshalProto(wire[6:]))

	t.Run("resource and scope", func(t *testing.T) {
		r := decoded.Profiles().ResourceProfiles().At(0)
		assert.Equal(t, map[string]any{
			"empty": "",
			"zero":  int64(0),
			"false": false,
			"long":  long,
		}, r.Resource().Attributes().AsRaw())

		scope := r.ScopeProfiles().At(0)
		assert.Equal(t, "test", scope.Scope().Name())
		assert.Equal(t, "v1", scope.Scope().Version())
	})

	t.Run("profile and sample", func(t *testing.T) {
		p := decoded.Profiles().ResourceProfiles().At(0).ScopeProfiles().At(0).Profiles().At(0)
		assert.Equal(t, int32(1), p.SampleType().TypeStrindex())
		assert.Equal(t, int32(2), p.SampleType().UnitStrindex())
		assert.Equal(t, uint64(math.MaxUint64), uint64(p.Time()))
		assert.Equal(t, uint64(999), p.DurationNano())
		assert.Equal(t, int64(-1), p.Period())

		s := p.Samples().At(0)
		assert.Equal(t, int32(1), s.StackIndex())
		assert.Equal(t, int32(1), s.LinkIndex())
		assert.Equal(t, []int64{0, 42, -42, math.MinInt64}, s.Values().AsRaw())
	})

	t.Run("dictionary tables", func(t *testing.T) {
		d := decoded.Profiles().Dictionary()
		assert.Equal(t, []string{"", "one", "two", long}, d.StringTable().AsRaw())

		require.Equal(t, 2, d.MappingTable().Len())
		assert.Equal(t, []int32{1}, d.MappingTable().At(1).AttributeIndices().AsRaw())

		require.Equal(t, 2, d.LocationTable().Len())
		assert.Equal(t, int64(-3), d.LocationTable().At(1).Lines().At(0).Line())

		require.Equal(t, 2, d.FunctionTable().Len())
		assert.Equal(t, int32(2), d.FunctionTable().At(1).SystemNameStrindex())

		require.Equal(t, 2, d.LinkTable().Len())
		assert.Equal(t, traceID, [16]byte(d.LinkTable().At(1).TraceID()))
		assert.Equal(t, spanID, [8]byte(d.LinkTable().At(1).SpanID()))

		require.Equal(t, 2, d.AttributeTable().Len())
		assert.Equal(t, false, d.AttributeTable().At(1).Value().AsRaw())

		require.Equal(t, 2, d.StackTable().Len())
		assert.Equal(t, []int32{0, 1}, d.StackTable().At(1).LocationIndices().AsRaw())
	})
}

func TestRequestEncoderReset(t *testing.T) {
	var enc RequestEncoder
	enc.Reset(nil, map[string]Value{"old": StringValue("attr")})
	enc.String("old")
	enc.Attribute(DictionaryAttribute{Key: 1, Value: StringValue("old value")})
	_ = enc.Finish()

	enc.Reset(nil, nil)
	enc.String("new")
	wire := enc.Finish()

	decoded := pprofileotlp.NewExportRequest()
	require.NoError(t, decoded.UnmarshalProto(wire))

	r := decoded.Profiles().ResourceProfiles().At(0)
	assert.Empty(t, r.Resource().Attributes().AsRaw())

	d := decoded.Profiles().Dictionary()
	assert.Equal(t, []string{"", "new"}, d.StringTable().AsRaw())
	assert.Equal(t, 1, d.AttributeTable().Len())
}
