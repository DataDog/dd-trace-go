// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package tracer

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry/telemetrytest"
)

// TestTraceProtocolDowngradeLog checks that a denied v1 request warns only
// when v1 was set explicitly, not when it is the default.
func TestTraceProtocolDowngradeLog(t *testing.T) {
	v04OnlyAgent := func() *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/info" {
				w.Write([]byte(`{"endpoints":["/v0.4/traces"],"client_drop_p0s":true}`))
			}
		}))
	}

	t.Run("explicit v1 denied warns", func(t *testing.T) {
		t.Setenv("DD_TRACE_AGENT_PROTOCOL_VERSION", "1.0")
		srv := v04OnlyAgent()
		defer srv.Close()
		u, err := url.Parse(srv.URL)
		require.NoError(t, err)

		tp := new(log.RecordLogger)
		trc, err := newTracer(WithAgentAddr(u.Host), WithLogger(tp))
		require.NoError(t, err)
		defer trc.Stop()

		found := false
		for _, l := range tp.Logs() {
			if strings.Contains(l, "WARN") && strings.Contains(l, "trace protocol v1.0 was requested") {
				found = true
			}
		}
		assert.True(t, found, "expected a WARN log for a denied explicit v1 request; got: %v", tp.Logs())
	})

	t.Run("defaulted v1 denied logs at debug not warn", func(t *testing.T) {
		srv := v04OnlyAgent()
		defer srv.Close()
		u, err := url.Parse(srv.URL)
		require.NoError(t, err)

		tp := new(log.RecordLogger)
		trc, err := newTracer(WithAgentAddr(u.Host), WithLogger(tp), WithDebugMode(true))
		require.NoError(t, err)
		defer trc.Stop()

		for _, l := range tp.Logs() {
			assert.NotContains(t, l, "trace protocol v1.0 was requested", "a defaulted (not explicitly requested) v1 must never warn")
		}
	})

	t.Run("explicit v0.4 requested no denial log", func(t *testing.T) {
		t.Setenv("DD_TRACE_AGENT_PROTOCOL_VERSION", "0.4")
		srv := v04OnlyAgent()
		defer srv.Close()
		u, err := url.Parse(srv.URL)
		require.NoError(t, err)

		tp := new(log.RecordLogger)
		trc, err := newTracer(WithAgentAddr(u.Host), WithLogger(tp), WithDebugMode(true))
		require.NoError(t, err)
		defer trc.Stop()

		for _, l := range tp.Logs() {
			assert.NotContains(t, l, "trace protocol v1.0 was requested")
			assert.NotContains(t, l, "does not expose the")
		}
	})

	t.Run("credentials in agent URL are redacted", func(t *testing.T) {
		t.Setenv("DD_TRACE_AGENT_PROTOCOL_VERSION", "1.0")
		srv := v04OnlyAgent()
		defer srv.Close()
		u, err := url.Parse(srv.URL)
		require.NoError(t, err)
		// Use the env var. WithAgentURL drops userinfo, so no secret would reach the log.
		t.Setenv("DD_TRACE_AGENT_URL", "http://user:s3cret@"+u.Host)

		tp := new(log.RecordLogger) // deliberately no Ignore(commonLogIgnore...)
		trc, err := newTracer(WithLogger(tp))
		require.NoError(t, err)
		defer trc.Stop()

		found := false
		for _, l := range tp.Logs() {
			if strings.Contains(l, "trace protocol v1.0 was requested") {
				found = true
				assert.NotContains(t, l, "s3cret")
				assert.Contains(t, l, "user:xxxxx@") // url.Redacted's marker
			}
		}
		assert.True(t, found, "expected a WARN for the denied explicit v1 request; got: %v", tp.Logs())
	})

	t.Run("unreachable agent does not claim a missing endpoint", func(t *testing.T) {
		t.Setenv("DD_TRACE_AGENT_PROTOCOL_VERSION", "1.0")
		// Port 9 refuses the connection, so v1 support stays unknown.
		t.Setenv("DD_TRACE_AGENT_URL", "http://127.0.0.1:9")

		tp := new(log.RecordLogger)
		trc, err := newTracer(WithLogger(tp))
		require.NoError(t, err)
		defer trc.Stop()

		for _, l := range tp.Logs() {
			assert.NotContains(t, l, "does not expose the",
				"an unreachable agent must not be reported as lacking /v1.0/traces")
		}
	})

	t.Run("OTLP export mode with denied v1 does not warn", func(t *testing.T) {
		t.Setenv("DD_TRACE_AGENT_PROTOCOL_VERSION", "1.0")
		srv := v04OnlyAgent()
		defer srv.Close()
		u, err := url.Parse(srv.URL)
		require.NoError(t, err)

		tp := new(log.RecordLogger)
		trc, err := newTracer(WithAgentAddr(u.Host), WithLogger(tp), func(c *config) {
			c.internalConfig.SetOTLPExportMode(true, internalconfig.OriginCode)
		})
		require.NoError(t, err)
		defer trc.Stop()

		for _, l := range tp.Logs() {
			assert.NotContains(t, l, "trace protocol v1.0 was requested",
				"no Datadog trace payload is ever sent in OTLP export mode, so a denied v1 must not warn")
		}
	})

	t.Run("pre-7.28 agent (404 on /info) denies v1 and warns", func(t *testing.T) {
		t.Setenv("DD_TRACE_AGENT_PROTOCOL_VERSION", "1.0")
		// A 404 on /info means the Agent is too old for v1.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/info" {
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()
		u, err := url.Parse(srv.URL)
		require.NoError(t, err)

		tp := new(log.RecordLogger)
		trc, err := newTracer(WithAgentAddr(u.Host), WithLogger(tp))
		require.NoError(t, err)
		defer trc.Stop()

		found := false
		for _, l := range tp.Logs() {
			if strings.Contains(l, "WARN") && strings.Contains(l, "trace protocol v1.0 was requested") {
				found = true
			}
		}
		assert.True(t, found, "a 404 on /info denies v1 just like an advertised endpoint list without it; got: %v", tp.Logs())
	})
}

// TestOTLPExportModeDoesNotOverrideRequestedProtocolTelemetry checks that, in
// OTLP mode, /info never replaces the requested protocol in telemetry.
func TestOTLPExportModeDoesNotOverrideRequestedProtocolTelemetry(t *testing.T) {
	telemetryClient := new(telemetrytest.RecordClient)
	defer telemetry.MockClient(telemetryClient)()

	t.Setenv("DD_TRACE_AGENT_PROTOCOL_VERSION", "1.0")
	agent := startTestAgent(t)
	agent.SetInfo(`{"endpoints":["/v0.4/traces","/v0.6/stats"],"client_drop_p0s":true}`)

	tr := newTracerTest(t, agent, func(c *config) {
		c.internalConfig.SetOTLPExportMode(true, internalconfig.OriginCode)
	})
	defer stopTracerTest(tr)

	require.False(t, tr.config.usesAgentTraceWriter(), "sanity check: OTLP export mode must not select the agent writer")

	// Also cover the report after startup.
	tr.refreshAgentFeatures()

	for _, c := range telemetryClient.Configuration {
		if c.Name != "DD_TRACE_AGENT_PROTOCOL_VERSION" {
			continue
		}
		assert.NotEqual(t, "0.4", c.Value,
			"OTLP export mode sends no Datadog trace payload, so the agent's v0.4-only /info response must never override the requested protocol")
	}
	telemetrytest.CheckConfig(t, telemetryClient.Configuration, "DD_TRACE_AGENT_PROTOCOL_VERSION", "1.0")
}

// TestStartupLogOmitsTraceProtocolForNonAgentWriter checks that OTLP mode
// logs trace_protocol as n/a, not as "0.4".
func TestStartupLogOmitsTraceProtocolForNonAgentWriter(t *testing.T) {
	tp := new(log.RecordLogger)
	tr, err := newUnstartedTracer(withNoopInfoHTTPClient(), WithLogger(tp), func(c *config) {
		c.internalConfig.SetOTLPExportMode(true, internalconfig.OriginCode)
	})
	require.NoError(t, err)
	defer tr.Stop()

	require.False(t, tr.config.usesAgentTraceWriter(), "sanity check: OTLP export mode must not select the agent writer")

	tp.Reset()
	logStartup(tr)

	var cfgLine string
	for _, l := range tp.Logs() {
		if strings.Contains(l, "DATADOG TRACER CONFIGURATION") {
			cfgLine = l
		}
	}
	require.NotEmpty(t, cfgLine, "expected a startup configuration line; got: %v", tp.Logs())
	assert.Contains(t, cfgLine, `"trace_protocol":"n/a"`)
	assert.NotContains(t, cfgLine, `"trace_protocol":"0.4"`,
		"OTLP export mode must never report a Datadog wire protocol derived from an unrelated agent /info response")
}

// TestTraceProtocolDowngradeLoggingAfterStartup checks that a poll after
// startup logs a v1 denial once.
func TestTraceProtocolDowngradeLoggingAfterStartup(t *testing.T) {
	t.Run("explicit v1 warns once when later poll omits v1", func(t *testing.T) {
		t.Setenv("DD_TRACE_AGENT_PROTOCOL_VERSION", "1.0")
		tp := new(log.RecordLogger)

		var reachable atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/info" {
				w.WriteHeader(http.StatusOK)
				return
			}
			if !reachable.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"endpoints":["/v0.4/traces"],"client_drop_p0s":true}`))
		}))
		defer srv.Close()

		tr, err := newUnstartedTracer(
			WithAgentAddr(strings.TrimPrefix(srv.URL, "http://")),
			WithLogger(tp),
		)
		require.NoError(t, err)
		defer tr.Stop()

		// Startup saw an unreachable /info, so no denial warning is logged yet.
		assert.Zero(t, countDowngradeLogs(tp.Logs(), "WARN:"), "startup must not warn while v1 support is unknown")

		reachable.Store(true)
		tr.refreshAgentFeatures()
		assert.Equal(t, 1, countDowngradeLogs(tp.Logs(), "WARN:"), "first poll establishing denial must log one warning")

		// A second negative poll must not emit a duplicate warning.
		tr.refreshAgentFeatures()
		assert.Equal(t, 1, countDowngradeLogs(tp.Logs(), "WARN:"), "subsequent negative polls must not duplicate the warning")
	})

	t.Run("explicit v1 warns once when later poll returns 404", func(t *testing.T) {
		t.Setenv("DD_TRACE_AGENT_PROTOCOL_VERSION", "1.0")
		tp := new(log.RecordLogger)

		var reachable atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/info" {
				w.WriteHeader(http.StatusOK)
				return
			}
			if !reachable.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		tr, err := newUnstartedTracer(
			WithAgentAddr(strings.TrimPrefix(srv.URL, "http://")),
			WithLogger(tp),
		)
		require.NoError(t, err)
		defer tr.Stop()

		assert.Zero(t, countDowngradeLogs(tp.Logs(), "WARN:"), "startup must not warn while v1 support is unknown")

		reachable.Store(true)
		tr.refreshAgentFeatures()
		assert.Equal(t, 1, countDowngradeLogs(tp.Logs(), "WARN:"), "first 404 poll must log one warning")

		tr.refreshAgentFeatures()
		assert.Equal(t, 1, countDowngradeLogs(tp.Logs(), "WARN:"), "subsequent 404 polls must not duplicate the warning")
	})

	t.Run("default v1 logs debug only when later poll omits v1", func(t *testing.T) {
		tp := new(log.RecordLogger)

		var reachable atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/info" {
				w.WriteHeader(http.StatusOK)
				return
			}
			if !reachable.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"endpoints":["/v0.4/traces"],"client_drop_p0s":true}`))
		}))
		defer srv.Close()

		tr, err := newUnstartedTracer(
			WithAgentAddr(strings.TrimPrefix(srv.URL, "http://")),
			WithLogger(tp),
			WithDebugMode(true),
		)
		require.NoError(t, err)
		defer tr.Stop()

		assert.Zero(t, countDowngradeLogs(tp.Logs(), "WARN:"))
		assert.Zero(t, countDowngradeLogs(tp.Logs(), "DEBUG:"))

		reachable.Store(true)
		tr.refreshAgentFeatures()
		assert.Zero(t, countDowngradeLogs(tp.Logs(), "WARN:"))
		assert.Equal(t, 1, countDowngradeLogs(tp.Logs(), "DEBUG:"))

		tr.refreshAgentFeatures()
		assert.Equal(t, 1, countDowngradeLogs(tp.Logs(), "DEBUG:"))
	})

	t.Run("startup denial does not warn again on later poll", func(t *testing.T) {
		t.Setenv("DD_TRACE_AGENT_PROTOCOL_VERSION", "1.0")
		tp := new(log.RecordLogger)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/info" {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"endpoints":["/v0.4/traces"],"client_drop_p0s":true}`))
		}))
		defer srv.Close()

		tr, err := newUnstartedTracer(
			WithAgentAddr(strings.TrimPrefix(srv.URL, "http://")),
			WithLogger(tp),
		)
		require.NoError(t, err)
		defer tr.Stop()

		assert.Equal(t, 1, countDowngradeLogs(tp.Logs(), "WARN:"))

		tr.refreshAgentFeatures()
		assert.Equal(t, 1, countDowngradeLogs(tp.Logs(), "WARN:"))
	})
}

func countDowngradeLogs(logs []string, level string) int {
	n := 0
	for _, l := range logs {
		if strings.Contains(l, level) && strings.Contains(l, "does not expose the /v1.0/traces endpoint") {
			n++
		}
	}
	return n
}
