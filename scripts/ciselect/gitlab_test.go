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

const (
	bpRunnerPath   = ".gitlab/benchmarks/micro/bp-runner.yml"
	macroBenchPath = ".gitlab/benchmarks/macro/gitlab-ci.yml"
)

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

	writeFixtures := func(dir string, files map[string]string) {
		for rel, content := range files {
			p := filepath.Join(dir, rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Run from a directory with v2/ (selecting the v2 loop) and no matching
	// benchmark so bench_loop_x10 produces no output and triggers the fallback
	// check against CODE_SRC without depending on `seq 1 0` (which counts down
	// on BSD/macOS).
	runDir := t.TempDir()
	writeFixtures(runDir, map[string]string{
		"v2/.canary":    "",
		"empty_test.go": "package fixture\n",
	})

	baselineDir := t.TempDir()
	writeFixtures(baselineDir, map[string]string{
		".git/fake-blob":               "func BenchmarkNew(b *testing.B) {}\n",
		".git/scripts/ignored_test.go": "func BenchmarkNew(b *testing.B) {}\n",
		"notes.txt":                    "func BenchmarkNew(b *testing.B) {}\n",
		"scripts/excluded_test.go":     "package scripts\nfunc BenchmarkExcluded(b *testing.B) {}\n",
	})

	cases := []struct {
		name     string
		bench    string
		wantFail bool
		wantText string
	}{
		{"ignores non-test files and .git", "BenchmarkNew", false, "Skipping baseline comparison."},
		{"skips absent benchmark", "BenchmarkAbsent", false, "Skipping baseline comparison."},
		{"skips new package", "newpkg.BenchmarkNewPkg", false, "Skipping baseline comparison."},
		{"fails and prints path when test file exists without output", "BenchmarkExcluded", true, "scripts/excluded_test.go"},
		{"fails and prints path for package-qualified benchmark", "scripts.BenchmarkExcluded", true, "scripts/excluded_test.go"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "bash", "-e")
			cmd.Stdin = strings.NewReader(howToRun)
			cmd.Dir = runDir
			cmd.Env = append(os.Environ(),
				"PARALLEL_ITEM="+tc.bench,
				"BASELINE_OR_CANDIDATE=baseline",
				"GROUP_ID=group-test",
				"REPETITIONS=1",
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

// resolveGitlabJobField returns the value that job name gets for field,
// following extends the way GitLab does: a later parent overrides an earlier
// one. An explicit null is a set value, so it stops the lookup.
func resolveGitlabJobField(pipeline map[string]any, name, field string) any {
	var walk func(string, map[string]bool) (any, bool)
	walk = func(curr string, seen map[string]bool) (any, bool) {
		if seen[curr] {
			return nil, false
		}
		seen[curr] = true
		job, ok := pipeline[curr].(map[string]any)
		if !ok {
			return nil, false
		}
		if val, ok := job[field]; ok {
			return val, true
		}
		switch ext := job["extends"].(type) {
		case string:
			return walk(ext, seen)
		case []any:
			for _, entry := range slices.Backward(ext) {
				if parent, ok := entry.(string); ok {
					if val, ok := walk(parent, seen); ok {
						return val, true
					}
				}
			}
		}
		return nil, false
	}
	val, _ := walk(name, map[string]bool{})
	return val
}

func TestResolveGitlabJobField(t *testing.T) {
	pipeline := map[string]any{
		".base":    map[string]any{"resource_group": "base"},
		".other":   map[string]any{"resource_group": "other"},
		".cleared": map[string]any{"resource_group": nil},
		".empty":   map[string]any{},
		".loop-a":  map[string]any{"extends": ".loop-b"},
		".loop-b":  map[string]any{"extends": ".loop-a"},
		"own":      map[string]any{"resource_group": "own", "extends": ".base"},
		"single":   map[string]any{"extends": ".base"},
		"later":    map[string]any{"extends": []any{".base", ".other"}},
		"skip":     map[string]any{"extends": []any{".base", ".empty"}},
		"null":     map[string]any{"extends": []any{".base", ".cleared"}},
		"cycle":    map[string]any{"extends": ".loop-a"},
		"orphan":   map[string]any{"extends": ".missing"},
	}
	for name, want := range map[string]any{
		"own":     "own",
		"single":  "base",
		"later":   "other",
		"skip":    "base",
		"null":    nil,
		"cycle":   nil,
		"orphan":  nil,
		"unknown": nil,
	} {
		if got := resolveGitlabJobField(pipeline, name, "resource_group"); got != want {
			t.Errorf("resolveGitlabJobField(%q) = %v, want %v", name, got, want)
		}
	}
}

func readMacroBenchPipeline(t *testing.T) map[string]any {
	t.Helper()
	_, _, root := testTable(t)
	var pipeline map[string]any
	if err := yaml.Unmarshal([]byte(readText(t, root, macroBenchPath)), &pipeline); err != nil {
		t.Fatal(err)
	}
	return pipeline
}

func checkSLOBreachesNeeds(t *testing.T, pipeline map[string]any) []string {
	t.Helper()
	slo, ok := pipeline["check-slo-breaches"].(map[string]any)
	if !ok {
		t.Fatalf("missing check-slo-breaches job in %s", macroBenchPath)
	}
	return gitlabNeeds(slo["needs"])
}

// Jobs on the shared same-CPU pool must hold a resource_group lock, so the
// pool runs a bounded number of pods. The jobs that check-slo-breaches needs
// must not share a lock with other jobs, so the gate never queues behind them.
// Runs on main must be interruptible so bursts cancel superseded queues, and
// release-v* branches must stay non-interruptible in their own lock scope.
func TestMacrobenchmarksThrottleSameCPURunner(t *testing.T) {
	pipeline := readMacroBenchPipeline(t)
	sloNeeds := checkSLOBreachesNeeds(t, pipeline)

	const sameCPUTag = "runner:apm-k8s-same-cpu"
	const scopeVar = "MACROBENCHMARKS_RESOURCE_GROUP_SCOPE"
	// One group for the jobs that check-slo-breaches needs, and one group
	// that the Envoy and HAProxy suites share.
	const maxResourceGroups = 2

	vars, _ := pipeline["variables"].(map[string]any)
	defaultScope, _ := vars[scopeVar].(string)
	if defaultScope == "" {
		t.Fatalf("%s must define a non-empty default %s variable", macroBenchPath, scopeVar)
	}

	groups := map[string]int{}
	sloGroups := map[string]bool{}
	otherGroups := map[string]bool{}
	sameCPUJobs := 0
	for name, raw := range pipeline {
		if strings.HasPrefix(name, ".") {
			continue
		}
		switch name {
		case "variables", "include", "stages", "workflow", "default":
			continue
		}
		if _, ok := raw.(map[string]any); !ok {
			continue
		}
		tags := needsList(resolveGitlabJobField(pipeline, name, "tags"))
		if !slices.Contains(tags, sameCPUTag) {
			continue
		}
		sameCPUJobs++
		rawRG := resolveGitlabJobField(pipeline, name, "resource_group")
		rg, ok := rawRG.(string)
		if rawRG != nil && !ok {
			t.Errorf("%s has a resource_group of type %T (%v), want a string", name, rawRG, rawRG)
			continue
		}
		if rg == "" {
			t.Errorf("%s targets %s without a resource_group", name, sameCPUTag)
			continue
		}
		if !strings.Contains(rg, "$"+scopeVar) && !strings.Contains(rg, "${"+scopeVar+"}") {
			t.Errorf("%s resource_group %q must reference $%s so release branches stay isolated from main", name, rg, scopeVar)
		}
		checkMacrobenchmarkBranchRules(t, name, resolveGitlabJobField(pipeline, name, "rules"), scopeVar, defaultScope)
		groups[rg]++
		if slices.Contains(sloNeeds, name) {
			sloGroups[rg] = true
		} else {
			otherGroups[rg] = true
		}
	}

	if sameCPUJobs == 0 {
		t.Fatalf("no jobs targeting %s found in %s", sameCPUTag, macroBenchPath)
	}
	if len(groups) > maxResourceGroups {
		t.Errorf("jobs targeting %s use %d distinct resource_groups (%v), want at most %d", sameCPUTag, len(groups), groups, maxResourceGroups)
	}
	for rg := range sloGroups {
		if otherGroups[rg] {
			t.Errorf("check-slo-breaches needs jobs in resource_group %q, which other jobs share, so the gate queues behind them", rg)
		}
	}
}

func checkMacrobenchmarkBranchRules(t *testing.T, jobName string, rawRules any, scopeVar, defaultScope string) {
	t.Helper()
	rules, ok := rawRules.([]any)
	if !ok {
		t.Errorf("%s has no rules list", jobName)
		return
	}
	var sawMain, sawRelease bool
	for _, entry := range rules {
		rule, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		cond, _ := rule["if"].(string)
		if strings.Contains(cond, `"main"`) {
			sawMain = true
			if interruptible, _ := rule["interruptible"].(bool); !interruptible {
				t.Errorf("%s main rule must set interruptible: true so newer commits cancel queued runs", jobName)
			}
		}
		if strings.Contains(cond, "release-v") {
			sawRelease = true
			if interruptible, ok := rule["interruptible"].(bool); !ok || interruptible {
				t.Errorf("%s release-v* rule must set interruptible: false", jobName)
			}
			ruleVars, _ := rule["variables"].(map[string]any)
			releaseScope, _ := ruleVars[scopeVar].(string)
			if releaseScope == "" || releaseScope == defaultScope {
				t.Errorf("%s release-v* rule must override %s to a value distinct from %q, got %q", jobName, scopeVar, defaultScope, releaseScope)
			}
		}
	}
	if !sawMain {
		t.Errorf("%s rules must include a main branch rule", jobName)
	}
	if !sawRelease {
		t.Errorf("%s rules must include a release-v* branch rule", jobName)
	}
}

// check-slo-breaches reads the go-prof-app results. It must wait for every
// go-* job, and every job it needs must exist in the pipeline file.
func TestCheckSLOBreachesWaitsForEveryGoMacrobenchmark(t *testing.T) {
	pipeline := readMacroBenchPipeline(t)
	sloNeeds := checkSLOBreachesNeeds(t, pipeline)

	goJobs := 0
	for name, raw := range pipeline {
		if !strings.HasPrefix(name, "go-") {
			continue
		}
		if _, ok := raw.(map[string]any); !ok {
			t.Errorf("%s is not a job mapping", name)
			continue
		}
		goJobs++
		if !slices.Contains(sloNeeds, name) {
			t.Errorf("check-slo-breaches must need %s", name)
		}
	}
	if goJobs == 0 {
		t.Fatalf("no go-* jobs found in %s", macroBenchPath)
	}
	for _, name := range sloNeeds {
		if _, ok := pipeline[name].(map[string]any); !ok {
			t.Errorf("check-slo-breaches needs unknown job %s", name)
		}
	}
}
