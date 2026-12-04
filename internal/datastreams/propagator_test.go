// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datastreams

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/DataDog/sketches-go/ddsketch/encoding"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testPathway() Pathway {
	now := time.Now().Local().Truncate(time.Millisecond)
	return Pathway{
		hash:         234,
		pathwayStart: now.Add(-time.Hour).UnixNano(),
		edgeStart:    now.UnixNano(),
	}
}

func TestEncode(t *testing.T) {
	p := testPathway()
	encoded := p.Encode()
	decoded, _, err := Decode(context.Background(), encoded)
	assert.Nil(t, err)
	assert.Equal(t, p, decoded)
}

func TestEncodeBase64(t *testing.T) {
	p := testPathway()
	encoded := p.EncodeBase64()
	decoded, _, err := DecodeBase64(context.Background(), encoded)
	assert.Nil(t, err)
	assert.Equal(t, p, decoded)
}

func TestEncodeMatchesDDSketchVarint(t *testing.T) {
	// Exercise putVarint64 directly across full int64 range, including the 9-byte boundary.
	for _, v := range []int64{0, 1, -1, 63, -64, 64, -65, 127, -128, 1 << 42, -(1 << 42), 1 << 56, -(1 << 56), math.MaxInt64, math.MinInt64} {
		var want []byte
		encoding.EncodeVarint64(&want, v)
		var buf [encoding.MaxVarLen64]byte
		n := putVarint64(buf[:], v)
		assert.Equal(t, want, buf[:n], "varint mismatch for %d", v)
	}

	cases := []Pathway{
		{hash: 0, pathwayStart: 0, edgeStart: 0},
		{hash: 1, pathwayStart: int64(time.Millisecond), edgeStart: -int64(time.Millisecond)},
		{hash: ^uint64(0), pathwayStart: 127 * int64(time.Millisecond), edgeStart: 128 * int64(time.Millisecond)},
		{hash: 42, pathwayStart: (1 << 42) * int64(time.Millisecond), edgeStart: -(1 << 42) * int64(time.Millisecond)},
		testPathway(),
	}
	for _, p := range cases {
		want := make([]byte, 8, 26)
		binary.LittleEndian.PutUint64(want, p.hash)
		encoding.EncodeVarint64(&want, p.pathwayStart/int64(time.Millisecond))
		encoding.EncodeVarint64(&want, p.edgeStart/int64(time.Millisecond))

		got := p.Encode()
		assert.Equal(t, want, got)
		assert.Equal(t, base64.StdEncoding.EncodeToString(want), p.EncodeBase64())

		decoded, _, err := Decode(context.Background(), got)
		require.NoError(t, err)
		assert.Equal(t, p, decoded)
	}
}

func TestDecodeBase64EdgeCases(t *testing.T) {
	p := testPathway()
	encoded := p.EncodeBase64()

	// Fallback path (> stackDecodeBase64Limit bytes) with embedded newlines ignored by StdEncoding.
	padded := strings.Repeat("\n", stackDecodeBase64Limit) + encoded
	require.Greater(t, len(padded), stackDecodeBase64Limit)
	decoded, outCtx, err := DecodeBase64(context.Background(), padded)
	require.NoError(t, err)
	assert.Equal(t, p, decoded)
	fromCtx, ok := PathwayFromContext(outCtx)
	assert.True(t, ok)
	assert.Equal(t, p, fromCtx)

	// Invalid base64 on both stack and fallback paths.
	_, _, err = DecodeBase64(context.Background(), "!!!not-base64!!!")
	assert.Error(t, err)
	_, _, err = DecodeBase64(context.Background(), strings.Repeat("!", stackDecodeBase64Limit+4))
	assert.Error(t, err)

	// Valid base64 but decoded payload shorter than 8-byte hash.
	_, _, err = DecodeBase64(context.Background(), base64.StdEncoding.EncodeToString([]byte{1, 2, 3}))
	assert.Error(t, err)
}

func TestPathwayContext(t *testing.T) {
	type otherKey struct{}

	_, ok := PathwayFromContext(nil) //nolint:staticcheck // testing nil context handling
	assert.False(t, ok)
	_, ok = PathwayFromContext(context.Background())
	assert.False(t, ok)
	assert.Panics(t, func() {
		ContextWithPathway(nil, testPathway()) //nolint:staticcheck // testing nil context panic parity
	})

	base := context.WithValue(context.Background(), otherKey{}, "keep")
	p1 := testPathway()
	ctx1 := ContextWithPathway(base, p1)

	got, ok := PathwayFromContext(ctx1)
	assert.True(t, ok)
	assert.Equal(t, p1, got)
	assert.Equal(t, "keep", ctx1.Value(otherKey{}))

	// Wrapped in a child context: PathwayFromContext must still find p1.
	wrapped := context.WithValue(ctx1, otherKey{}, "child")
	got, ok = PathwayFromContext(wrapped)
	assert.True(t, ok)
	assert.Equal(t, p1, got)
	assert.Equal(t, "child", wrapped.Value(otherKey{}))

	// Replacing a pathway on a pathwayCtx shadows p1 without mutating ctx1 or dropping parent values.
	p2 := Pathway{hash: 999, pathwayStart: p1.pathwayStart, edgeStart: p1.edgeStart + int64(time.Second)}
	ctx2 := ContextWithPathway(ctx1, p2)
	got2, ok := PathwayFromContext(ctx2)
	assert.True(t, ok)
	assert.Equal(t, p2, got2)
	assert.Equal(t, "keep", ctx2.Value(otherKey{}))

	got1, ok := PathwayFromContext(ctx1)
	assert.True(t, ok)
	assert.Equal(t, p1, got1)
}

func BenchmarkEncodeBase64(b *testing.B) {
	p := testPathway()
	for b.Loop() {
		_ = p.EncodeBase64()
	}
}

func BenchmarkDecodeBase64(b *testing.B) {
	p := testPathway()
	encoded := p.EncodeBase64()
	ctx := context.Background()
	for b.Loop() {
		_, _, _ = DecodeBase64(ctx, encoded)
	}
}
