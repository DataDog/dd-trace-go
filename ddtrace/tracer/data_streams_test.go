// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DataDog/dd-trace-go/v2/internal/dsmhttp"
	"github.com/DataDog/dd-trace-go/v2/internal/log"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tag keys the removed transaction tracking used to set. Spelled out as
// literals rather than referencing the deprecated ext constants, so this test
// pins the wire keys that must no longer appear on spans.
const (
	dsmTransactionIDTag         = "dsm.transaction.id"
	dsmTransactionCheckpointTag = "dsm.transaction.checkpoint"
)

func TestDataStreamsHTTPSwitch(t *testing.T) {
	t.Setenv("DD_INSTRUMENTATION_TELEMETRY_ENABLED", "false")
	for _, tc := range []struct {
		name, dsm, http string
		want            bool
	}{
		{name: "default"},
		{name: "dsm on", dsm: "true", want: true},
		{name: "http off", dsm: "true", http: "false"},
		{name: "dsm off", dsm: "false", http: "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.dsm != "" {
				t.Setenv("DD_DATA_STREAMS_ENABLED", tc.dsm)
			}
			if tc.http != "" {
				t.Setenv("DD_DATA_STREAMS_HTTP_ENABLED", tc.http)
			}
			require.NoError(t, Start(withNoopStats()))
			defer Stop()
			assert.Equal(t, tc.want, dsmhttp.Enabled())
			Stop()
			assert.False(t, dsmhttp.Enabled())
		})
	}

	t.Run("restart", func(t *testing.T) {
		defer Stop()
		t.Setenv("DD_DATA_STREAMS_ENABLED", "true")
		require.NoError(t, Start(withNoopStats()))
		require.NoError(t, Start(withNoopStats()))
		assert.True(t, dsmhttp.Enabled())
		t.Setenv("DD_DATA_STREAMS_HTTP_ENABLED", "false")
		require.NoError(t, Start(withNoopStats()))
		assert.False(t, dsmhttp.Enabled())
	})
}

type injectingPropagator struct{}

func (injectingPropagator) Inject(*SpanContext, any) error { return nil }

func (injectingPropagator) Extract(any) (*SpanContext, error) { return nil, ErrSpanContextNotFound }

func TestDataStreamsHTTPPropagation(t *testing.T) {
	t.Setenv("DD_INSTRUMENTATION_TELEMETRY_ENABLED", "false")
	t.Setenv("DD_DATA_STREAMS_ENABLED", "true")
	const inject, both, otel = "DD_TRACE_PROPAGATION_STYLE_INJECT", "DD_TRACE_PROPAGATION_STYLE", "OTEL_PROPAGATORS"
	for _, tc := range []struct {
		name string
		env  map[string]string
		opts []StartOption
		want bool
	}{
		{name: "default", want: true},
		{name: "inject none", env: map[string]string{inject: "none"}},
		{name: "inject upper case", env: map[string]string{inject: "NONE"}},
		{name: "style none", env: map[string]string{both: "none"}},
		{name: "otel none", env: map[string]string{otel: "none"}},
		{name: "inject none wins", env: map[string]string{inject: "none", both: "datadog"}},
		{name: "inject set wins", env: map[string]string{inject: "datadog", both: "none"}, want: true},
		{name: "none among others", env: map[string]string{inject: "none,datadog"}, want: true},
		{name: "extract none", env: map[string]string{"DD_TRACE_PROPAGATION_STYLE_EXTRACT": "none"}, want: true},
		{name: "none in code", opts: []StartOption{WithPropagator(NewPropagator(&PropagatorConfig{InjectStyle: "none"}))}},
		{name: "own propagator", env: map[string]string{inject: "none"}, opts: []StartOption{WithPropagator(injectingPropagator{})}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for key, value := range tc.env {
				t.Setenv(key, value)
			}
			require.NoError(t, Start(append(tc.opts, withNoopStats())...))
			defer Stop()
			assert.True(t, dsmhttp.Enabled())
			assert.Equal(t, tc.want, dsmhttp.Propagation())
		})
	}

	require.NoError(t, Start(withNoopStats()))
	defer Stop()
	assert.True(t, dsmhttp.Propagation())
}

func TestTrackDataStreamsTransactionIsNoop(t *testing.T) {
	t.Setenv("DD_DATA_STREAMS_ENABLED", "true")
	t.Setenv("DD_INSTRUMENTATION_TELEMETRY_ENABLED", "false")
	Start(withNoopStats())
	defer Stop()

	// The DSM processor is still running; the removed feature must simply not feed it.
	tr, ok := getGlobalTracer().(dataStreamsContainer)
	require.True(t, ok, "global tracer should implement dataStreamsContainer")
	require.NotNil(t, tr.GetDataStreamsProcessor(), "DSM processor should be non-nil when DD_DATA_STREAMS_ENABLED=true")

	fixedTime := time.Date(2024, 1, 15, 12, 0, 0, 0, time.UTC)

	t.Run("safe with no span in context", func(t *testing.T) {
		assert.NotPanics(t, func() {
			TrackDataStreamsTransaction(context.Background(), "tx-no-span", "ingested")
			TrackDataStreamsTransactionAt(context.Background(), "tx-no-span", "ingested", fixedTime)
		})
	})

	t.Run("safe with nil context", func(t *testing.T) {
		assert.NotPanics(t, func() {
			//nolint:staticcheck // SA1012: passing a nil context is exactly what this asserts is safe.
			TrackDataStreamsTransaction(nil, "tx-nil-ctx", "ingested")
		})
	})

	t.Run("does not tag the active span", func(t *testing.T) {
		span, ctx := StartSpanFromContext(context.Background(), "test.op")
		defer span.Finish()

		TrackDataStreamsTransaction(ctx, "tx-span-tag", "processed")
		TrackDataStreamsTransactionAt(ctx, "tx-at-span", "delivered", fixedTime)

		s, ok := SpanFromContext(ctx)
		require.True(t, ok)
		_, ok = s.meta.Get(dsmTransactionIDTag)
		assert.False(t, ok, "transaction tracking was removed; %s must not be set", dsmTransactionIDTag)
		_, ok = s.meta.Get(dsmTransactionCheckpointTag)
		assert.False(t, ok, "transaction tracking was removed; %s must not be set", dsmTransactionCheckpointTag)
	})
}

func TestTrackDataStreamsTransactionWarnsOnce(t *testing.T) {
	// Reset the package-level guards so this test does not depend on whether
	// another test in this package called the deprecated functions first.
	warnTrackTransactionOnce = sync.Once{}
	warnTrackTransactionAtOnce = sync.Once{}

	t.Setenv("DD_DATA_STREAMS_ENABLED", "true")
	t.Setenv("DD_INSTRUMENTATION_TELEMETRY_ENABLED", "false")
	tp := new(log.RecordLogger)
	Start(withNoopStats(), WithLogger(tp))
	defer Stop()
	tp.Reset()

	fixedTime := time.Date(2024, 1, 15, 12, 0, 0, 0, time.UTC)
	for range 3 {
		TrackDataStreamsTransaction(context.Background(), "tx-1", "ingested")
		TrackDataStreamsTransactionAt(context.Background(), "tx-1", "ingested", fixedTime)
	}

	logs := strings.Join(tp.Logs(), "\n")
	assert.Equal(t, 1, strings.Count(logs, "TrackDataStreamsTransaction is a no-op"),
		"expected exactly one warning for TrackDataStreamsTransaction, got logs:\n%s", logs)
	assert.Equal(t, 1, strings.Count(logs, "TrackDataStreamsTransactionAt is a no-op"),
		"expected exactly one warning for TrackDataStreamsTransactionAt, got logs:\n%s", logs)
	assert.Contains(t, logs, "transaction tracking has been removed")
}

type ownRequestsRoundTripper struct {
	mu      sync.Mutex
	allowed map[string]bool
}

func (rt *ownRequestsRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
		req.Body.Close()
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.allowed[req.URL.Path] = rt.allowed[req.URL.Path] || dsmhttp.Allowed(req.Context())
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{
			"endpoints":["/v0.4/traces","/v0.6/stats","/v0.7/config","/telemetry/proxy/"],
			"client_drop_p0s":true
		}`)),
	}, nil
}

func TestOwnRequestsSkipDataStreams(t *testing.T) {
	t.Setenv("DD_DATA_STREAMS_ENABLED", "true")
	t.Setenv("DD_INSTRUMENTATION_TELEMETRY_ENABLED", "true")
	dsmhttp.SetEnabled(true)
	defer dsmhttp.SetEnabled(false)

	rt := &ownRequestsRoundTripper{allowed: map[string]bool{}}
	require.NoError(t, Start(WithHTTPClient(&http.Client{Transport: rt}), WithStatsComputation(true), WithLogStartup(true), withNoopStats()))
	StartSpan("web.request").Finish()
	SetDataStreamsCheckpoint(context.Background(), "direction:in", "type:http")
	Flush()
	Stop()

	rt.mu.Lock()
	defer rt.mu.Unlock()
	for _, path := range []string{
		"/info",
		"/v0.4/traces",
		"/v0.6/stats",
		"/v0.7/config",
		"/v0.1/pipeline_stats",
		"/telemetry/proxy/api/v2/apmtelemetry",
	} {
		assert.Contains(t, rt.allowed, path)
	}
	for path, allowed := range rt.allowed {
		assert.False(t, allowed, path)
	}
}

func TestCIVisibilityRequestsSkipDataStreams(t *testing.T) {
	dsmhttp.SetEnabled(true)
	defer dsmhttp.SetEnabled(false)
	rt := &ownRequestsRoundTripper{allowed: map[string]bool{}}
	cfg, err := newTestConfig(WithHTTPClient(&http.Client{Transport: rt}))
	require.NoError(t, err)
	transport := newCiVisibilityTransport(cfg)
	transport.testCycleURLPath = "http://agent.test/citestcycle"
	rt.allowed = map[string]bool{}
	_, err = transport.send(newSingleEventCIVisibilityPayload(t))
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"/citestcycle": false}, rt.allowed)
}

func TestStartupCheckSkipsDataStreams(t *testing.T) {
	dsmhttp.SetEnabled(true)
	defer dsmhttp.SetEnabled(false)
	rt := &ownRequestsRoundTripper{allowed: map[string]bool{}}
	require.NoError(t, checkEndpoint(&http.Client{Transport: rt}, "http://agent.test/v0.4/traces", traceProtocolV04, nil))
	assert.Equal(t, map[string]bool{"/v0.4/traces": false}, rt.allowed)
}
