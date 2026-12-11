// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package config

import (
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
)

func TestSpanFinishSnapshotFields(t *testing.T) {
	t.Setenv("DD_TRACE_EXPERIMENTAL_FEATURES_ENABLED", "true")
	cfg := CreateNew()

	cfg.SetTracingEnabled(false, telemetry.OriginCode)
	cfg.SetServiceName("checkout", telemetry.OriginCode)
	cfg.SetDebugAbandonedSpans(true, telemetry.OriginCode)
	cfg.SetPartialFlushEnabled(true, telemetry.OriginCode)
	cfg.SetPartialFlushMinSpans(42, telemetry.OriginCode)
	cfg.SetPeerServiceDefaultsEnabled(true, telemetry.OriginCode)
	cfg.SetPeerServiceMapping("old-peer", "new-peer", telemetry.OriginCode)
	cfg.SetIsLambdaFunction(true, telemetry.OriginCode)
	cfg.SetStatsComputationEnabled(true, telemetry.OriginCode)
	cfg.SetFeatureFlags([]string{"discovery"}, telemetry.OriginCode)
	cfg.SetOTLPSpanMetricsEnabled(true, telemetry.OriginCode)
	cfg.SetOTLPExportMode(true, telemetry.OriginCode)
	cfg.SetCIVisibilityEnabled(true, telemetry.OriginCode)
	cfg.SetTraceProtocol(TraceProtocolV1, telemetry.OriginCode)
	cfg.SetStatsAdditionalTags([]string{"env.custom", "tier"}, telemetry.OriginCode)

	snap := cfg.SpanFinishSnapshot()
	assert.False(t, snap.TracingEnabled)
	assert.Equal(t, "checkout", snap.ServiceName)
	assert.True(t, snap.DebugAbandonedSpans)
	assert.True(t, snap.PartialFlush)
	assert.Equal(t, 42, snap.PartialFlushMinSpans)
	assert.True(t, snap.PeerServiceDefaults)
	assert.Equal(t, map[string]string{"old-peer": "new-peer"}, snap.PeerServiceMappings)
	assert.True(t, snap.IsLambdaFunction)
	assert.True(t, snap.StatsComputationEnabled)
	assert.True(t, snap.HasDiscoveryFeature)
	assert.True(t, snap.OTLPSpanMetricsEnabled)
	assert.True(t, snap.OTLPExportMode)
	assert.True(t, snap.CIVisibilityEnabled)
	assert.Equal(t, TraceProtocolV1, snap.TraceProtocol)
	assert.Equal(t, []string{"env.custom", "tier"}, snap.StatsAdditionalTags)
}

func TestSpanFinishSnapshotStatsAdditionalTagsRequiresExperimental(t *testing.T) {
	cfg := CreateNew()
	cfg.SetStatsAdditionalTags([]string{"tier"}, telemetry.OriginCode)

	snap := cfg.SpanFinishSnapshot()
	assert.Nil(t, snap.StatsAdditionalTags)
}

func TestSetPeerServiceMappingCopyOnWrite(t *testing.T) {
	cfg := CreateNew()
	cfg.SetPeerServiceMapping("a", "b", telemetry.OriginCode)

	snapBefore := cfg.SpanFinishSnapshot()
	require.Equal(t, map[string]string{"a": "b"}, snapBefore.PeerServiceMappings)

	cfg.SetPeerServiceMapping("c", "d", telemetry.OriginCode)
	// Earlier snapshot must remain untouched because SetPeerServiceMapping is copy-on-write.
	assert.Equal(t, map[string]string{"a": "b"}, snapBefore.PeerServiceMappings)

	snapAfter := cfg.SpanFinishSnapshot()
	assert.Equal(t, map[string]string{"a": "b", "c": "d"}, snapAfter.PeerServiceMappings)

	// Concurrent writers and snapshot readers must be race-free under -race.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 200 {
			cfg.SetPeerServiceMapping(fmt.Sprintf("from-%d", i), fmt.Sprintf("to-%d", i), telemetry.OriginCode)
		}
	}()
	go func() {
		defer wg.Done()
		for range 200 {
			s := cfg.SpanFinishSnapshot()
			for k, v := range s.PeerServiceMappings {
				_ = k
				_ = v
			}
		}
	}()
	wg.Wait()
}
