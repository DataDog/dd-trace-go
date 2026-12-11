// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

// Snapshots bundle the config fields read by a single hot-path caller so they
// can be fetched under one RLock instead of one RLock per field. The win is
// not from blocking — these are all readers — but from cache-line contention
// on the RWMutex's reader counter when many goroutines call the hot path
// concurrently.
//
// Add a new struct + method below when a new hot path needs more than ~3 fields
// under the lock.

package config

type SpanStartSnapshot struct {
	ServiceName             string
	Env                     string
	Version                 string
	UniversalVersion        bool
	Hostname                string
	ReportHostname          bool
	DebugStack              bool
	DebugAbandonedSpans     bool
	ProfilerHotspotsEnabled bool
	ProfilerEndpoints       bool
	SpanPoolEnabled         bool
	// The map is the live internal map, shared with the config, not a copy.
	// Callers must not mutate it; use Config.GlobalTags() to get a safe copy.
	GlobalTags map[string]any
}

// SpanStartSnapshot returns a snapshot of the config fields read by
// tracer.StartSpan. Service mappings are not included because the lookup key
// (the resolved span service) isn't known until after this snapshot is read.
func (c *Config) SpanStartSnapshot() SpanStartSnapshot {
	// SetGlobalTag takes c.mu then globalTags's lock; read globalTags outside c.mu to avoid inversion.
	tags := c.globalTags.Get()
	c.mu.RLock()
	defer c.mu.RUnlock()
	return SpanStartSnapshot{
		ServiceName:             c.serviceName,
		Env:                     c.env,
		Version:                 c.version,
		UniversalVersion:        c.universalVersion,
		Hostname:                c.hostname,
		ReportHostname:          c.reportHostname,
		DebugStack:              c.debugStack,
		DebugAbandonedSpans:     c.debugAbandonedSpans,
		ProfilerHotspotsEnabled: c.profilerHotspots,
		ProfilerEndpoints:       c.profilerEndpoints,
		SpanPoolEnabled:         c.spanPoolEnabled,
		GlobalTags:              tags,
	}
}

type SpanFinishSnapshot struct {
	TracingEnabled       bool
	ServiceName          string
	DebugAbandonedSpans  bool
	PartialFlush         bool
	PartialFlushMinSpans int
	PeerServiceDefaults  bool
	// PeerServiceMappings is the live internal map, shared with the config, not a copy.
	// Callers must not mutate it; use Config.PeerServiceMappings() to get a safe copy.
	PeerServiceMappings     map[string]string
	IsLambdaFunction        bool
	StatsComputationEnabled bool
	HasDiscoveryFeature     bool
	OTLPSpanMetricsEnabled  bool
	OTLPExportMode          bool
	CIVisibilityEnabled     bool
	TraceProtocol           float64
	// StatsAdditionalTags is the live internal slice, shared with the config, not a copy.
	// Callers must not mutate it.
	StatsAdditionalTags []string
}

// SpanFinishSnapshot returns a snapshot of the config fields read on the
// Span.Finish hot path under a single read lock.
func (c *Config) SpanFinishSnapshot() SpanFinishSnapshot {
	// SetTracingEnabled takes c.mu then tracingEnabled's lock; read tracingEnabled outside c.mu to avoid inversion.
	tracingEnabled := c.tracingEnabled.Get()
	c.mu.RLock()
	var otlpSpanMetrics bool
	if c.otlpSpanMetricsEnabled != nil {
		otlpSpanMetrics = *c.otlpSpanMetricsEnabled
	}
	var additionalTags []string
	if c.experimentalFeaturesEnabled {
		additionalTags = c.statsAdditionalTags
	}
	_, hasDiscovery := c.featureFlags["discovery"]
	snap := SpanFinishSnapshot{
		TracingEnabled:          tracingEnabled,
		ServiceName:             c.serviceName,
		DebugAbandonedSpans:     c.debugAbandonedSpans,
		PartialFlush:            c.partialFlushEnabled,
		PartialFlushMinSpans:    c.partialFlushMinSpans,
		PeerServiceDefaults:     c.peerServiceDefaultsEnabled,
		PeerServiceMappings:     c.peerServiceMappings,
		IsLambdaFunction:        c.isLambdaFunction,
		StatsComputationEnabled: c.statsComputationEnabled,
		HasDiscoveryFeature:     hasDiscovery,
		OTLPSpanMetricsEnabled:  otlpSpanMetrics,
		OTLPExportMode:          c.otlpExportMode,
		CIVisibilityEnabled:     c.ciVisibilityEnabled,
		TraceProtocol:           c.traceProtocol,
		StatsAdditionalTags:     additionalTags,
	}
	c.mu.RUnlock()
	return snap
}
