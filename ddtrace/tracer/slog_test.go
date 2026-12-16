// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024 Datadog, Inc.

package tracer

import (
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/log"
)

func Test_slogHandler(t *testing.T) {
	rl := &log.RecordLogger{}
	defer log.UseLogger(rl)()

	oldLevel := log.GetLevel()
	log.SetLevel(log.LevelInfo)
	defer log.SetLevel(oldLevel)

	l := slog.New(slogHandler{})
	l = l.With("foo", "bar")
	l = l.WithGroup("a").WithGroup("b")
	l.Debug("debug test", "n", 0)
	l.Info("info test", "n", 1)
	l.Warn("warn test", "n", 2)
	l.Error("error test", "n", 3)
	log.Flush()

	l = l.With("baz", "qux")
	l = l.WithGroup("c").WithGroup("d")
	l.Info("info test", "n", 1)

	log.Flush()

	require.Len(t, rl.Logs(), 4)
	require.Contains(t, rl.Logs()[0], "info test foo=bar a.b.n=1")
	require.Contains(t, rl.Logs()[1], "warn test foo=bar a.b.n=2")
	require.Contains(t, rl.Logs()[2], "error test foo=bar a.b.n=3")
	require.Contains(t, rl.Logs()[3], "info test foo=bar a.b.baz=qux a.b.c.d.n=1")
}

func Test_slogHandlerThreshold(t *testing.T) {
	rl := &log.RecordLogger{}
	defer log.UseLogger(rl)()
	oldLevel := log.GetLevel()
	log.SetLevel(log.LevelWarn)
	defer log.SetLevel(oldLevel)

	h := slogHandler{}
	ctx := t.Context()
	require.False(t, h.Enabled(ctx, slog.LevelDebug))
	require.False(t, h.Enabled(ctx, slog.LevelInfo))
	require.True(t, h.Enabled(ctx, slog.LevelWarn))
	require.True(t, h.Enabled(ctx, slog.LevelError))

	l := slog.New(h)
	l.Info("info test")
	l.Warn("warn test")
	require.Len(t, rl.Logs(), 1)
	require.Contains(t, rl.Logs()[0], "WARN: warn test")
}

func Test_slogHandlerCustomLevels(t *testing.T) {
	rl := &log.RecordLogger{}
	defer log.UseLogger(rl)()
	oldLevel := log.GetLevel()
	log.SetLevel(log.LevelInfo)
	defer log.SetLevel(oldLevel)

	l := slog.New(slogHandler{})
	ctx := t.Context()
	l.Log(ctx, slog.LevelInfo+1, "between info and warn")
	l.Log(ctx, slog.LevelError+4, "above error")
	log.Flush() // needed to get the error log flushed

	require.Len(t, rl.Logs(), 2)
	require.Contains(t, rl.Logs()[0], "WARN: between info and warn")
	require.Contains(t, rl.Logs()[1], "ERROR: above error")
}
