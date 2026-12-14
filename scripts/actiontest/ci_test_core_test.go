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
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestCITestCoreShards(t *testing.T) {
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
	script, err := filepath.Abs("../ci_test_core.sh")
	if err != nil {
		t.Fatal(err)
	}
	const base = "github.com/DataDog/dd-trace-go/v2/"
	shuffle := []string{base + "a", base + "b", base + "c", base + "d", base + "e"}
	noShuffle := []string{
		base + "ddtrace/tracer",
		base + "internal/civisibility/utils",
		base + "instrumentation/appsec/dyngo",
		base + "instrumentation/httptrace",
	}
	packages := append(append([]string{}, shuffle...), noShuffle...)
	run := func(t *testing.T, shard string, extraEnv ...string) (map[string][]string, string, error) {
		t.Helper()
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "internal/exectracetest"), 0o755); err != nil {
			t.Fatal(err)
		}
		write := func(name, contents string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		write("go", "#!/usr/bin/env bash\nif [[ -n \"${GO_LIST_FAIL:-}\" ]]; then exit 1; fi\n[[ $* == 'list ./...' ]] || exit 1\nprintf '%s\\n' "+strings.Join(packages, " ")+"\n")
		write("gotestsum", "#!/usr/bin/env bash\nprintf '%s\\n' \"$*\" >> \"$CALLS\"\nexit \"${GOTESTSUM_EXIT:-0}\"\n")
		calls := filepath.Join(dir, "calls")
		cmd := exec.CommandContext(t.Context(), bashPath, script)
		cmd.Dir = dir
		cmd.Env = append([]string{
			"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"GO_CMD=" + filepath.Join(dir, "go"),
			"CALLS=" + calls,
		}, extraEnv...)
		if shard != "unset" {
			cmd.Env = append(cmd.Env, "CORE_SHARD="+shard)
		}
		output, runErr := cmd.CombinedOutput()
		data, err := os.ReadFile(calls)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		groups := make(map[string][]string)
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			fields := strings.Fields(line)
			var profile string
			for i, field := range fields {
				if value, ok := strings.CutPrefix(field, "-coverprofile="); ok {
					profile = value
				}
				if field == "-covermode=atomic" {
					if strings.Contains(line, "gotestsum-report-exectrace.xml") {
						profile = "internal/exectracetest/" + profile
					}
					if _, exists := groups[profile]; exists {
						t.Fatalf("duplicate test invocation for %s", profile)
					}
					groups[profile] = fields[i+1:]
				}
			}
		}
		return groups, string(output), runErr
	}

	all := map[string][]string{
		"coverage.txt":                        shuffle,
		"coverage-noshuffle.txt":              noShuffle,
		"internal/exectracetest/coverage.txt": {"./..."},
	}
	union := make(map[string]bool)
	for _, shard := range []string{"all", "", "unset", "0/3", "1/3", "2/3"} {
		t.Run(shard, func(t *testing.T) {
			got, output, err := run(t, shard)
			if err != nil {
				t.Fatalf("script failed: %v\n%s", err, output)
			}
			want := all
			switch shard {
			case "0/3":
				want = map[string][]string{
					"coverage-noshuffle.txt":              noShuffle,
					"internal/exectracetest/coverage.txt": {"./..."},
				}
			case "1/3":
				want = map[string][]string{"coverage.txt": {shuffle[0], shuffle[2], shuffle[4]}}
			case "2/3":
				want = map[string][]string{"coverage.txt": {shuffle[1], shuffle[3]}}
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("invocations = %v, want %v", got, want)
			}
			if strings.Contains(shard, "/") {
				for _, selected := range got {
					for _, pkg := range selected {
						if union[pkg] {
							t.Errorf("package %s appears in multiple shards", pkg)
						}
						union[pkg] = true
					}
				}
			}
		})
	}
	for _, selected := range all {
		for _, pkg := range selected {
			if !union[pkg] {
				t.Errorf("package %s is missing from shards", pkg)
			}
		}
	}
	for _, shard := range []string{"invalid", "3/3", "0/2"} {
		t.Run(shard, func(t *testing.T) {
			got, output, err := run(t, shard)
			if exitErr, ok := errors.AsType[*exec.ExitError](err); !ok || exitErr.ExitCode() != 1 {
				t.Fatalf("error = %v, want exit status 1", err)
			}
			if len(got) != 0 || !strings.Contains(output, "Invalid CORE_SHARD") {
				t.Fatalf("invalid shard ran tests or had no diagnostic: %v\n%s", got, output)
			}
		})
	}
	for _, shard := range []string{"all", "0/3", "1/3", "2/3"} {
		t.Run("fail/"+shard, func(t *testing.T) {
			if _, _, err := run(t, shard, "GOTESTSUM_EXIT=1"); err == nil {
				t.Fatalf("shard %s succeeded when gotestsum failed", shard)
			}
		})
		t.Run("go-list-fail/"+shard, func(t *testing.T) {
			got, _, err := run(t, shard, "GO_LIST_FAIL=1")
			if err == nil {
				t.Fatalf("shard %s succeeded when go list failed", shard)
			}
			if len(got) != 0 {
				t.Fatalf("shard %s ran tests after go list failure: %v", shard, got)
			}
		})
	}
}
