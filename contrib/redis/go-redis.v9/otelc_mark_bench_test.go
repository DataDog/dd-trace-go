// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package redis

import (
	"testing"
	"weak"

	"github.com/redis/go-redis/v9"
)

func newWrappedNodeHook(b *testing.B) *datadogHook {
	b.Helper()
	prev := otelcEnabled
	otelcEnabled = func() bool { return true }
	b.Cleanup(func() { otelcEnabled = prev })

	c := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6379"})
	b.Cleanup(func() { _ = c.Close() })
	WrapClient(c)

	v, ok := hooks.Load(weak.Make(c))
	if !ok {
		b.Fatal("expected hook registered by WrapClient")
	}
	h, ok := v.(*datadogHook)
	if !ok {
		b.Fatalf("expected *datadogHook, got %T", v)
	}
	return h
}

func BenchmarkNodeHookMarkOrSkip(b *testing.B) {
	h := newWrappedNodeHook(b)
	ctx := b.Context()
	cmd := redis.NewStringCmd(ctx, "get", "k")

	b.ReportAllocs()
	for b.Loop() {
		next, skip := markOrSkip(ctx, h, cmd)
		if skip || next == nil {
			b.Fatal("expected standalone node hook to trace command")
		}
	}
}

func BenchmarkNodeHookMarkOrSkipPipeline(b *testing.B) {
	h := newWrappedNodeHook(b)
	ctx := b.Context()
	cmds := []redis.Cmder{
		redis.NewStringCmd(ctx, "get", "k"),
		redis.NewStatusCmd(ctx, "set", "k", "v"),
	}

	b.ReportAllocs()
	for b.Loop() {
		next, skip := markOrSkipPipeline(ctx, h, cmds)
		if skip || next == nil {
			b.Fatal("expected standalone node hook to trace pipeline")
		}
	}
}
