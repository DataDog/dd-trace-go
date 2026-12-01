// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package profiler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pprofile/pprofileotlp"

	"github.com/DataDog/dd-trace-go/v2/internal/log"
)

func configureOTLPTestProfiler(t *testing.T, endpoint string) {
	t.Helper()
	t.Setenv("OTEL_PROFILES_EXPORTER", "otlp")
	t.Setenv("DD_PROFILING_ENABLED", "true")
	t.Setenv("DD_PROFILING_AGENTLESS", "false")
	t.Setenv("OTEL_EXPORTER_OTLP_PROFILES_ENDPOINT", endpoint)
}

func TestOTLPProfiler(t *testing.T) {
	// A configured Datadog API key must not be sent to the OTLP endpoint.
	// TODO(nick): _unless_ agentless mode is enabled? see dd-trace-js
	t.Setenv("DD_API_KEY", strings.Repeat("a", 32))
	t.Setenv("DD_ENV", "prod")
	// Clear the dedicated version setting so the version tag supplies the value.
	t.Setenv("DD_VERSION", "")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "team=otel-team,service.name=otel-service,service.instance.id=instance,deployment.environment=legacy,telemetry.sdk.name=opentelemetry")
	t.Setenv("DD_TAGS", "team:billing,tag:value,env:tag-env,version:1.2.3")
	t.Setenv("OTEL_EXPORTER_OTLP_PROFILES_HEADERS", "X-Tenant=some%20tenant")

	// Use the Collector's decoder on the receiving side, independently of
	// how the profiler produces the request.
	requests := make(chan pprofileotlp.ExportRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Ignore any separate instrumentation telemetry requests.
		if r.URL.Path != "/custom" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "keep=yes", r.URL.RawQuery)
		assert.Equal(t, "application/x-protobuf", r.Header.Get("Content-Type"))
		assert.Equal(t, "some tenant", r.Header.Get("X-Tenant"))
		assert.Empty(t, r.Header.Get("DD-API-KEY"))
		assert.Empty(t, r.Header.Get(headerEVPOrigin))
		data, err := io.ReadAll(r.Body)
		if !assert.NoError(t, err) {
			return
		}
		req := pprofileotlp.NewExportRequest()
		if assert.NoError(t, req.UnmarshalProto(data)) {
			select {
			case requests <- req:
			default:
			}
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	configureOTLPTestProfiler(t, server.URL+"/custom?keep=yes")
	require.NoError(t, Start(
		WithService("checkout"), WithPeriod(10*time.Millisecond), WithLogStartup(false),
	))
	defer Stop()

	req := <-requests
	data := req.Profiles()
	strs := data.Dictionary().StringTable()
	rsrc := data.ResourceProfiles().At(0)
	attrs := rsrc.Resource().Attributes().AsRaw()
	for _, attr := range []struct{ k, v string }{
		// The SDK name identifies the exporter, not the configured resource.
		{"telemetry.sdk.name", "datadog"},
		// WithService takes priority over OTEL_RESOURCE_ATTRIBUTES
		{"service.name", "checkout"},
		// DD_ENV takes priority over DD_TAGS and OTEL_RESOURCE_ATTRIBUTES
		{"deployment.environment.name", "prod"},
		// DD_TAGS takes priority over OTEL_RESOURCE_ATTRIBUTES
		{"team", "billing"},
		{"tag", "value"},
		{"service.version", "1.2.3"},
		// Preserved from OTEL_RESOURCE_ATTRIBUTES
		{"service.instance.id", "instance"},
	} {
		assert.Equal(t, attr.v, attrs[attr.k], "attribute %s", attr.k)
	}
	for _, k := range []string{"deployment.environment", "env", "version"} {
		assert.NotContains(t, attrs, k)
	}

	require.Equal(t, 1, rsrc.ScopeProfiles().Len())
	profiles := rsrc.ScopeProfiles().At(0).Profiles()
	var types []string
	for j := 0; j < profiles.Len(); j++ {
		p := profiles.At(j)
		types = append(types, strs.At(int(p.SampleType().TypeStrindex())))
		assert.NotZero(t, p.Time())
	}
	assert.ElementsMatch(t, []string{"cpu-samples", "cpu-time", "alloc-samples", "alloc-size", "heap-live-samples", "heap-live-size"}, types)
}

func TestOTLPUnsupportedEndpointLogsShutdown(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	configureOTLPTestProfiler(t, server.URL)

	logs := new(log.RecordLogger)
	defer log.UseLogger(logs)()
	require.NoError(t, Start(WithProfileTypes(HeapProfile), WithPeriod(25*time.Millisecond), WithLogStartup(false)))
	defer Stop()
	for !strings.Contains(strings.Join(logs.Logs(), "\n"), "Stopping profiler:") {
		time.Sleep(10 * time.Millisecond)
	}
}

func TestOTLPRejectsAgentlessMode(t *testing.T) {
	// TODO: I think we actually do want to support this?
	t.Setenv("OTEL_PROFILES_EXPORTER", "otlp")
	t.Setenv("DD_PROFILING_AGENTLESS", "true")
	t.Setenv("DD_API_KEY", "")
	for _, endpoint := range []string{"", "https://collector.example/profiles"} {
		t.Setenv("OTEL_EXPORTER_OTLP_PROFILES_ENDPOINT", endpoint)
		err := Start(WithLogStartup(false))
		Stop()
		require.ErrorContains(t, err, "DD_PROFILING_AGENTLESS=true is not supported with OTEL_PROFILES_EXPORTER=otlp")
	}
}

func TestOTLPRetriesTransientFailure(t *testing.T) {
	bodies := make(chan []byte, 2)
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n > 2 {
			return
		}
		body, err := io.ReadAll(r.Body)
		if !assert.NoError(t, err) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
		} else {
			w.WriteHeader(http.StatusOK)
		}
		bodies <- body
	}))
	defer server.Close()
	configureOTLPTestProfiler(t, server.URL)
	require.NoError(t, Start(WithProfileTypes(HeapProfile), WithPeriod(50*time.Millisecond), WithLogStartup(false)))
	defer Stop()

	first, second := <-bodies, <-bodies
	assert.NotEmpty(t, first)
	assert.Equal(t, first, second, "retry should deliver the same encoded payload")
}

func TestOTLPLogsPartialSuccess(t *testing.T) {
	resp := pprofileotlp.NewExportResponse()
	resp.PartialSuccess().SetRejectedProfiles(1)
	resp.PartialSuccess().SetErrorMessage("invalid profile")
	wire, err := resp.MarshalProto()
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(wire)
	}))
	defer server.Close()
	configureOTLPTestProfiler(t, server.URL)

	logs := new(log.RecordLogger)
	defer log.UseLogger(logs)()
	require.NoError(t, Start(WithProfileTypes(HeapProfile), WithPeriod(50*time.Millisecond), WithLogStartup(false)))
	defer Stop()
	for !strings.Contains(strings.Join(logs.Logs(), "\n"), "OTLP endpoint rejected 1 profiles") {
		log.Flush()
		time.Sleep(10 * time.Millisecond)
	}
}
