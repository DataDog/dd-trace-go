// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"testing"

	"github.com/DataDog/dd-trace-go/v2/internal/globalconfig"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion"
	"github.com/DataDog/dd-trace-go/v2/internal/otelc"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry/telemetrytest"
	"github.com/DataDog/dd-trace-go/v2/internal/traceprof"
	"github.com/DataDog/dd-trace-go/v2/profiler"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTelemetryEnabled(t *testing.T) {
	t.Run("tracer start", func(t *testing.T) {
		telemetryClient := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(telemetryClient)()
		t.Setenv("DD_TRACE_FEATURES", "")

		// Create mock agent server with /info endpoint
		// stats_computation_enabled depends on the trace-agent exposing this endpoint
		mockAgent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/info" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(`{"endpoints": ["/v1.0/traces", "/v0.6/stats"],"client_drop_p0s":true}`))
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer mockAgent.Close()

		agentURL, err := url.Parse(mockAgent.URL)
		assert.NoError(t, err)

		Start(
			WithStatsComputation(true),
			WithDebugMode(true),
			WithService("test-serv"),
			WithEnv("test-env"),
			WithRuntimeMetrics(),
			WithPeerServiceMapping("key", "val"),
			WithPeerServiceDefaults(true),
			WithDebugStack(false),
			WithFeatureFlags(" test-feature ", "", " \t\n"),
			WithHeaderTags([]string{"key:val", "key2:val2"}),
			WithAgentAddr(agentURL.Host),
			WithSamplingRules(
				TraceSamplingRules(
					Rule{
						Tags:         map[string]string{"tag-a": "tv-a??"},
						ResourceGlob: "resource-*",
						NameGlob:     "op-name",
						ServiceGlob:  "test-serv",
						Rate:         0.1,
					},
				),
			),
		)
		defer globalconfig.SetServiceName("")
		defer Stop()

		telemetrytest.CheckConfig(t, telemetryClient.Configuration, "DD_TRACE_DEBUG", true)
		telemetrytest.CheckConfig(t, telemetryClient.Configuration, "service", "test-serv")
		telemetrytest.CheckConfig(t, telemetryClient.Configuration, "env", "test-env")
		telemetrytest.CheckConfig(t, telemetryClient.Configuration, "runtime_metrics_enabled", true)
		telemetrytest.CheckConfig(t, telemetryClient.Configuration, "stats_computation_enabled", true)
		telemetrytest.CheckConfig(t, telemetryClient.Configuration, "trace_enabled", true)
		telemetrytest.CheckConfig(t, telemetryClient.Configuration, "trace_span_attribute_schema", "")
		telemetrytest.CheckConfig(t, telemetryClient.Configuration, "trace_peer_service_defaults_enabled", true)
		telemetrytest.CheckConfig(t, telemetryClient.Configuration, "trace_peer_service_mapping", "key:val")
		telemetrytest.CheckConfig(t, telemetryClient.Configuration, "debug_stack_enabled", false)
		telemetrytest.CheckConfig(t, telemetryClient.Configuration, "orchestrion_enabled", false)
		telemetrytest.CheckConfig(t, telemetryClient.Configuration, "trace_sample_rate", nil) // default value is NaN which is sanitized to nil
		telemetrytest.CheckConfig(t, telemetryClient.Configuration, "trace_header_tags", "key:val,key2:val2")
		telemetrytest.CheckConfig(t, telemetryClient.Configuration, "trace_sample_rules",
			`[{"service":"test-serv","name":"op-name","resource":"resource-*","sample_rate":0.1,"tags":{"tag-a":"tv-a??"}}]`)
		telemetrytest.CheckConfig(t, telemetryClient.Configuration, "span_sample_rules", "[]")
		telemetrytest.CheckConfig(t, telemetryClient.Configuration, "DD_TRACE_FEATURES", "test-feature")
		for _, cfg := range telemetryClient.Configuration {
			assert.NotEmpty(t, cfg.Name)
			assert.NotEqual(t, "test-feature", cfg.Name, "feature flags should only be reported through DD_TRACE_FEATURES")
		}

		assert.NotZero(t, telemetryClient.Distribution(telemetry.NamespaceGeneral, "init_time", nil).Get())
	})

	t.Run("telemetry customer or dynamic rules", func(t *testing.T) {
		rule := TraceSamplingRules(Rule{
			Tags:         map[string]string{"tag-a": "tv-a??"},
			ResourceGlob: "resource-*",
			NameGlob:     "op-name",
			ServiceGlob:  "test-serv",
			Rate:         0.1,
		})[0]

		for _, prov := range []Provenance{Local, Customer, Dynamic} {
			if prov == Local {
				continue
			}
			rule.Provenance = prov

			telemetryClient := new(telemetrytest.RecordClient)
			defer telemetry.MockClient(telemetryClient)()
			Start(WithService("test-serv"),
				WithSamplingRules([]SamplingRule{rule}),
			)
			defer globalconfig.SetServiceName("")
			defer Stop()

			telemetrytest.CheckConfig(t, telemetryClient.Configuration, "trace_sample_rules",
				fmt.Sprintf(`[{"service":"test-serv","name":"op-name","resource":"resource-*","sample_rate":0.1,"tags":{"tag-a":"tv-a??"},"provenance":"%s"}]`, prov.String()))
		}
	})

	t.Run("telemetry local rules", func(t *testing.T) {
		rules := TraceSamplingRules(
			Rule{Tags: map[string]string{"tag-a": "tv-a??"}, ResourceGlob: "resource-*", NameGlob: "op-name", ServiceGlob: "test-serv", Rate: 0.1},
		)
		rules = append(rules, SpanSamplingRules(
			// Span rules can have only local provenance for now.
			Rule{NameGlob: "op-name", ServiceGlob: "test-serv", Rate: 0.1},
		)...)

		for i := range rules {
			rules[i].Provenance = Local
		}

		telemetryClient := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(telemetryClient)()
		Start(WithService("test-serv"),
			WithSamplingRules(rules),
		)
		defer globalconfig.SetServiceName("")
		defer Stop()

		telemetrytest.CheckConfig(t, telemetryClient.Configuration, "trace_sample_rules",
			`[{"service":"test-serv","name":"op-name","resource":"resource-*","sample_rate":0.1,"tags":{"tag-a":"tv-a??"}}]`)
		telemetrytest.CheckConfig(t, telemetryClient.Configuration, "span_sample_rules",
			`[{"service":"test-serv","name":"op-name","sample_rate":0.1}]`)
	})

	t.Run("tracer start with empty rules", func(t *testing.T) {
		telemetryClient := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(telemetryClient)()

		t.Setenv("DD_TRACE_SAMPLING_RULES", "")
		t.Setenv("DD_SPAN_SAMPLING_RULES", "")
		Start()
		defer globalconfig.SetServiceName("")
		defer Stop()

		telemetrytest.CheckConfig(t, telemetryClient.Configuration, "trace_sample_rules", "[]")
		telemetrytest.CheckConfig(t, telemetryClient.Configuration, "span_sample_rules", "[]")
	})

	t.Run("profiler start, tracer start", func(t *testing.T) {
		telemetryClient := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(telemetryClient)()
		profiler.Start()
		defer profiler.Stop()
		Start(
			WithService("test-serv"),
		)
		defer globalconfig.SetServiceName("")
		defer Stop()
		telemetrytest.CheckConfig(t, telemetryClient.Configuration, "service", "test-serv")
	})
	t.Run("orchestrion telemetry", func(t *testing.T) {
		// orchestrion.Enabled() / orchestrion.Version are build-time linker values
		// with no in-process override, so assertions track the actual build value.
		// The enabled=true branch is exercised by internal/orchestrion/_integration/.
		telemetryClient := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(telemetryClient)()

		Start()
		defer Stop()

		telemetrytest.CheckConfig(t, telemetryClient.Configuration, "orchestrion_enabled", orchestrion.Enabled())
		if orchestrion.Enabled() {
			telemetrytest.CheckConfig(t, telemetryClient.Configuration, "orchestrion_version", orchestrion.Version)
		} else {
			for _, cfg := range telemetryClient.Configuration {
				if cfg.Name == "orchestrion_version" {
					t.Fatalf("unexpected orchestrion_version telemetry entry: %+v", cfg)
				}
			}
		}
	})
	t.Run("otelc telemetry", func(t *testing.T) {
		// Like orchestrion.Enabled(), otelc.Enabled() is set at build time. The
		// enabled=true case is in internal/orchestrion/_integration/otelc.
		telemetryClient := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(telemetryClient)()

		Start()
		defer Stop()

		assert.Contains(t, telemetryClient.Configuration, telemetry.Configuration{
			Name: "otelc_enabled", Value: otelc.Enabled(), Origin: telemetry.OriginCode,
		})
	})
}

// TestRepeatStartRecordsEnvDiffOnActiveClient guards against the metric
// submitted by internal/config.RecordProductStart getting lost when a
// repeated tracer.Start call detects an env diff: startTelemetry always
// builds a new telemetry.Client, but telemetry.StartApp is a no-op if a
// client is already registered, so the pre-existing client (not the
// discarded new one) must still receive and retain the submission.
func TestRepeatStartRecordsEnvDiffOnActiveClient(t *testing.T) {
	// AppSec also calls RecordProductStart unless ForcedOff, which would
	// overwrite previous_product with "appsec" and make the assertion below
	// depend on the appsec build tag; force it off to isolate the tracer.
	t.Setenv("DD_APPSEC_ENABLED", "false")

	// Establish a baseline Start/env pair with the real telemetry client so
	// the test is independent of whatever product-start state earlier tests
	// left behind.
	Start()
	Stop()

	telemetryClient := new(telemetrytest.RecordClient)
	defer telemetry.MockClient(telemetryClient)()

	t.Setenv("DD_SERVICE", "repeat-start-env-diff-test")
	Start()
	defer Stop()

	tags := []string{"trigger_product:tracer", "previous_product:tracer"}
	sort.Strings(tags)
	key := telemetrytest.MetricKey{
		Namespace: telemetry.NamespaceGeneral,
		Name:      "config.repeat_start_env_diff",
		Tags:      strings.Join(tags, ","),
		Kind:      "count",
	}
	handle, ok := telemetryClient.Metrics[key]
	require.True(t, ok, "expected config.repeat_start_env_diff to be recorded on the active telemetry client")
	assert.Equal(t, float64(1), handle.Get())
}

// replaceTracerTelemetry swaps the active tracer's telemetry client and the
// global client for a RecordClient so Flush/Close are directly observable.
func replaceTracerTelemetry(t *testing.T) *telemetrytest.RecordClient {
	t.Helper()
	tr, ok := getGlobalTracer().(*tracer)
	require.True(t, ok, "expected concrete *tracer after Start")
	rec := new(telemetrytest.RecordClient)
	telemetry.SwapClient(rec)
	tr.telemetry = rec
	return rec
}

func TestTracerStopFlushesTelemetry(t *testing.T) {
	Start()
	defer globalconfig.SetServiceName("")
	require.NotNil(t, telemetry.GlobalClient())

	rec := replaceTracerTelemetry(t)
	Stop()

	assert.Nil(t, telemetry.GlobalClient())
	assert.True(t, rec.Stopped)
	assert.GreaterOrEqual(t, rec.Flushes, 1)
	assert.True(t, rec.Closed)
}

func TestTracerStopDoesNotStopForeignTelemetry(t *testing.T) {
	telemetryClient := new(telemetrytest.RecordClient)
	defer telemetry.MockClient(telemetryClient)()

	Start()
	defer globalconfig.SetServiceName("")

	// StartApp was a no-op because the foreign client already owns the global
	// slot, so the tracer holds a leftover client that Stop must Close.
	leftover := new(telemetrytest.RecordClient)
	tr, ok := getGlobalTracer().(*tracer)
	require.True(t, ok, "expected concrete *tracer after Start")
	if discarded := tr.telemetry; discarded != nil {
		// Close the real unused client now so its ticker does not leak; Stop
		// will Close the RecordClient stand-in so we can assert that path.
		_ = discarded.Close()
	}
	tr.telemetry = leftover

	Stop()

	// Profiler or another product already owns the global client. Stop must
	// not call StopApp on it.
	assert.False(t, telemetryClient.Stopped)
	assert.Equal(t, telemetry.Client(telemetryClient), telemetry.GlobalClient())
	// ProductStopped(tracers) must still propagate to the foreign client
	// (ProductStarted set it true during Start; Stop sets it back to false).
	assert.False(t, telemetryClient.Products[telemetry.NamespaceTracers])
	assert.True(t, leftover.Closed)
	assert.Equal(t, 0, leftover.Flushes)
	assert.False(t, leftover.Stopped)
}

func TestTracerStopKeepsTelemetryWhenProfilerStillRunning(t *testing.T) {
	Start()
	defer globalconfig.SetServiceName("")
	require.NotNil(t, telemetry.GlobalClient())

	rec := replaceTracerTelemetry(t)
	wasEnabled := traceprof.SetProfilerEnabled(true)
	defer func() {
		traceprof.SetProfilerEnabled(wasEnabled)
		telemetry.StopApp()
	}()

	Stop()

	// Profiler started after the tracer and still shares the client, so Stop
	// must flush without emitting app-stopped / clearing the global client.
	assert.NotNil(t, telemetry.GlobalClient())
	assert.GreaterOrEqual(t, rec.Flushes, 1)
	assert.False(t, rec.Closed)
	assert.False(t, rec.Stopped)
}

func TestTracerStopStopsTelemetryAfterProfilerStopped(t *testing.T) {
	Start()
	defer globalconfig.SetServiceName("")
	require.NotNil(t, telemetry.GlobalClient())

	rec := replaceTracerTelemetry(t)
	wasEnabled := traceprof.SetProfilerEnabled(true)
	defer traceprof.SetProfilerEnabled(wasEnabled)
	// The profiler started after the tracer, then stopped before tracer.Stop().
	traceprof.SetProfilerEnabled(false)

	Stop()

	// Nobody else needs the client anymore, so Stop must fully stop the app.
	assert.Nil(t, telemetry.GlobalClient())
	assert.True(t, rec.Stopped)
	assert.GreaterOrEqual(t, rec.Flushes, 1)
	assert.True(t, rec.Closed)
}
