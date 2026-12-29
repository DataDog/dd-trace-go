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
	const gotestingPkg = base + "internal/civisibility/integrations/gotesting"
	otherShuffle := []string{base + "a", gotestingPkg + "/fixture", gotestingPkg + "extra"}
	shuffle := append([]string{gotestingPkg}, otherShuffle...)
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
		write("go", `#!/usr/bin/env bash
if [[ $* == 'tool -n covdata' ]]; then
  printf 'covdata\n' >> "$CALLS"
  if [[ -n "${GO_COVDATA_FAIL:-}" ]]; then exit 1; fi
  exit 0
fi
if [[ -n "${GO_LIST_FAIL:-}" ]]; then exit 1; fi
[[ $* == 'list ./...' ]] || exit 1
printf '%s\n' "${GO_LIST_PACKAGES:-`+strings.Join(packages, " ")+`}" | tr ' ' '\n'
`)
		write("gotestsum", `#!/usr/bin/env bash
printf '%s\n' "$*" >> "$CALLS"
profile=coverage.txt
[[ $* == *gotestsum-report-noshuffle.xml* ]] && profile=coverage-noshuffle.txt
[[ $* == *gotestsum-report-exectrace.xml* ]] && profile=internal/exectracetest/coverage.txt
if [[ "$profile" == "${GOTESTSUM_FAIL_PROFILE:-}" ]]; then exit 7; fi
exit 0
`)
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
		var sawCovdata bool
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			if line == "covdata" {
				if len(groups) > 0 {
					t.Fatalf("go tool -n covdata ran after gotestsum")
				}
				sawCovdata = true
				continue
			}
			if !sawCovdata {
				t.Fatalf("gotestsum ran before go tool -n covdata")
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
	for _, shard := range []string{"all", "", "unset", "gotesting", "other"} {
		t.Run(shard, func(t *testing.T) {
			got, output, err := run(t, shard)
			if err != nil {
				t.Fatalf("script failed: %v\n%s", err, output)
			}
			want := all
			switch shard {
			case "gotesting":
				want = map[string][]string{"coverage.txt": {gotestingPkg}}
			case "other":
				want = map[string][]string{
					"coverage.txt":                        otherShuffle,
					"coverage-noshuffle.txt":              noShuffle,
					"internal/exectracetest/coverage.txt": {"./..."},
				}
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("invocations = %v, want %v", got, want)
			}
		})
	}
	t.Run("partition", func(t *testing.T) {
		union := make(map[string]bool)
		for _, shard := range []string{"gotesting", "other"} {
			got, output, err := run(t, shard)
			if err != nil {
				t.Fatalf("shard %s failed: %v\n%s", shard, err, output)
			}
			for _, selected := range got {
				for _, pkg := range selected {
					if union[pkg] {
						t.Errorf("package %s appears in multiple shards", pkg)
					}
					union[pkg] = true
				}
			}
		}
		for _, selected := range all {
			for _, pkg := range selected {
				if !union[pkg] {
					t.Errorf("package %s is missing from shards", pkg)
				}
			}
		}
	})
	for _, tc := range []struct {
		name, shard, packages string
	}{
		{"missing-gotesting", "gotesting", strings.Join(append(append([]string{}, otherShuffle...), noShuffle...), " ")},
		{"empty-other", "other", strings.Join(append([]string{gotestingPkg}, noShuffle...), " ")},
		{"empty-shuffle", "all", strings.Join(noShuffle, " ")},
		{"empty-noshuffle", "all", strings.Join(shuffle, " ")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, output, err := run(t, tc.shard, "GO_LIST_PACKAGES="+tc.packages)
			if err == nil || len(got) != 0 || !strings.Contains(output, "empty package group") && !strings.Contains(output, "selected no packages") {
				t.Fatalf("invalid package selection: invocations=%v, error=%v\n%s", got, err, output)
			}
		})
	}

	for _, shard := range []string{"invalid", "0/3", "1/3", "2/3", "0/2"} {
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
	for _, shard := range []string{"all", "gotesting", "other"} {
		for profile := range all {
			if shard == "gotesting" && profile != "coverage.txt" {
				continue
			}
			t.Run("fail/"+shard+"/"+profile, func(t *testing.T) {
				got, output, err := run(t, shard, "GOTESTSUM_FAIL_PROFILE="+profile)
				if exitErr, ok := errors.AsType[*exec.ExitError](err); !ok || exitErr.ExitCode() != 1 {
					t.Fatalf("error = %v, want exit status 1\n%s", err, output)
				}
				wantCalls := 3
				if shard == "gotesting" {
					wantCalls = 1
				}
				if len(got) != wantCalls {
					t.Fatalf("ran %d commands, want %d", len(got), wantCalls)
				}
			})
		}
		t.Run("go-list-fail/"+shard, func(t *testing.T) {
			got, _, err := run(t, shard, "GO_LIST_FAIL=1")
			if err == nil {
				t.Fatalf("shard %s succeeded when go list failed", shard)
			}
			if len(got) != 0 {
				t.Fatalf("shard %s ran tests after go list failure: %v", shard, got)
			}
		})
		t.Run("covdata-fail/"+shard, func(t *testing.T) {
			got, _, err := run(t, shard, "GO_COVDATA_FAIL=1")
			if err == nil {
				t.Fatalf("shard %s succeeded when go tool -n covdata failed", shard)
			}
			if len(got) != 0 {
				t.Fatalf("shard %s ran tests after covdata warm-up failure: %v", shard, got)
			}
		})
	}
}
