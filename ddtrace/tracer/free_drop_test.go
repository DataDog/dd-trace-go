// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package tracer

import (
	"errors"
	"testing"
	"time"

	"github.com/tinylib/msgp/msgp"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/samplernames"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
)

// p0Root starts a root span and forces its trace's priority to 0, standing in
// for an agent-rate-sampled P0 trace (no user trace rules configured).
func p0Root(t *testing.T, trc *tracer) *Span {
	t.Helper()
	root := trc.StartSpan("root")
	root.context.setSamplingPriority(0, samplernames.AgentRate)
	return root
}

func TestFreeDropEligible(t *testing.T) {
	t.Run("hard drop", func(t *testing.T) {
		trc, _, _, stop, err := startTestTracer(t, WithLogger(log.DiscardLogger{}), WithSamplerRate(0))
		assert.Nil(t, err)
		defer stop()
		root := trc.StartSpan("root")
		assert.True(t, trc.freeDropEligible(root.context))
	})

	t.Run("keep all", func(t *testing.T) {
		trc, _, _, stop, err := startTestTracer(t, WithLogger(log.DiscardLogger{}))
		assert.Nil(t, err)
		defer stop()
		root := trc.StartSpan("root")
		assert.False(t, trc.freeDropEligible(root.context))
	})

	t.Run("p0 no rules", func(t *testing.T) {
		trc, _, _, stop, err := startTestTracer(t, WithLogger(log.DiscardLogger{}))
		assert.Nil(t, err)
		defer stop()
		root := p0Root(t, trc)
		assert.True(t, trc.freeDropEligible(root.context))
	})

	t.Run("p0 global rate not final", func(t *testing.T) {
		trc, _, _, stop, err := startTestTracer(t, WithLogger(log.DiscardLogger{}))
		assert.Nil(t, err)
		defer stop()
		assert.True(t, trc.rulesSampling.traces.setGlobalSampleRate(0))
		root := trc.StartSpan("root")
		// The global rate makes trace rules enabled, so the priority can be
		// resampled at root finish: not final at child start.
		p, ok := root.context.SamplingPriority()
		assert.True(t, ok)
		assert.LessOrEqual(t, p, 0)
		assert.False(t, trc.freeDropEligible(root.context))
	})

	t.Run("p0 rules locked", func(t *testing.T) {
		trc, _, _, stop, err := startTestTracer(t, WithLogger(log.DiscardLogger{}))
		assert.Nil(t, err)
		defer stop()
		assert.True(t, trc.rulesSampling.traces.setGlobalSampleRate(0))
		root := trc.StartSpan("root")
		root.context.trace.setLocked(true)
		assert.True(t, trc.freeDropEligible(root.context))
	})

	t.Run("agent cannot drop p0s", func(t *testing.T) {
		trc, _, _, stop, err := startTestTracer(t, WithLogger(log.DiscardLogger{}))
		assert.Nil(t, err)
		defer stop()
		af := trc.config.agent.load()
		af.Stats = false
		af.DropP0s = false
		trc.config.agent.store(af)
		root := p0Root(t, trc)
		assert.False(t, trc.freeDropEligible(root.context))
	})

	t.Run("span rules", func(t *testing.T) {
		trc, _, _, stop, err := startTestTracer(t, WithLogger(log.DiscardLogger{}),
			WithSamplingRules(SpanSamplingRules(Rule{Rate: 1.})))
		assert.Nil(t, err)
		defer stop()
		root := p0Root(t, trc)
		assert.False(t, trc.freeDropEligible(root.context))
	})

	t.Run("ci visibility", func(t *testing.T) {
		trc, _, _, stop, err := startTestTracer(t, WithLogger(log.DiscardLogger{}))
		assert.Nil(t, err)
		defer stop()
		trc.config.internalConfig.SetCIVisibilityEnabled(true, telemetry.OriginCode)
		root := p0Root(t, trc)
		assert.False(t, trc.freeDropEligible(root.context))
	})

	t.Run("abandoned spans debug", func(t *testing.T) {
		trc, _, _, stop, err := startTestTracer(t, WithLogger(log.DiscardLogger{}), WithDebugSpansMode(time.Minute))
		assert.Nil(t, err)
		defer stop()
		root := p0Root(t, trc)
		assert.False(t, trc.freeDropEligible(root.context))
	})

	t.Run("otlp export", func(t *testing.T) {
		trc, _, _, stop, err := startTestTracer(t, WithLogger(log.DiscardLogger{}))
		assert.Nil(t, err)
		defer stop()
		trc.otlpExportMode = true
		root := p0Root(t, trc)
		assert.False(t, trc.freeDropEligible(root.context))
	})

	t.Run("rescuing", func(t *testing.T) {
		trc, _, _, stop, err := startTestTracer(t, WithLogger(log.DiscardLogger{}))
		assert.Nil(t, err)
		defer stop()
		root := p0Root(t, trc)
		root.context.trace.rescuing.Store(1)
		assert.False(t, trc.freeDropEligible(root.context))
	})

	t.Run("no trace", func(t *testing.T) {
		trc, _, _, stop, err := startTestTracer(t, WithLogger(log.DiscardLogger{}))
		assert.Nil(t, err)
		defer stop()
		assert.False(t, trc.freeDropEligible(&SpanContext{}))
	})

	t.Run("no priority", func(t *testing.T) {
		trc, _, _, stop, err := startTestTracer(t, WithLogger(log.DiscardLogger{}))
		assert.Nil(t, err)
		defer stop()
		assert.False(t, trc.freeDropEligible(&SpanContext{trace: newTrace()}))
	})
}

// TestFreeDropFilterDispatch pins the non-recording contract: storage is
// filtered, but every side effect of the tag setters still runs.
func TestFreeDropFilterDispatch(t *testing.T) {
	filteredSpan := func(t *testing.T, trc *tracer) *Span {
		t.Helper()
		s := trc.StartSpan("op")
		s.nonRecording = true
		s.freeDropKeys = trc.freeDropKeysForSpan()
		return s
	}

	t.Run("manual keep still force keeps", func(t *testing.T) {
		trc, _, _, stop, err := startTestTracer(t, WithLogger(log.DiscardLogger{}))
		assert.Nil(t, err)
		defer stop()
		s := filteredSpan(t, trc)
		s.SetTag("manual.keep", true)
		p, ok := s.context.SamplingPriority()
		assert.True(t, ok)
		assert.Equal(t, 2, p)
	})

	t.Run("component still sets integration", func(t *testing.T) {
		trc, _, _, stop, err := startTestTracer(t, WithLogger(log.DiscardLogger{}))
		assert.Nil(t, err)
		defer stop()
		s := filteredSpan(t, trc)
		s.SetTag("component", "net/http")
		assert.Equal(t, "net/http", s.integration)
	})

	t.Run("error sets the flag, drops the message", func(t *testing.T) {
		trc, _, _, stop, err := startTestTracer(t, WithLogger(log.DiscardLogger{}))
		assert.Nil(t, err)
		defer stop()
		s := filteredSpan(t, trc)
		s.SetTag("error", errors.New("boom"))
		assert.Equal(t, int32(1), s.error)
		_, ok := s.meta.Get("error.message")
		assert.False(t, ok)
	})

	t.Run("service name override still applies", func(t *testing.T) {
		trc, _, _, stop, err := startTestTracer(t, WithLogger(log.DiscardLogger{}))
		assert.Nil(t, err)
		defer stop()
		s := filteredSpan(t, trc)
		s.SetTag("service.name", "override")
		assert.Equal(t, "override", s.service)
	})

	t.Run("meta struct is skipped", func(t *testing.T) {
		trc, _, _, stop, err := startTestTracer(t, WithLogger(log.DiscardLogger{}))
		assert.Nil(t, err)
		defer stop()
		s := filteredSpan(t, trc)
		s.SetMetaStruct("_dd.stack", msgp.Raw("stack"))
		assert.Nil(t, s.metaStruct)
	})

	t.Run("flag off keeps all tags", func(t *testing.T) {
		trc, _, _, stop, err := startTestTracer(t, WithLogger(log.DiscardLogger{}), withFreeDropFilterAll())
		assert.Nil(t, err)
		defer stop()
		s := trc.StartSpan("op", Tag("custom.chaff", "x"))
		assert.False(t, s.nonRecording)
		v, ok := s.meta.Get("custom.chaff")
		assert.True(t, ok)
		assert.Equal(t, "x", v)
	})
}

// TestFreeDropKeySetRebuild pins the dynamic inputs of the whitelist: peer
// tags and additional stats tags trigger a rebuild only when they change.
func TestFreeDropKeySetRebuild(t *testing.T) {
	trc, _, _, stop, err := startTestTracer(t, WithLogger(log.DiscardLogger{}))
	assert.Nil(t, err)
	defer stop()

	first := trc.freeDropKeysForSpan()
	assert.Same(t, first, trc.freeDropKeysForSpan(), "unchanged inputs must reuse the set")

	af := trc.config.agent.load()
	af.peerTags = []string{"db.system"}
	trc.config.agent.store(af)
	second := trc.freeDropKeysForSpan()
	assert.NotSame(t, first, second)
	_, ok := second.meta["db.system"]
	assert.True(t, ok)
}

// TestFreeDropDryRunKeepsSpansRecording pins the remaining dry-run contract:
// with the flag on, children of the P0 class are still built exactly as
// before. Only the hard-drop class (decision drop, irreversible) is live
// until the upgrade triggers land.
func TestFreeDropDryRunKeepsSpansRecording(t *testing.T) {
	trc, _, _, stop, err := startTestTracer(t, WithLogger(log.DiscardLogger{}), WithFreeDrop(true))
	assert.Nil(t, err)
	defer stop()
	assert.True(t, trc.config.internalConfig.FreeDropEnabled())

	root := p0Root(t, trc)
	child := trc.StartSpan("child", ChildOf(root.Context()))
	child.SetTag("k", "v")
	child.Finish()

	assert.False(t, child.nonRecording, "the P0 class stays recording until upgrades land")
	tr := root.context.trace
	tr.mu.RLock()
	n := len(tr.spans)
	tr.mu.RUnlock()
	assert.Equal(t, 2, n)
	v, ok := child.meta.Get("k")
	assert.True(t, ok)
	assert.Equal(t, "v", v)
}
