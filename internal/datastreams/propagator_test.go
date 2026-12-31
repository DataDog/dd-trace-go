// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datastreams

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func testPathway() Pathway {
	now := time.Now().Local().Truncate(time.Millisecond)
	return Pathway{
		hash:         234,
		pathwayStart: now.Add(-time.Hour),
		edgeStart:    now,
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

func BenchmarkEncodeBase64(b *testing.B) {
	p := testPathway()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = p.EncodeBase64()
	}
}

func BenchmarkDecodeBase64(b *testing.B) {
	p := testPathway()
	encoded := p.EncodeBase64()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _, _ = DecodeBase64(ctx, encoded)
	}
}

func TestPathwayFromContext(t *testing.T) {
	p := testPathway()
	ctx := ContextWithPathway(context.Background(), p)
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	valueCtx := context.WithValue(ctx, struct{}{}, "value")
	for name, ctx := range map[string]context.Context{
		"direct": ctx,
		"cancel": cancelCtx,
		"value":  valueCtx,
		"nested": context.WithValue(cancelCtx, struct{}{}, "value"),
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := PathwayFromContext(ctx)
			assert.True(t, ok)
			assert.Equal(t, p, got)
			allocs := testing.AllocsPerRun(100, func() {
				got, ok = PathwayFromContext(ctx)
			})
			assert.Zero(t, allocs)
			assert.True(t, ok)
			assert.Equal(t, p, got)
		})
	}
}

type privateParentContext struct {
	context.Context
	private string
}

func TestPathwayContextString(t *testing.T) {
	const marker = "private-parent-marker"
	parent := privateParentContext{Context: context.Background(), private: marker}
	p := testPathway()
	for name, parent := range map[string]context.Context{
		"background": context.Background(),
		"struct":     parent,
		"pointer":    &parent,
	} {
		t.Run(name, func(t *testing.T) {
			_, ctx, err := DecodeBase64(parent, p.EncodeBase64())
			assert.NoError(t, err)
			previous := context.WithValue(parent, activePathwayKey, p)
			for _, format := range []string{"%v", "%+v", "%s"} {
				got := fmt.Sprintf(format, ctx)
				assert.Equal(t, fmt.Sprintf(format, previous), got)
				assert.NotContains(t, got, marker)
			}
			got, ok := PathwayFromContext(ctx)
			assert.True(t, ok)
			assert.Equal(t, p, got)
		})
	}
}

func BenchmarkPathwayFromContext(b *testing.B) {
	ctx := ContextWithPathway(context.Background(), testPathway())
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	for name, ctx := range map[string]context.Context{
		"direct": ctx,
		"cancel": cancelCtx,
		"value":  context.WithValue(ctx, struct{}{}, "value"),
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, _ = PathwayFromContext(ctx)
			}
		})
	}
}

func BenchmarkPathwayHash(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		_ = pathwayHash(123456789, 987654321)
	}
}
