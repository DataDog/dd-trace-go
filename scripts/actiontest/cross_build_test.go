// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package actiontest

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func requireBash4(t *testing.T) string {
	t.Helper()
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not installed")
	}
	verOut, err := exec.CommandContext(t.Context(), bashPath, "-c", `echo "${BASH_VERSINFO[0]}"`).Output()
	if err != nil {
		t.Skipf("cannot query bash version: %v", err)
	}
	if major, convErr := strconv.Atoi(strings.TrimSpace(string(verOut))); convErr != nil || major < 4 {
		t.Skipf("bash 4+ required for mapfile, got %q", strings.TrimSpace(string(verOut)))
	}
	return bashPath
}

func runCrossBuildStub(t *testing.T, bashPath string, bashArgs, extraEnv []string) ([]string, string, error) {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	const stub = `#!/usr/bin/env bash
case "${1:-}" in
  list)
    if [[ -n "${GO_LIST_FAIL:-}" ]]; then
      echo "simulated go list failure" >&2
      exit 1
    fi
    if [[ -n "${GO_LIST_EMPTY:-}" ]]; then
      printf 'pkg/onlytest||fmt\npkg/waf|Y|github.com/DataDog/go-libddwaf/v4\n'
      exit 0
    fi
    printf 'pkg/a|Y|fmt\npkg/onlytest||fmt\npkg/waf|Y|github.com/DataDog/go-libddwaf/v4\npkg/b|Y|os\n'
    ;;
  build)
    shift
    printf '%s/%s CGO=%s %s\n' "${GOOS:-}" "${GOARCH:-}" "${CGO_ENABLED:-}" "$*" >> "$CALLS"
    if [[ "${GOOS:-}/${GOARCH:-}" == "${FAIL_PORT:-}" ]]; then
      echo "simulated compile failure on ${GOOS}/${GOARCH}" >&2
      exit 1
    fi
    ;;
  *)
    echo "unexpected go subcommand: $*" >&2
    exit 2
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), bashPath, bashArgs...)
	cmd.Dir = dir
	cmd.Env = append([]string{
		"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"CALLS=" + calls,
	}, extraEnv...)
	out, runErr := cmd.CombinedOutput()
	data, readErr := os.ReadFile(calls)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		t.Fatal(readErr)
	}
	var lines []string
	if trimmed := strings.TrimSpace(string(data)); trimmed != "" {
		lines = strings.Split(trimmed, "\n")
	}
	return lines, string(out), runErr
}

func TestCrossBuildScript(t *testing.T) {
	bashPath := requireBash4(t)
	script, err := filepath.Abs("../cross_build.sh")
	if err != nil {
		t.Fatal(err)
	}
	run := func(t *testing.T, extraEnv []string, args ...string) ([]string, string, error) {
		t.Helper()
		return runCrossBuildStub(t, bashPath, append([]string{script}, args...), extraEnv)
	}

	t.Run("list-ports", func(t *testing.T) {
		got, out, err := run(t, nil, "--list-ports")
		if err != nil {
			t.Fatalf("--list-ports failed: %v\n%s", err, out)
		}
		if len(got) != 0 {
			t.Fatalf("--list-ports unexpectedly ran go build: %q", got)
		}
		want := []string{
			"linux/386", "linux/amd64", "linux/arm", "linux/arm64",
			"darwin/amd64", "darwin/arm64",
			"windows/386", "windows/amd64",
		}
		if lines := strings.Fields(out); !slices.Equal(lines, want) {
			t.Fatalf("--list-ports = %q, want %q", lines, want)
		}
	})

	t.Run("defaults", func(t *testing.T) {
		got, out, err := run(t, nil)
		if err != nil {
			t.Fatalf("default run failed: %v\n%s", err, out)
		}
		want := []string{
			"linux/386 CGO=0 pkg/a pkg/b",
			"linux/amd64 CGO=0 pkg/a pkg/b",
			"linux/arm CGO=0 pkg/a pkg/b",
			"linux/arm64 CGO=0 pkg/a pkg/b",
			"darwin/amd64 CGO=0 pkg/a pkg/b",
			"darwin/arm64 CGO=0 pkg/a pkg/b",
			"windows/386 CGO=0 pkg/a pkg/b",
			"windows/amd64 CGO=0 pkg/a pkg/b",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("builds = %q, want %q", got, want)
		}
	})

	t.Run("positional-overrides", func(t *testing.T) {
		got, out, err := run(t, nil, "darwin/arm64", "windows/386")
		if err != nil {
			t.Fatalf("override run failed: %v\n%s", err, out)
		}
		want := []string{
			"darwin/arm64 CGO=0 pkg/a pkg/b",
			"windows/386 CGO=0 pkg/a pkg/b",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("builds = %q, want %q", got, want)
		}
	})

	for _, bad := range []string{"linux", "linux/", "/amd64", "linux/amd64/extra", "linux /amd64", "linux/amd64 "} {
		t.Run("invalid-port/"+bad, func(t *testing.T) {
			got, out, err := run(t, nil, bad)
			if exitErr, ok := errors.AsType[*exec.ExitError](err); !ok || exitErr.ExitCode() != 1 {
				t.Fatalf("error = %v, want exit 1\n%s", err, out)
			}
			if len(got) != 0 || !strings.Contains(out, "invalid port:") {
				t.Fatalf("invalid port ran builds or missed diagnostic: builds=%q\n%s", got, out)
			}
		})
	}

	t.Run("invalid-port/newline", func(t *testing.T) {
		got, out, err := runCrossBuildStub(t, bashPath, []string{"-c", `source "$1" $'linux/amd64\nwindows/amd64'`, "_", script}, nil)
		if exitErr, ok := errors.AsType[*exec.ExitError](err); !ok || exitErr.ExitCode() != 1 {
			t.Fatalf("error = %v, want exit 1\n%s", err, out)
		}
		if len(got) != 0 || !strings.Contains(out, "invalid port:") {
			t.Fatalf("invalid port ran builds or missed diagnostic: builds=%q\n%s", got, out)
		}
	})

	t.Run("partial-failure-continues-and-exits-1", func(t *testing.T) {
		got, out, err := run(t, []string{"FAIL_PORT=darwin/amd64"}, "darwin/amd64", "darwin/arm64")
		if exitErr, ok := errors.AsType[*exec.ExitError](err); !ok || exitErr.ExitCode() != 1 {
			t.Fatalf("error = %v, want exit 1\n%s", err, out)
		}
		want := []string{
			"darwin/amd64 CGO=0 pkg/a pkg/b",
			"darwin/arm64 CGO=0 pkg/a pkg/b",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("builds = %q, want %q", got, want)
		}
		if !strings.Contains(out, "FAIL darwin/amd64") || !strings.Contains(out, "ok   darwin/arm64") {
			t.Fatalf("missing per-port status lines:\n%s", out)
		}
	})

	t.Run("go-list-failure", func(t *testing.T) {
		got, out, err := run(t, []string{"GO_LIST_FAIL=1"}, "linux/amd64")
		if err == nil || len(got) != 0 {
			t.Fatalf("go list failure: err=%v, builds=%q\n%s", err, got, out)
		}
	})

	t.Run("empty-package-discovery", func(t *testing.T) {
		got, out, err := run(t, []string{"GO_LIST_EMPTY=1"}, "linux/amd64")
		if err == nil || len(got) != 0 || !strings.Contains(out, "no packages discovered") {
			t.Fatalf("empty discovery: err=%v, builds=%q\n%s", err, got, out)
		}
	})
}
