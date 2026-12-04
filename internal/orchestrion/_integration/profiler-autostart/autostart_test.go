// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux || !githubci

package main

import (
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/maintest"
	"github.com/DataDog/dd-trace-go/v2/internal/otelc"
)

// The profile types the injected profiler.Start enables, plus the metrics that
// every upload carries.
var wantAttachments = []string{
	"cpu.pprof",
	"delta-heap.pprof",
	"delta-mutex.pprof",
	"goroutines.pprof",
	"metrics.json",
}

// TestProfilerAutostart checks the rule that starts the profiler at the start
// of main and stops it when main returns. The app sets
// DD_PROFILING_FLUSH_ON_EXIT, so profiler.Stop uploads the profile, and runs
// for far less than the one-minute profiling period, so nothing else does.
// Exactly one upload therefore shows that the build injected both the start
// and the stop.
//
// The test builds the app with the tool that built the test binary, or with
// both under plain go test, so each CI lane does one slow build. The plain
// build is the control: without it, an upload would only show that a profiler
// ran, not that the build started it.
func TestProfilerAutostart(t *testing.T) {
	t.Run("otelc build", func(t *testing.T) {
		if orchestrion.Enabled() {
			t.Skip("the orchestrion lane checks the orchestrion build")
		}
		maintest.RequireOtelc(t)
		checkAutostart(t, maintest.Build(t, "./profiler-autostart", true), "otelc:true")
	})

	t.Run("orchestrion build", func(t *testing.T) {
		if otelc.Enabled() {
			t.Skip("the otelc lane checks the otelc build")
		}
		checkAutostart(t, maintest.BuildWithOrchestrion(t, "./profiler-autostart"), "orchestrion:true")
	})

	t.Run("plain build starts nothing", func(t *testing.T) {
		bin := maintest.Build(t, "./profiler-autostart", false)
		uploads, _ := runApp(t, bin, "true")
		assert.Empty(t, uploads, "a plain build uploaded a profile, so an instrumented upload could not be attributed to the build")
	})
}

// checkAutostart runs bin once per DD_PROFILING_ENABLED value. tag is the tag
// that identifies the build tool on the profile.
func checkAutostart(t *testing.T, bin, tag string) {
	t.Helper()
	for _, value := range []string{"1", "true", "auto"} {
		t.Run("DD_PROFILING_ENABLED="+value, func(t *testing.T) {
			uploads, out := runApp(t, bin, value)
			assert.NotContains(t, out, "failed to start profiling")
			require.Lenf(t, uploads, 1, "want exactly one profile, uploaded by the injected profiler.Stop")
			event := uploads[0]

			got := slices.Sorted(slices.Values(event.Attachments))
			assert.Equal(t, wantAttachments, got)

			tags := strings.Split(event.Tags, ",")
			assert.Contains(t, tags, tag)
			for _, other := range []string{"otelc:true", "orchestrion:true"} {
				if other != tag {
					assert.NotContains(t, tags, other)
				}
			}

			wantActivation := "manual"
			if value == "auto" {
				wantActivation = "auto"
			}
			assert.Equal(t, wantActivation, event.Info.Profiler.Activation)
		})
	}
	for _, value := range []string{"", "false"} {
		name := "DD_PROFILING_ENABLED=" + value
		if value == "" {
			name = "DD_PROFILING_ENABLED unset"
		}
		t.Run(name, func(t *testing.T) {
			uploads, _ := runApp(t, bin, value)
			assert.Empty(t, uploads, "the profiler started although DD_PROFILING_ENABLED=%q", value)
		})
	}
}

// uploadEvent is the part of the profile upload's event.json the test reads.
type uploadEvent struct {
	Attachments []string `json:"attachments"`
	Tags        string   `json:"tags_profiler"`
	Info        struct {
		Profiler struct {
			Activation string `json:"activation"`
		} `json:"profiler"`
	} `json:"info"`
}

// runApp runs bin against a new fake agent, with DD_PROFILING_ENABLED set to
// enabled, or unset when enabled is empty. It returns the profile uploads the
// agent received and the app's output. The app has exited when it returns, and
// profiler.Stop waits for the upload, so no polling is needed.
func runApp(t *testing.T, bin, enabled string) ([]uploadEvent, string) {
	t.Helper()
	var (
		mu      sync.Mutex
		uploads []uploadEvent
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/profiling/v1/input" {
			// The tracer also reports to the agent in instrumented builds.
			_, _ = io.WriteString(w, "{}")
			return
		}
		event, err := readEvent(r)
		if err != nil {
			t.Errorf("reading a profile upload: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		uploads = append(uploads, event)
		mu.Unlock()
	}))
	t.Cleanup(srv.Close)

	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "DD_")
	})
	env = append(env,
		"DD_TRACE_AGENT_URL="+srv.URL,
		"DD_TRACE_STARTUP_LOGS=false",
		"DD_INSTRUMENTATION_TELEMETRY_ENABLED=false",
		"DD_PROFILING_FLUSH_ON_EXIT=true",
		// The first profiling cycle records an execution trace by default.
		"DD_PROFILING_EXECUTION_TRACE_ENABLED=false",
	)
	if enabled != "" {
		env = append(env, "DD_PROFILING_ENABLED="+enabled)
	}
	cmd := exec.Command(bin)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "running the app failed:\n%s", out)
	t.Logf("app output:\n%s", out)

	mu.Lock()
	defer mu.Unlock()
	return slices.Clone(uploads), string(out)
}

// readEvent decodes the event.json part of a profile upload.
func readEvent(r *http.Request) (uploadEvent, error) {
	var event uploadEvent
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return event, err
	}
	mr := multipart.NewReader(r.Body, params["boundary"])
	for {
		part, err := mr.NextPart()
		if err != nil {
			return event, err
		}
		if part.FormName() == "event" {
			return event, json.NewDecoder(part).Decode(&event)
		}
	}
}
