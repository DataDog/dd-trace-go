// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package redis

import (
	"context"
	"testing"
	"weak"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
)

func enableOtelc(t *testing.T) {
	otelcEnabled = func() bool { return true }
	t.Cleanup(func() { otelcEnabled = func() bool { return false } })
}

func TestMarkOrSkip(t *testing.T) {
	ring, shard := &datadogHook{marks: true}, &datadogHook{}
	ctx := context.Background()
	get, set := redis.NewStringCmd(ctx, "get", "k"), redis.NewStatusCmd(ctx, "set", "k", "v")

	t.Run("plain build", func(t *testing.T) {
		ctx, skip := markOrSkip(ctx, ring, get)
		assert.False(t, skip)
		_, skip = markOrSkip(ctx, shard, get)
		assert.False(t, skip, "plain builds must not mark or skip")
	})

	t.Run("otelc build", func(t *testing.T) {
		enableOtelc(t)

		ctx, skip := markOrSkip(ctx, ring, get)
		assert.False(t, skip, "the first hook traces the command")
		_, skip = markOrSkip(ctx, shard, get)
		assert.True(t, skip, "a nested hook must skip the same command")
		_, skip = markOrSkip(ctx, ring, get)
		assert.False(t, skip, "the marking hook must not skip its own command")
		_, skip = markOrSkip(ctx, shard, set)
		assert.False(t, skip, "another command sent with the same context must be traced")
	})

	t.Run("otelc build pipeline", func(t *testing.T) {
		enableOtelc(t)

		ctx, skip := markOrSkipPipeline(ctx, ring, []redis.Cmder{get, set})
		assert.False(t, skip)
		_, skip = markOrSkipPipeline(ctx, shard, []redis.Cmder{set})
		assert.True(t, skip, "a node's part of the pipeline must be skipped")
		multi, exec := redis.NewStatusCmd(ctx, "multi"), redis.NewSliceCmd(ctx, "exec")
		_, skip = markOrSkipPipeline(ctx, shard, []redis.Cmder{multi, set, exec})
		assert.True(t, skip, "a node's part of a transaction, between a new MULTI and EXEC, must be skipped")
		_, skip = markOrSkipPipeline(ctx, shard, []redis.Cmder{redis.NewStringCmd(ctx, "get", "other")})
		assert.False(t, skip, "another pipeline sent with the same context must be traced")
	})
}

func TestReplaceHook(t *testing.T) {
	ctx := context.Background()
	get := redis.NewStringCmd(ctx, "get", "k")

	t.Run("plain build", func(t *testing.T) {
		client := redis.NewClient(&redis.Options{})
		defer client.Close()
		first, second := &datadogHook{}, &datadogHook{}
		replaceHook(client, first)
		replaceHook(client, second)
		_, skip := markOrSkip(ctx, first, get)
		assert.False(t, skip)
	})

	t.Run("otelc build", func(t *testing.T) {
		enableOtelc(t)
		client := redis.NewClient(&redis.Options{})
		defer client.Close()
		other := redis.NewClient(&redis.Options{})
		defer other.Close()

		auto, explicit, otherHook := &datadogHook{}, &datadogHook{}, &datadogHook{}
		replaceHook(client, auto)
		replaceHook(other, otherHook)
		replaceHook(client, explicit)

		_, skip := markOrSkip(ctx, auto, get)
		assert.True(t, skip, "the replaced hook must not trace")
		_, skip = markOrSkip(ctx, explicit, get)
		assert.False(t, skip, "the application's hook must trace")
		_, skip = markOrSkip(ctx, otherHook, get)
		assert.False(t, skip, "a hook on another client must not be replaced")
		_, skip = markOrSkipPipeline(ctx, auto, []redis.Cmder{get})
		assert.True(t, skip, "the replaced hook must not trace pipelines")
		_, skip = markOrSkipPipeline(ctx, explicit, []redis.Cmder{get})
		assert.False(t, skip, "the application's hook must trace pipelines")
	})
}

func TestWrapClientMarks(t *testing.T) {
	enableOtelc(t)

	client := redis.NewClient(&redis.Options{})
	defer client.Close()
	ring := redis.NewRing(&redis.RingOptions{})
	defer ring.Close()
	cluster := redis.NewClusterClient(&redis.ClusterOptions{})
	defer cluster.Close()

	WrapClient(client)
	WrapClient(ring)
	WrapClient(cluster)

	loadHook := func(t *testing.T, key any) *datadogHook {
		t.Helper()
		v, ok := hooks.Load(key)
		if !ok {
			t.Fatal("expected hook registered in hooks map")
		}
		return v.(*datadogHook)
	}

	assert.False(t, loadHook(t, weak.Make(client)).marks, "*redis.Client hook must not mark")
	assert.True(t, loadHook(t, weak.Make(ring)).marks, "*redis.Ring hook must mark")
	assert.True(t, loadHook(t, weak.Make(cluster)).marks, "*redis.ClusterClient hook must mark")
}

func TestNodeHookDoesNotMark(t *testing.T) {
	enableOtelc(t)
	ctx := t.Context()
	node := &datadogHook{}
	cmd := redis.NewStringCmd(ctx, "get", "k")
	cmds := []redis.Cmder{cmd}

	marked := context.WithValue(ctx, traceMarkKey{}, &traceMark{hook: &datadogHook{marks: true}, cmd: cmd})
	next, skip := markOrSkip(marked, node, cmd)
	assert.Same(t, marked, next)
	assert.True(t, skip, "a node must skip a command marked by an outer hook")
	next, skip = markOrSkipPipeline(marked, node, cmds)
	assert.Same(t, marked, next)
	assert.True(t, skip, "a node must skip a pipeline marked by an outer hook")

	t.Run("command allocations", func(t *testing.T) {
		allocs := testing.AllocsPerRun(100, func() {
			next, skip := markOrSkip(ctx, node, cmd)
			if next != ctx || skip {
				t.Fatal("a standalone hook must trace without marking")
			}
		})
		assert.Zero(t, allocs)
		t.Logf("markOrSkip allocations: %g", allocs)
	})
	t.Run("pipeline allocations", func(t *testing.T) {
		allocs := testing.AllocsPerRun(100, func() {
			next, skip := markOrSkipPipeline(ctx, node, cmds)
			if next != ctx || skip {
				t.Fatal("a standalone hook must trace without marking")
			}
		})
		assert.Zero(t, allocs)
		t.Logf("markOrSkipPipeline allocations: %g", allocs)
	})
}
