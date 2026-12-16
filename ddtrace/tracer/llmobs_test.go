// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package tracer

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	illmobs "github.com/DataDog/dd-trace-go/v2/internal/llmobs"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
)

// shortSocketPath returns a unix socket path that fits the OS length limit.
func shortSocketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "dd")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "apm.socket")
}

func TestBuildLLMObsConfigAgentMode(t *testing.T) {
	trueVal, falseVal := true, false
	reachableWithEVP := agentFeatures{reachable: true, evpProxyV2: true}
	reachableNoEVP := agentFeatures{reachable: true}
	unreachable := agentFeatures{}

	tests := []struct {
		name             string
		agentlessEnabled *bool
		features         agentFeatures
		agentDisabled    bool
		wantAgentless    bool
		wantErr          bool
	}{
		{name: "unset, agent with evp proxy", features: reachableWithEVP, wantAgentless: false},
		{name: "unset, agent without evp proxy", features: reachableNoEVP, wantAgentless: true},
		{name: "unset, agent unreachable", features: unreachable, wantAgentless: false},
		{name: "unset, agent disabled", features: unreachable, agentDisabled: true, wantAgentless: true},
		{name: "false, agent unreachable", agentlessEnabled: &falseVal, features: unreachable, wantAgentless: false},
		{name: "false, agent without evp proxy", agentlessEnabled: &falseVal, features: reachableNoEVP, wantErr: true},
		{name: "false, agent disabled", agentlessEnabled: &falseVal, features: unreachable, agentDisabled: true, wantErr: true},
		{name: "true, agent unreachable", agentlessEnabled: &trueVal, features: unreachable, wantAgentless: true},
		{name: "true, agent with evp proxy", agentlessEnabled: &trueVal, features: reachableWithEVP, wantAgentless: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DD_INSTRUMENTATION_TELEMETRY_ENABLED", "false")
			opts := []StartOption{
				WithUDS(shortSocketPath(t)),
				WithLLMObsEnabled(true),
				WithLLMObsMLApp("test-app"),
				WithLogStartup(false),
			}
			if tc.agentlessEnabled != nil {
				opts = append(opts, WithLLMObsAgentlessEnabled(*tc.agentlessEnabled))
			}
			c, err := newConfig(opts...)
			require.NoError(t, err)
			c.agent.store(tc.features)
			if tc.agentDisabled {
				c.internalConfig.SetLogToStdout(true, telemetry.OriginCode)
			}

			cfg, err := buildLLMObsConfig(c)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantAgentless, cfg.AgentlessEnabled)
			if tc.wantAgentless {
				// The tracer client dials the agent socket and cannot reach the intake.
				assert.Nil(t, cfg.TracerConfig.HTTPClient)
			} else {
				assert.Same(t, c.httpClient, cfg.TracerConfig.HTTPClient)
			}
		})
	}
}

func TestBuildLLMObsConfigHTTPClient(t *testing.T) {
	t.Setenv("DD_INSTRUMENTATION_TELEMETRY_ENABLED", "false")

	t.Run("agentless over tcp keeps the tracer client", func(t *testing.T) {
		srv := http.Server{Handler: http.NotFoundHandler()}
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		go srv.Serve(l)
		t.Cleanup(func() { srv.Close() })

		c, err := newConfig(
			WithAgentAddr(l.Addr().String()),
			WithLLMObsEnabled(true),
			WithLLMObsMLApp("test-app"),
			WithLLMObsAgentlessEnabled(true),
			WithLogStartup(false),
		)
		require.NoError(t, err)
		cfg, err := buildLLMObsConfig(c)
		require.NoError(t, err)
		assert.True(t, cfg.AgentlessEnabled)
		assert.Same(t, c.httpClient, cfg.TracerConfig.HTTPClient)
	})

	t.Run("llmobs test client overrides in agentless over uds", func(t *testing.T) {
		c, err := newConfig(
			WithUDS(shortSocketPath(t)),
			WithLLMObsEnabled(true),
			WithLLMObsMLApp("test-app"),
			WithLLMObsAgentlessEnabled(true),
			WithLogStartup(false),
		)
		require.NoError(t, err)
		testClient := &http.Client{}
		c.llmobsHTTPClient = testClient
		cfg, err := buildLLMObsConfig(c)
		require.NoError(t, err)
		assert.Same(t, testClient, cfg.TracerConfig.HTTPClient)
	})
}

// TestLLMObsLateUDSAgent covers an agent whose unix socket starts listening
// after tracer.Start. LLMObs must stay in agent mode and deliver span events
// through the EVP proxy once the agent is up.
func TestLLMObsLateUDSAgent(t *testing.T) {
	t.Setenv("DD_INSTRUMENTATION_TELEMETRY_ENABLED", "false")
	t.Setenv("DD_API_KEY", "0123456789abcdef0123456789abcdef")
	sock := shortSocketPath(t)

	err := Start(
		WithUDS(sock),
		WithLLMObsEnabled(true),
		WithLLMObsMLApp("late-agent"),
		WithLogStartup(false),
	)
	require.NoError(t, err)
	defer Stop()

	var llmobsHits atomic.Int32
	l, err := net.Listen("unix", sock)
	require.NoError(t, err)
	srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/info":
			w.Write([]byte(`{"endpoints":["/v0.4/traces","/evp_proxy/v2/"]}`))
		case "/evp_proxy/v2/api/v2/llmobs":
			llmobsHits.Add(1)
		}
	})}
	go srv.Serve(l)
	defer srv.Close()

	ll, err := illmobs.ActiveLLMObs()
	require.NoError(t, err)
	require.False(t, ll.Config.AgentlessEnabled)

	deadline := time.Now().Add(10 * time.Second)
	for llmobsHits.Load() == 0 && time.Now().Before(deadline) {
		span, _ := ll.StartSpan(context.Background(), illmobs.SpanKindLLM, "late-agent", illmobs.StartSpanConfig{})
		span.Finish(illmobs.FinishSpanConfig{})
		ll.FlushSync()
		if llmobsHits.Load() == 0 {
			time.Sleep(50 * time.Millisecond)
		}
	}
	assert.NotZero(t, llmobsHits.Load(), "no span events reached /evp_proxy/v2/api/v2/llmobs")
}
