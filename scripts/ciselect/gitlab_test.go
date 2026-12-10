// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const bpRunnerPath = ".gitlab/benchmarks/micro/bp-runner.yml"

var benchmarksVar = regexp.MustCompile(`BENCHMARKS: "([^"]*)"`)

// The gate reads uploaded results. It must wait for every microbenchmarks-N
// job in the local pipeline file, including jobs added after this test.
func TestPerformanceGateWaitsForEveryBenchmarkGroup(t *testing.T) {
	_, _, root := testTable(t)
	var pipeline map[string]any
	if err := yaml.Unmarshal([]byte(readText(t, root, microBenchPath)), &pipeline); err != nil {
		t.Fatal(err)
	}
	gate, ok := pipeline["pr-performance-gates"].(map[string]any)
	if !ok {
		t.Fatal("missing pr-performance-gates job")
	}
	needs := gitlabNeeds(gate["needs"])
	groups := 0
	for name, value := range pipeline {
		if !strings.HasPrefix(name, "microbenchmarks-") {
			continue
		}
		if _, ok := value.(map[string]any); !ok {
			t.Errorf("%s is not a job mapping", name)
			continue
		}
		groups++
		if !contains(needs, name) {
			t.Errorf("pr-performance-gates must need %s so it waits for that group's uploads", name)
		}
	}
	if groups == 0 {
		t.Fatal("no microbenchmark groups found")
	}
	for _, name := range needs {
		if strings.HasPrefix(name, "microbenchmarks-") && pipeline[name] == nil {
			t.Errorf("gate needs unknown benchmark group %s", name)
		}
	}
}

func gitlabNeeds(value any) []string {
	out := needsList(value)
	if entries, ok := value.([]any); ok {
		for _, entry := range entries {
			if mapping, ok := entry.(map[string]any); ok {
				if job, ok := mapping["job"].(string); ok {
					out = append(out, job)
				}
			}
		}
	}
	return out
}

func TestGitlabNeeds(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		want         []string
	}{
		{"empty", "[]", nil},
		{"strings", "[microbenchmarks-1, microbenchmarks-2]", []string{"microbenchmarks-1", "microbenchmarks-2"}},
		{"mapping", "[{job: microbenchmarks-3, artifacts: false}]", []string{"microbenchmarks-3"}},
		{"mixed", "[microbenchmarks-1, {job: microbenchmarks-3}]", []string{"microbenchmarks-1", "microbenchmarks-3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var value any
			if err := yaml.Unmarshal([]byte(tc.source), &value); err != nil {
				t.Fatal(err)
			}
			if got := gitlabNeeds(value); !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func loadBPRunnerScript(t *testing.T, root string) string {
	t.Helper()
	var cfg struct {
		Experiments []struct {
			Steps []struct {
				HowToRun string `yaml:"how_to_run_benchmarks"`
			} `yaml:"steps"`
		} `yaml:"experiments"`
	}
	if err := yaml.Unmarshal([]byte(readText(t, root, bpRunnerPath)), &cfg); err != nil {
		t.Fatal(err)
	}
	for _, exp := range cfg.Experiments {
		for _, step := range exp.Steps {
			if step.HowToRun != "" {
				return step.HowToRun
			}
		}
	}
	t.Fatalf("%s: missing how_to_run_benchmarks", bpRunnerPath)
	return ""
}

func TestBPRunnerBaselineCheck(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bp-runner microbenchmarks script runs on Linux bash runners")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	_, _, root := testTable(t)
	howToRun := loadBPRunnerScript(t, root)

	syntaxCmd := exec.CommandContext(t.Context(), "bash", "-n")
	syntaxCmd.Stdin = strings.NewReader(howToRun)
	if out, err := syntaxCmd.CombinedOutput(); err != nil {
		t.Fatalf("bash -n failed: %v\n%s", err, out)
	}

	baselineDir := t.TempDir()
	// Mirror the v2/ sentinel directory so bench_loop_x10 selects bench_loop_x10_v2.
	fixtures := map[string]string{
		"v2/.canary":                   "",
		".git/fake-blob":               "func BenchmarkNew(b *testing.B) {}\n",
		".git/scripts/ignored_test.go": "func BenchmarkNew(b *testing.B) {}\n",
		"empty_test.go":                "package fixture\n",
		"notes.txt":                    "func BenchmarkNew(b *testing.B) {}\n",
		"scripts/excluded_test.go":     "package scripts\nfunc BenchmarkExcluded(b *testing.B) {}\n",
	}
	for rel, content := range fixtures {
		p := filepath.Join(baselineDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		name        string
		bench       string
		repetitions string
		wantFail    bool
		wantText    string
	}{
		{"ignores non-test files and .git", "BenchmarkNew", "1", false, "Skipping baseline comparison."},
		{"skips absent benchmark", "BenchmarkAbsent", "1", false, "Skipping baseline comparison."},
		{"skips new package", "newpkg.BenchmarkNewPkg", "1", false, "Skipping baseline comparison."},
		{"fails and prints path when test file exists without output", "BenchmarkExcluded", "1", true, "scripts/excluded_test.go"},
		{"fails and prints path for package-qualified benchmark", "scripts.BenchmarkExcluded", "0", true, "scripts/excluded_test.go"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "bash", "-e")
			cmd.Stdin = strings.NewReader(howToRun)
			cmd.Dir = baselineDir
			cmd.Env = append(os.Environ(),
				"PARALLEL_ITEM="+tc.bench,
				"BASELINE_OR_CANDIDATE=baseline",
				"GROUP_ID=group-test",
				"REPETITIONS="+tc.repetitions,
				"ARTIFACTS_DIR="+t.TempDir(),
				"CODE_SRC="+baselineDir,
			)
			out, err := cmd.CombinedOutput()
			if (err != nil) != tc.wantFail {
				t.Fatalf("wantFail=%t, got err=%v\n%s", tc.wantFail, err, out)
			}
			if !strings.Contains(string(out), tc.wantText) {
				t.Fatalf("expected %q in output:\n%s", tc.wantText, out)
			}
		})
	}
}
