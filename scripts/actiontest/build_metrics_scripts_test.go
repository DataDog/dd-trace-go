// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package actiontest

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	measureBuildScript        = "../../scripts/measure_build.sh"
	publishBuildMetricsScript = "../../scripts/publish_build_metrics.sh"
	goRetryScript             = "../../.github/workflows/apps/go-retry.sh"
)

type measureMetrics struct {
	Sample             string `json:"sample"`
	Mode               string `json:"mode"`
	CacheMode          string `json:"cache_mode"`
	GoVersion          string `json:"go_version"`
	OrchestrionVersion string `json:"orchestrion_version"`
	OtelcVersion       string `json:"otelc_version"`
	Metrics            struct {
		BuildDurationSamples []*float64 `json:"build_duration_samples"`
		BinarySizeBytes      *int64     `json:"binary_size_bytes"`
	} `json:"metrics"`
}

type measureHarness struct {
	binDir   string
	repoRoot string
	logFile  string
	stateDir string
}

func newMeasureHarness(t *testing.T) measureHarness {
	t.Helper()
	for _, tool := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available", tool)
		}
	}
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	repoRoot := filepath.Join(dir, "repo")
	stateDir := filepath.Join(dir, "state")
	for _, p := range []string{
		binDir,
		stateDir,
		filepath.Join(repoRoot, "internal/orchestrion/_integration/net_http"),
		filepath.Join(repoRoot, ".github/workflows/apps"),
	} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	retryBody, err := os.ReadFile(goRetryScript)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, ".github/workflows/apps/go-retry.sh"), retryBody, 0o644); err != nil {
		t.Fatal(err)
	}

	writeStub := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	writeStub("git", `#!/usr/bin/env bash
if [[ "$1" == "rev-parse" && "$2" == "--show-toplevel" ]]; then
  printf '%s\n' "$FAKE_REPO_ROOT"
  exit 0
fi
exit 1
`)

	writeStub("go", `#!/usr/bin/env bash
printf 'go GOWORK=%s GOCACHEPROG=%s GOCACHE=%s GODEBUG=%s ARGS=%s\n' \
  "${GOWORK-<unset>}" "${GOCACHEPROG-<unset>}" "${GOCACHE-<unset>}" "${GODEBUG-<unset>}" "$*" >> "$STUB_LOG"

case "$1" in
  version)
    echo "go version go1.26.0 linux/amd64"
    ;;
  env)
    if [[ "${2:-}" == "GOCACHE" ]]; then
      echo "${STUB_GO_ENV_GOCACHE:-/stub/default-gocache}"
    fi
    ;;
  mod | install)
    ;;
  list)
    echo "v1.4.0"
    ;;
  clean)
    echo "stub-stdout-noise"
    count=0
    if [[ -f "$STUB_STATE/clean_count" ]]; then
      count=$(<"$STUB_STATE/clean_count")
    fi
    count=$((count + 1))
    printf '%d' "$count" > "$STUB_STATE/clean_count"
    if [[ "${STUB_FAIL_CLEAN_ON:-}" == "all" || "${STUB_FAIL_CLEAN_ON:-}" == "$count" ]]; then
      echo "simulated go clean failure" >&2
      exit 1
    fi
    ;;
  test)
    echo "stub-stdout-noise"
    count=0
    if [[ -f "$STUB_STATE/test_count" ]]; then
      count=$(<"$STUB_STATE/test_count")
    fi
    count=$((count + 1))
    printf '%d' "$count" > "$STUB_STATE/test_count"
    if [[ "${STUB_FAIL_TEST_ON:-}" == "all" || "${STUB_FAIL_TEST_ON:-}" == "$count" ]]; then
      echo "simulated go test -c failure" >&2
      exit 1
    fi
    out=""
    shift
    while [[ $# -gt 0 ]]; do
      if [[ "$1" == "-o" ]]; then
        out="$2"
        shift 2
      else
        shift
      fi
    done
    if [[ -n "$out" ]]; then
      printf '%0*d' "${STUB_BIN_SIZE:-128}" 0 > "$out"
    fi
    ;;
  *)
    echo "unexpected go subcommand: $*" >&2
    exit 1
    ;;
esac
`)

	writeStub("otelc", `#!/usr/bin/env bash
printf 'otelc GOWORK=%s GOCACHEPROG=%s GOCACHE=%s ARGS=%s\n' \
  "${GOWORK-<unset>}" "${GOCACHEPROG-<unset>}" "${GOCACHE-<unset>}" "$*" >> "$STUB_LOG"
while [[ $# -gt 0 ]]; do
  if [[ "$1" == "--work-dir" ]]; then
    shift 2
  else
    break
  fi
done
exec "$@"
`)

	return measureHarness{
		binDir:   binDir,
		repoRoot: repoRoot,
		logFile:  filepath.Join(dir, "stub.log"),
		stateDir: stateDir,
	}
}

func (h measureHarness) run(t *testing.T, args []string, extraEnv map[string]string) (stdout, stderr string, err error) {
	t.Helper()
	script, absErr := filepath.Abs(measureBuildScript)
	if absErr != nil {
		t.Fatal(absErr)
	}
	cmd := exec.CommandContext(t.Context(), "bash", append([]string{script}, args...)...)
	env := make([]string, 0, 4+len(extraEnv))
	env = append(env,
		"PATH="+h.binDir+":"+os.Getenv("PATH"),
		"FAKE_REPO_ROOT="+h.repoRoot,
		"STUB_LOG="+h.logFile,
		"STUB_STATE="+h.stateDir,
	)
	for k, v := range extraEnv {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

func (h measureHarness) readLog(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(h.logFile)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

func decodeMeasureMetrics(t *testing.T, raw string) measureMetrics {
	t.Helper()
	var m measureMetrics
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("decode measure_build.sh JSON: %v\nraw:\n%s", err, raw)
	}
	return m
}

func TestMeasureBuildColdAndWarmModes(t *testing.T) {
	t.Run("cold standard cleans cache and enforces GOWORK=off", func(t *testing.T) {
		h := newMeasureHarness(t)
		stdout, stderr, err := h.run(t, []string{
			"--sample", "net_http", "--mode", "standard", "--cache", "cold", "--repeats", "2",
		}, nil)
		if err != nil {
			t.Fatalf("measure_build.sh failed: %v\n%s", err, stderr)
		}
		got := decodeMeasureMetrics(t, stdout)
		if got.CacheMode != "cold" || got.Mode != "standard" || got.Sample != "net_http" || got.GoVersion != "1.26.0" {
			t.Fatalf("unexpected header fields: %+v", got)
		}
		if len(got.Metrics.BuildDurationSamples) != 2 || got.Metrics.BuildDurationSamples[0] == nil || got.Metrics.BuildDurationSamples[1] == nil {
			t.Fatalf("durations = %+v, want 2 numeric samples", got.Metrics.BuildDurationSamples)
		}
		if got.Metrics.BinarySizeBytes == nil || *got.Metrics.BinarySizeBytes != 128 {
			t.Fatalf("binary_size_bytes = %v, want 128", got.Metrics.BinarySizeBytes)
		}
		logs := h.readLog(t)
		cleanCalls := 0
		for _, line := range logs {
			if !strings.Contains(line, "GOWORK=off") || !strings.Contains(line, "GOCACHEPROG= ") {
				t.Errorf("command missing GOWORK=off or empty GOCACHEPROG: %s", line)
			}
			if strings.Contains(line, "ARGS=clean -cache") {
				cleanCalls++
			}
		}
		if cleanCalls != 2 {
			t.Errorf("go clean -cache calls = %d, want 2\nlogs:\n%s", cleanCalls, strings.Join(logs, "\n"))
		}
	})

	t.Run("warm standard preserves preset GOCACHE without cleaning", func(t *testing.T) {
		h := newMeasureHarness(t)
		stdout, stderr, err := h.run(t, []string{
			"--sample", "net_http", "--mode", "standard", "--cache", "warm", "--repeats", "1",
		}, map[string]string{"GOCACHE": "/preset/gocache"})
		if err != nil {
			t.Fatalf("measure_build.sh failed: %v\n%s", err, stderr)
		}
		got := decodeMeasureMetrics(t, stdout)
		if got.CacheMode != "warm" {
			t.Fatalf("cache_mode = %q, want warm", got.CacheMode)
		}
		for _, line := range h.readLog(t) {
			if strings.Contains(line, "ARGS=clean -cache") {
				t.Errorf("warm mode must not call go clean -cache: %s", line)
			}
			if strings.Contains(line, "ARGS=test -c") && !strings.Contains(line, "GOCACHE=/preset/gocache") {
				t.Errorf("warm mode did not preserve GOCACHE: %s", line)
			}
		}
	})

	t.Run("warm standard resolves GOCACHE from go env when unset", func(t *testing.T) {
		h := newMeasureHarness(t)
		_, stderr, err := h.run(t, []string{
			"--sample", "net_http", "--mode", "standard", "--cache", "warm", "--repeats", "2",
		}, map[string]string{"STUB_GO_ENV_GOCACHE": "/resolved/gocache"})
		if err != nil {
			t.Fatalf("measure_build.sh failed: %v\n%s", err, stderr)
		}
		envCalls := 0
		testCalls := 0
		for _, line := range h.readLog(t) {
			if strings.Contains(line, "ARGS=env GOCACHE") {
				envCalls++
			}
			if strings.Contains(line, "ARGS=test -c") {
				testCalls++
				if !strings.Contains(line, "GOCACHE=/resolved/gocache") {
					t.Errorf("go test -c did not receive resolved GOCACHE: %s", line)
				}
			}
			if strings.Contains(line, "ARGS=clean -cache") {
				t.Errorf("warm mode must not call go clean -cache: %s", line)
			}
		}
		if envCalls != 1 {
			t.Errorf("go env GOCACHE calls = %d, want 1", envCalls)
		}
		if testCalls != 2 {
			t.Errorf("go test -c calls = %d, want 2", testCalls)
		}
	})

	t.Run("orchestrion mode enforces GOWORK=off and passes toolexec", func(t *testing.T) {
		h := newMeasureHarness(t)
		stdout, stderr, err := h.run(t, []string{
			"--sample", "net_http", "--mode", "orchestrion", "--cache", "warm", "--repeats", "1",
		}, nil)
		if err != nil {
			t.Fatalf("measure_build.sh failed: %v\n%s", err, stderr)
		}
		got := decodeMeasureMetrics(t, stdout)
		if got.OrchestrionVersion != "v1.4.0" {
			t.Errorf("orchestrion_version = %q, want v1.4.0", got.OrchestrionVersion)
		}
		sawToolexec := false
		for _, line := range h.readLog(t) {
			if !strings.Contains(line, "GOWORK=off") {
				t.Errorf("command missing GOWORK=off: %s", line)
			}
			if strings.Contains(line, "-toolexec=orchestrion toolexec") {
				sawToolexec = true
			}
		}
		if !sawToolexec {
			t.Errorf("orchestrion mode did not pass -toolexec=orchestrion toolexec")
		}
	})

	t.Run("otelc mode enforces GOWORK=off and runs otelc", func(t *testing.T) {
		h := newMeasureHarness(t)
		stdout, stderr, err := h.run(t, []string{
			"--sample", "net_http", "--mode", "otelc", "--cache", "cold", "--repeats", "1",
		}, map[string]string{"OTELC_VERSION": "v1.3.1-test"})
		if err != nil {
			t.Fatalf("measure_build.sh failed: %v\n%s", err, stderr)
		}
		got := decodeMeasureMetrics(t, stdout)
		if got.OtelcVersion != "v1.3.1-test" {
			t.Errorf("otelc_version = %q, want v1.3.1-test", got.OtelcVersion)
		}
		sawOtelc := false
		for _, line := range h.readLog(t) {
			if !strings.Contains(line, "GOWORK=off") {
				t.Errorf("command missing GOWORK=off: %s", line)
			}
			if strings.HasPrefix(line, "otelc ") && strings.Contains(line, "--work-dir ") {
				sawOtelc = true
			}
		}
		if !sawOtelc {
			t.Errorf("otelc mode did not invoke otelc --work-dir")
		}
	})
}

func TestMeasureBuildFetchDisablesHTTP2(t *testing.T) {
	t.Run("sets GODEBUG=http2client=0 on go mod download only when GODEBUG is unset", func(t *testing.T) {
		h := newMeasureHarness(t)
		_, stderr, err := h.run(t, []string{
			"--sample", "net_http", "--mode", "standard", "--cache", "cold", "--repeats", "1",
		}, nil)
		if err != nil {
			t.Fatalf("measure_build.sh failed: %v\n%s", err, stderr)
		}
		sawDownload := false
		sawBuild := false
		for _, line := range h.readLog(t) {
			if strings.Contains(line, "ARGS=mod download") {
				sawDownload = true
				if !strings.Contains(line, "GODEBUG=http2client=0 ") {
					t.Errorf("go mod download did not set GODEBUG=http2client=0: %s", line)
				}
			}
			if strings.Contains(line, "ARGS=test -c") {
				sawBuild = true
				if !strings.Contains(line, "GODEBUG=<unset> ") {
					t.Errorf("go test -c should not inherit GODEBUG=http2client=0: %s", line)
				}
			}
		}
		if !sawDownload || !sawBuild {
			t.Fatalf("sawDownload=%v sawBuild=%v, want both true", sawDownload, sawBuild)
		}
	})

	// Go uses the last value of a repeated GODEBUG key, so http2client=0 must
	// come after the inherited settings to win over an inherited http2client=1.
	for _, tc := range []struct {
		name      string
		inherited string
		want      string
	}{
		{name: "preserves existing GODEBUG", inherited: "gctrace=1", want: "gctrace=1,http2client=0"},
		{name: "overrides inherited http2client=1", inherited: "http2client=1", want: "http2client=1,http2client=0"},
	} {
		t.Run(tc.name+" on orchestrion module fetches", func(t *testing.T) {
			h := newMeasureHarness(t)
			_, stderr, err := h.run(t, []string{
				"--sample", "net_http", "--mode", "orchestrion", "--cache", "warm", "--repeats", "1",
			}, map[string]string{"GODEBUG": tc.inherited})
			if err != nil {
				t.Fatalf("measure_build.sh failed: %v\n%s", err, stderr)
			}
			sawDownload := false
			sawInstall := false
			sawBuild := false
			for _, line := range h.readLog(t) {
				if strings.Contains(line, "ARGS=mod download") {
					sawDownload = true
					if !strings.Contains(line, "GODEBUG="+tc.want+" ") {
						t.Errorf("go mod download: want GODEBUG=%s, got: %s", tc.want, line)
					}
				}
				if strings.Contains(line, "ARGS=install github.com/DataDog/orchestrion") {
					sawInstall = true
					if !strings.Contains(line, "GODEBUG="+tc.want+" ") {
						t.Errorf("go install orchestrion: want GODEBUG=%s, got: %s", tc.want, line)
					}
				}
				if strings.Contains(line, "ARGS=test -c") {
					sawBuild = true
					if !strings.Contains(line, "GODEBUG="+tc.inherited+" ") {
						t.Errorf("go test -c should keep original GODEBUG: %s", line)
					}
				}
			}
			if !sawDownload || !sawInstall || !sawBuild {
				t.Fatalf("sawDownload=%v sawInstall=%v sawBuild=%v, want all true", sawDownload, sawInstall, sawBuild)
			}
		})
	}

	t.Run("sets GODEBUG=http2client=0 when installing missing otelc binary", func(t *testing.T) {
		h := newMeasureHarness(t)
		if err := os.Remove(filepath.Join(h.binDir, "otelc")); err != nil {
			t.Fatal(err)
		}
		// Hide any host otelc binary. Otherwise the script finds it and skips
		// the go install this test checks.
		_, _, _ = h.run(t, []string{
			"--sample", "net_http", "--mode", "otelc", "--cache", "cold", "--repeats", "1",
		}, map[string]string{
			"OTELC_VERSION": "v1.3.1-test",
			"PATH":          h.binDir + string(os.PathListSeparator) + pathWithout(t, "otelc"),
		})
		sawInstall := false
		for _, line := range h.readLog(t) {
			if strings.Contains(line, "ARGS=install go.opentelemetry.io/otelc/tool/cmd/otelc@v1.3.1-test") {
				sawInstall = true
				if !strings.Contains(line, "GODEBUG=http2client=0 ") {
					t.Errorf("go install otelc did not set GODEBUG=http2client=0: %s", line)
				}
			}
		}
		if !sawInstall {
			t.Fatalf("expected go install otelc call in logs:\n%s", strings.Join(h.readLog(t), "\n"))
		}
	})
}

// pathWithout returns the host PATH with tool hidden. A folder that holds an
// executable named tool is replaced by a temp folder with links to all its
// other entries. Tools that share the folder with tool stay on PATH. If the
// folder cannot be listed, it is dropped, and its other tools are lost.
func pathWithout(t *testing.T, tool string) string {
	t.Helper()
	var dirs []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		info, err := os.Stat(filepath.Join(dir, tool))
		if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
			dirs = append(dirs, dir)
			continue
		}
		// Link targets must be absolute. A relative target resolves from the
		// temp folder, not from the folder in PATH.
		abs, err := filepath.Abs(dir)
		if err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(abs)
		if err != nil {
			// A folder can allow lookup by name but deny listing.
			t.Logf("dropping %s from PATH: %v", dir, err)
			continue
		}
		shadow := t.TempDir()
		for _, e := range entries {
			if e.Name() == tool {
				continue
			}
			if err := os.Symlink(filepath.Join(abs, e.Name()), filepath.Join(shadow, e.Name())); err != nil {
				t.Fatal(err)
			}
		}
		dirs = append(dirs, shadow)
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}

func TestMeasureBuildFailures(t *testing.T) {
	cases := []struct {
		name     string
		repeats  string
		env      map[string]string
		wantExit bool
		wantSize *int64
		wantNull []bool
	}{
		{
			name:     "go clean -cache fails on second repeat preserves last good size",
			repeats:  "2",
			env:      map[string]string{"STUB_FAIL_CLEAN_ON": "2"},
			wantExit: false,
			wantSize: new(int64(128)),
			wantNull: []bool{false, true},
		},
		{
			name:     "go clean -cache fails on all repeats emits null size and fails",
			repeats:  "1",
			env:      map[string]string{"STUB_FAIL_CLEAN_ON": "all"},
			wantExit: true,
			wantSize: nil,
			wantNull: []bool{true},
		},
		{
			name:     "go test -c fails on second repeat preserves last good size",
			repeats:  "2",
			env:      map[string]string{"STUB_FAIL_TEST_ON": "2"},
			wantExit: false,
			wantSize: new(int64(128)),
			wantNull: []bool{false, true},
		},
		{
			name:     "go test -c fails on all repeats emits null size and fails",
			repeats:  "2",
			env:      map[string]string{"STUB_FAIL_TEST_ON": "all"},
			wantExit: true,
			wantSize: nil,
			wantNull: []bool{true, true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newMeasureHarness(t)
			outFile := filepath.Join(t.TempDir(), "metrics.json")
			_, stderr, err := h.run(t, []string{
				"--sample", "net_http", "--mode", "standard", "--cache", "cold",
				"--repeats", tc.repeats, "--output", outFile,
			}, tc.env)
			if tc.wantExit && err == nil {
				t.Fatalf("expected non-zero exit, got nil\n%s", stderr)
			}
			if !tc.wantExit && err != nil {
				t.Fatalf("unexpected error: %v\n%s", err, stderr)
			}
			raw, readErr := os.ReadFile(outFile)
			if readErr != nil {
				t.Fatalf("metrics output not written: %v", readErr)
			}
			got := decodeMeasureMetrics(t, string(raw))
			if len(got.Metrics.BuildDurationSamples) != len(tc.wantNull) {
				t.Fatalf("durations len = %d, want %d", len(got.Metrics.BuildDurationSamples), len(tc.wantNull))
			}
			for i, wantNil := range tc.wantNull {
				if (got.Metrics.BuildDurationSamples[i] == nil) != wantNil {
					t.Errorf("duration[%d] nil = %v, want %v", i, got.Metrics.BuildDurationSamples[i] == nil, wantNil)
				}
			}
			if tc.wantSize == nil {
				if got.Metrics.BinarySizeBytes != nil {
					t.Errorf("binary_size_bytes = %d, want nil", *got.Metrics.BinarySizeBytes)
				}
			} else if got.Metrics.BinarySizeBytes == nil || *got.Metrics.BinarySizeBytes != *tc.wantSize {
				t.Errorf("binary_size_bytes = %v, want %d", got.Metrics.BinarySizeBytes, *tc.wantSize)
			}
		})
	}
}

func TestMeasureBuildInvalidCacheMode(t *testing.T) {
	h := newMeasureHarness(t)
	_, stderr, err := h.run(t, []string{
		"--sample", "net_http", "--mode", "standard", "--cache", "invalid",
	}, nil)
	if err == nil {
		t.Fatal("expected error for invalid --cache mode")
	}
	if !strings.Contains(stderr, "--cache must be 'cold' or 'warm'") {
		t.Errorf("stderr = %q, want --cache validation error", stderr)
	}
	if logs := h.readLog(t); len(logs) != 0 {
		t.Errorf("expected fail-fast before invoking go, got calls: %v", logs)
	}
}

type datadogCICall struct {
	Subcommand string
	Site       string
	Args       []string
}

func runPublishBuildMetrics(t *testing.T, metricsJSON string, extraEnv map[string]string) []datadogCICall {
	t.Helper()
	for _, tool := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available", tool)
		}
	}
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(dir, "ddci.log")
	metricsFile := filepath.Join(dir, "metrics.json")
	if err := os.WriteFile(metricsFile, []byte(metricsJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	stub := `#!/usr/bin/env bash
{
  printf 'CALL SITE=%s\n' "${DATADOG_SITE:-}"
  for arg in "$@"; do
    printf 'ARG=%s\n' "$arg"
  done
  printf 'END\n'
} >> "$DDCI_LOG"
`
	if err := os.WriteFile(filepath.Join(binDir, "datadog-ci"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}

	script, err := filepath.Abs(publishBuildMetricsScript)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "bash", script)
	env := make([]string, 0, 4+len(extraEnv))
	env = append(env,
		"PATH="+binDir+":"+os.Getenv("PATH"),
		"DDCI_LOG="+logFile,
		"METRICS_FILE="+metricsFile,
		"DATADOG_API_KEY=test-api-key",
	)
	for k, v := range extraEnv {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("publish_build_metrics.sh failed: %v\n%s", err, out)
	}

	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	var calls []datadogCICall
	var cur *datadogCICall
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case strings.HasPrefix(line, "CALL SITE="):
			calls = append(calls, datadogCICall{Site: strings.TrimPrefix(line, "CALL SITE=")})
			cur = &calls[len(calls)-1]
		case strings.HasPrefix(line, "ARG=") && cur != nil:
			arg := strings.TrimPrefix(line, "ARG=")
			if cur.Subcommand == "" {
				cur.Subcommand = arg
			} else {
				cur.Args = append(cur.Args, arg)
			}
		case line == "END":
			cur = nil
		}
	}
	return calls
}

func extractFlagValues(args []string, flag string) []string {
	var out []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			out = append(out, args[i+1])
			i++
		}
	}
	return out
}

func TestPublishBuildMetrics(t *testing.T) {
	t.Run("warm otelc emits restore_source tag and cache hit measures", func(t *testing.T) {
		metrics := `{
			"sample": "net_http",
			"mode": "otelc",
			"cache_mode": "warm",
			"go_version": "1.26.0",
			"otelc_version": "v1.3.1-test",
			"metrics": {
				"build_duration_samples": [1.5, 2.5],
				"binary_size_bytes": 4096,
				"dependency_sizes": []
			}
		}`
		calls := runPublishBuildMetrics(t, metrics, map[string]string{
			"GO_BUILD_CACHE_SOURCE": "default",
			"OTELC_CACHE_OUTCOME":   "success",
			"OTELC_CACHE_HIT":       "true",
			"GO_MOD_CACHE_OUTCOME":  "success",
			"GO_MOD_CACHE_HIT":      "false",
			"GSA_CACHE_OUTCOME":     "skipped",
		})
		if len(calls) != 2 || calls[0].Subcommand != "measure" || calls[1].Subcommand != "tag" {
			t.Fatalf("unexpected datadog-ci calls: %+v", calls)
		}
		measures := extractFlagValues(calls[0].Args, "--measures")
		for _, want := range []string{
			"go.build.binary_size_bytes:4096",
			"go.build.duration_seconds.0:1.5",
			"go.build.duration_seconds.1:2.5",
			"go.build.duration_seconds:2",
			"ci.cache.otelc.hit:1",
			"ci.cache.go_modules.hit:0",
		} {
			if !slices.Contains(measures, want) {
				t.Errorf("measures = %v, missing %q", measures, want)
			}
		}
		for _, m := range measures {
			if strings.HasPrefix(m, "ci.cache.gsa.hit:") {
				t.Errorf("skipped gsa cache should not emit measure: %v", measures)
			}
		}

		tags := extractFlagValues(calls[1].Args, "--tags")
		for _, want := range []string{
			"build.toolchain:otelc",
			"build.sample:net_http",
			"build.cache:warm",
			"go.version:1.26.0",
			"build.failed:false",
			"otelc.version:v1.3.1-test",
			"build.cache.restore_source:default",
		} {
			if !slices.Contains(tags, want) {
				t.Errorf("tags = %v, missing %q", tags, want)
			}
		}
	})

	t.Run("omits restore_source when GO_BUILD_CACHE_SOURCE is unset", func(t *testing.T) {
		metrics := `{
			"sample": "net_http",
			"mode": "standard",
			"cache_mode": "cold",
			"go_version": "1.26.0",
			"metrics": {
				"build_duration_samples": [3.0],
				"binary_size_bytes": 2048,
				"dependency_sizes": []
			}
		}`
		calls := runPublishBuildMetrics(t, metrics, nil)
		if len(calls) != 2 {
			t.Fatalf("got %d calls, want 2: %+v", len(calls), calls)
		}
		tags := extractFlagValues(calls[1].Args, "--tags")
		if !slices.Contains(tags, "build.cache:cold") {
			t.Errorf("tags = %v, missing build.cache:cold", tags)
		}
		for _, tag := range tags {
			if strings.HasPrefix(tag, "build.cache.restore_source:") {
				t.Errorf("unexpected restore_source tag when unset: %v", tags)
			}
		}
	})

	t.Run("partial failure averages numeric samples and marks build.failed=true", func(t *testing.T) {
		metrics := `{
			"sample": "net_http",
			"mode": "orchestrion",
			"cache_mode": "cold",
			"go_version": "1.26.0",
			"orchestrion_version": "v1.4.0",
			"metrics": {
				"build_duration_samples": [2.0, null],
				"binary_size_bytes": 1024,
				"dependency_sizes": []
			}
		}`
		calls := runPublishBuildMetrics(t, metrics, nil)
		if len(calls) != 2 {
			t.Fatalf("got %d calls, want 2", len(calls))
		}
		measures := extractFlagValues(calls[0].Args, "--measures")
		if !slices.Contains(measures, "go.build.duration_seconds:2") {
			t.Errorf("measures = %v, missing mean over numeric samples", measures)
		}
		if slices.Contains(measures, "go.build.duration_seconds.1:null") {
			t.Errorf("measures = %v, must skip null sample", measures)
		}
		tags := extractFlagValues(calls[1].Args, "--tags")
		if !slices.Contains(tags, "build.failed:true") || !slices.Contains(tags, "orchestrion.version:v1.4.0") {
			t.Errorf("tags = %v, want build.failed:true and orchestrion.version:v1.4.0", tags)
		}
	})

	t.Run("all builds failed skips measure call and publishes build.failed=true tag", func(t *testing.T) {
		metrics := `{
			"sample": "net_http",
			"mode": "standard",
			"cache_mode": "cold",
			"go_version": "1.26.0",
			"metrics": {
				"build_duration_samples": [null],
				"binary_size_bytes": null,
				"dependency_sizes": []
			}
		}`
		calls := runPublishBuildMetrics(t, metrics, nil)
		if len(calls) != 1 || calls[0].Subcommand != "tag" {
			t.Fatalf("got calls %+v, want only tag call", calls)
		}
		tags := extractFlagValues(calls[0].Args, "--tags")
		if !slices.Contains(tags, "build.failed:true") {
			t.Errorf("tags = %v, want build.failed:true", tags)
		}
	})
}
