// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// parseWorkflow returns the decoded workflow and its `on:` mapping.
//
// The `on` key needs care: YAML 1.1 parsers resolve a bare `on` to the boolean
// true, which is why .github/workflows/test-apps.yml writes `"on":`. Handle
// both spellings rather than depending on which rule the decoder follows.
func parseWorkflow(t *testing.T, path string) (map[string]any, map[string]any) {
	t.Helper()
	body := []byte(readText(t, filepath.Dir(path), filepath.Base(path)))
	var doc map[string]any
	if err := yaml.Unmarshal(body, &doc); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	var on map[string]any
	for _, key := range []any{"on", true} {
		if v, ok := doc[fmt.Sprint(key)]; ok {
			if m, ok := v.(map[string]any); ok {
				on = m
			}
		}
	}
	if on == nil {
		if v, ok := doc["true"]; ok {
			on, _ = v.(map[string]any)
		}
	}
	return doc, on
}

func assertUniqueStrings(t *testing.T, label string, items []string) {
	t.Helper()
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		if seen[item] {
			t.Errorf("%s contains duplicate %q", label, item)
		}
		seen[item] = true
	}
}

func assertCrossCompileRunStep(t *testing.T, job map[string]any) {
	t.Helper()
	steps, _ := job["steps"].([]any)
	for _, raw := range steps {
		step, _ := raw.(map[string]any)
		run, _ := step["run"].(string)
		if !strings.Contains(run, "./scripts/cross_build.sh") {
			continue
		}
		env, _ := step["env"].(map[string]any)
		if env["PORTS"] != "${{ matrix.ports }}" {
			t.Errorf("cross-compile run step env.PORTS = %v, want ${{ matrix.ports }}", env["PORTS"])
		}
		if !strings.Contains(run, `./scripts/cross_build.sh "${ports[@]}"`) {
			t.Errorf("cross-compile run step must pass \"${ports[@]}\" to scripts/cross_build.sh, got:\n%s", run)
		}
		return
	}
	t.Fatal("cross-compile job has no step invoking ./scripts/cross_build.sh")
}

func defaultCrossBuildPorts(t *testing.T, root string) []string {
	t.Helper()
	if bashPath, err := exec.LookPath("bash"); err == nil {
		out, err := exec.CommandContext(t.Context(), bashPath, filepath.Join(root, "scripts", "cross_build.sh"), "--list-ports").CombinedOutput()
		if err != nil {
			t.Fatalf("cross_build.sh --list-ports failed: %v\n%s", err, out)
		}
		if ports := strings.Fields(string(out)); len(ports) > 0 {
			return ports
		}
	}
	script := readText(t, root, "scripts/cross_build.sh")
	match := regexp.MustCompile(`(?m)^platforms=\(\s*([^)]*)\)`).FindStringSubmatch(script)
	if match == nil {
		t.Fatal("cross_build.sh has no default platforms array")
	}
	want := strings.Fields(match[1])
	if len(want) == 0 {
		t.Fatal("cross_build.sh has no default platforms")
	}
	return want
}

// TestCrossCompileMatrixMatchesCrossBuildPlatforms keeps the static-checks.yml
// cross-compile matrix in sync with the default ports in scripts/cross_build.sh.
func TestCrossCompileMatrixMatchesCrossBuildPlatforms(t *testing.T) {
	root, err := repoRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	want := defaultCrossBuildPorts(t, root)
	assertUniqueStrings(t, "cross_build.sh default platforms", want)

	doc, _ := parseWorkflow(t, filepath.Join(root, workflowDir, "static-checks.yml"))
	jobs, _ := doc["jobs"].(map[string]any)
	job, ok := jobs["cross-compile"].(map[string]any)
	if !ok {
		t.Fatal("static-checks.yml has no cross-compile job")
	}
	strategy, _ := job["strategy"].(map[string]any)
	matrix, _ := strategy["matrix"].(map[string]any)
	include, _ := matrix["include"].([]any)
	got := make([]string, 0, len(want))
	groups := make([]string, 0, len(include))
	for _, entry := range include {
		group, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("cross-compile matrix entry %T is not a map", entry)
		}
		groupName, _ := group["group"].(string)
		if strings.TrimSpace(groupName) == "" {
			t.Fatalf("cross-compile matrix entry has blank or non-string group %v", group["group"])
		}
		groups = append(groups, groupName)
		ports, _ := group["ports"].(string)
		fields := strings.Fields(ports)
		if len(fields) == 0 {
			t.Fatalf("cross-compile matrix group %q has no ports", groupName)
		}
		got = append(got, fields...)
	}
	assertUniqueStrings(t, "cross-compile matrix groups", groups)
	assertUniqueStrings(t, "cross-compile matrix ports", got)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("cross-compile matrix ports = %v, cross_build.sh defaults = %v", got, want)
	}
	assertCrossCompileRunStep(t, job)
}

func workflowPaths(t *testing.T) (root string, files []string) {
	t.Helper()
	root, err := repoRoot(".")
	if err != nil {
		t.Fatalf("repoRoot() = %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(root, workflowDir))
	if err != nil {
		t.Fatalf("read %s: %v", workflowDir, err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if ext := filepath.Ext(e.Name()); ext != ".yml" && ext != ".yaml" {
			continue
		}
		files = append(files, e.Name())
	}
	return root, files
}

// TestEveryWorkflowIsRegistered keeps workflow-gates complete. An unregistered
// workflow escalates to the full suite when edited, which is safe but defeats
// the point, so it should be a test failure rather than a silent cost.
func TestEveryWorkflowIsRegistered(t *testing.T) {
	tab, _, _ := testTable(t)
	_, files := workflowPaths(t)

	for _, f := range files {
		if _, ok := tab.WorkflowGates[f]; !ok {
			t.Errorf("workflow %q is not listed under workflow-gates in %s; "+
				"add it (use [] if editing it should gate nothing)", f, tableRelPath)
		}
	}
	for f := range tab.WorkflowGates {
		if !slices.Contains(files, f) {
			t.Errorf("workflow-gates in %s lists %q, which does not exist", tableRelPath, f)
		}
	}
}

// TestCacheSeedAndDisableLiterals pins the workflow literals the Go
// cache seeding program depends on. actionlint checks syntax only: a
// deleted seed literal silently reverts that workload to per-run saves, a
// deleted `cache: "false"` literal resumes a light job's pool writes or
// restores potentially incompatible instrumented archives, and
// a deleted workflow_dispatch trigger removes manual re-seeding after a
// cache-key scheme change.
func TestCacheSeedAndDisableLiterals(t *testing.T) {
	root, _ := workflowPaths(t)
	seedLiterals := map[string]int{
		"appsec.yml":                 1, // The macOS matrix job; the other jobs keep the module-only cache.
		"multios-unit-tests.yml":     1,
		"smoke-tests.yml":            4,
		"unit-integration-tests.yml": 3,
		"orchestrion.yml":            1, // The integration-test job; gated on a non-Windows runner.
		"otelc.yml":                  1, // The integration-test job; gated on a non-Windows runner.
		"dynamic-checks.yml":         1, // test-locking-package matrix; the nightly seeds it
	}
	for name, want := range seedLiterals {
		body := readText(t, filepath.Join(root, workflowDir), name)
		if got := len(seedLiteral.FindAllString(body, -1)); got != want {
			t.Errorf("%s has %d seed literals, want %d", name, got, want)
		}
	}
	cacheFalse := map[string]int{
		"static-checks.yml":           5,
		"orchestrion.yml":             1,
		"otelc.yml":                   1, // Matrix computation; both instrumented workloads keep caches on.
		"main-branch-tests.yml":       1, // ci-components-depgraph bootstrap; no caches for a go list walk.
		"test-optimization-pilot.yml": 1, // Its instrumented build must not share caches.
	}
	for name, want := range cacheFalse {
		body := readText(t, filepath.Join(root, workflowDir), name)
		if got := len(cacheFalseLiteral.FindAllString(body, -1)); got != want {
			t.Errorf("%s has %d cache-disabled literals, want %d", name, got, want)
		}
	}
	// Manual re-seeding path: main-branch-tests.yml must keep its
	// workflow_dispatch trigger so seeds can be re-made by hand, for
	// example after a cache-key scheme change (cx1 → cx2) or a scheme
	// migration where waiting for the nightly would leave pull requests
	// cold for hours.
	_, on := parseWorkflow(t, filepath.Join(root, workflowDir, "main-branch-tests.yml"))
	if _, ok := on["workflow_dispatch"]; !ok {
		t.Error("main-branch-tests.yml lacks the workflow_dispatch trigger")
	}
}

func TestBuildMetricsCachePolicy(t *testing.T) {
	root, _ := workflowPaths(t)
	path := filepath.Join(root, workflowDir, "build-metrics.yml")
	doc, on := parseWorkflow(t, path)

	conc, _ := doc["concurrency"].(map[string]any)
	if group, _ := conc["group"].(string); !strings.Contains(group, "github.event_name") {
		t.Errorf("build-metrics concurrency.group = %q, must include github.event_name", group)
	}
	dispatch, _ := on["workflow_dispatch"].(map[string]any)
	inputs, _ := dispatch["inputs"].(map[string]any)
	cacheInput, _ := inputs["cache"].(map[string]any)
	if got := fmt.Sprint(cacheInput["default"]); got != "cold" {
		t.Errorf("build-metrics workflow_dispatch.inputs.cache.default = %q, want cold", got)
	}
	if _, ok := on["pull_request"]; !ok {
		t.Error("build-metrics lacks the pull_request trigger")
	}
	push, _ := on["push"].(map[string]any)
	if got := fmt.Sprint(push["branches"]); got != "[main]" {
		t.Errorf("build-metrics push branches = %s, want [main]", got)
	}
}

var (
	ghExprQuoted   = regexp.MustCompile(`"\$\{\{[^}]*\}\}"`)
	ghExprUnquoted = regexp.MustCompile(`\$\{\{[^}]*\}\}`)
	jqVariantObj   = regexp.MustCompile(`(?s)jq\s+-cn\s+--arg\s+v\s+\S+\s+'(\{[^}]*\})'`)
)

func parseWorkflowVariant(t *testing.T, raw string) map[string]string {
	t.Helper()
	sanitized := ghExprQuoted.ReplaceAllString(raw, `"<expr>"`)
	sanitized = ghExprUnquoted.ReplaceAllString(sanitized, `"<expr>"`)
	var out map[string]string
	if err := json.Unmarshal([]byte(sanitized), &out); err != nil {
		t.Fatalf("parse workflow variant JSON %q (sanitized %q): %v", raw, sanitized, err)
	}
	return out
}

func parseJQVariantObjects(t *testing.T, script string) map[string]map[string]string {
	t.Helper()
	matches := jqVariantObj.FindAllStringSubmatch(script, -1)
	if len(matches) == 0 {
		t.Fatalf("no jq variant objects found in cache-variant step")
	}
	byInstrumentation := make(map[string]map[string]string, len(matches))
	for _, m := range matches {
		body := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(m[1], "{"), "}"))
		obj := make(map[string]string)
		for entry := range strings.SplitSeq(body, ",") {
			entry = strings.TrimSpace(entry)
			if entry == "" {
				continue
			}
			k, v, ok := strings.Cut(entry, ":")
			if !ok {
				t.Fatalf("invalid jq variant entry %q", entry)
			}
			k = strings.Trim(strings.TrimSpace(k), `"`)
			v = strings.Trim(strings.TrimSpace(v), `"`)
			obj[k] = v
		}
		inst := obj["instrumentation"]
		if inst == "" {
			t.Fatalf("jq variant object missing instrumentation key: %v", obj)
		}
		byInstrumentation[inst] = obj
	}
	return byInstrumentation
}

func inspectBuildMetricsSteps(t *testing.T, jobs map[string]any) (cfgRun, variantRun, workloadExpr string) {
	t.Helper()
	localSetupGoSteps := 0
	for jobID, value := range jobs {
		job, _ := value.(map[string]any)
		steps, _ := job["steps"].([]any)
		for _, rawStep := range steps {
			step, _ := rawStep.(map[string]any)
			uses, _ := step["uses"].(string)
			with, _ := step["with"].(map[string]any)
			if strings.HasPrefix(uses, "./") && strings.HasSuffix(uses, "actions/setup-go") {
				localSetupGoSteps++
				if _, hasSeed := with["seed"]; hasSeed {
					t.Errorf("build-metrics job %s setup-go sets seed=%v, must omit seed to rely on setup-go default", jobID, with["seed"])
				}
				if jobID == "build-metrics" {
					workloadExpr, _ = with["workload"].(string)
				}
			} else if _, hasSeed := with["seed"]; hasSeed {
				t.Errorf("build-metrics job %s sets seed=%v, must omit seed", jobID, with["seed"])
			}
			switch step["id"] {
			case "cfg":
				cfgRun, _ = step["run"].(string)
			case "cache-variant":
				variantRun, _ = step["run"].(string)
			}
		}
	}
	if localSetupGoSteps == 0 {
		t.Fatal("build-metrics has no local setup-go step")
	}
	return cfgRun, variantRun, workloadExpr
}

var pythonHeredoc = regexp.MustCompile(`(?s)python3\s+-\s+<<'PYTHON'\n(.*?)\nPYTHON`)

func verifyBuildMetricsCfgScript(t *testing.T, cfgRun string) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skipf("python3 not available: %v", err)
	}
	m := pythonHeredoc.FindStringSubmatch(cfgRun)
	if len(m) != 2 {
		t.Fatalf("build-metrics cfg step has no python3 <<'PYTHON' heredoc")
	}
	script := m[1]

	dir := t.TempDir()
	samplesFile := filepath.Join(dir, "samples.txt")
	if err := os.WriteFile(samplesFile, []byte("net_http\ngin\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runCfg := func(t *testing.T, env map[string]string) (map[string]string, error) {
		t.Helper()
		outFile := filepath.Join(t.TempDir(), "github_output")
		cmd := exec.CommandContext(t.Context(), "python3", "-")
		cmd.Stdin = strings.NewReader(script)
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"SAMPLES_FILE=" + samplesFile,
			"GITHUB_OUTPUT=" + outFile,
			"EVENT_NAME=" + env["EVENT_NAME"],
			"INPUT_CACHE=" + env["INPUT_CACHE"],
			"INPUT_SAMPLES=" + env["INPUT_SAMPLES"],
			"INPUT_MODES=" + env["INPUT_MODES"],
			"INPUT_REPEATS=" + env["INPUT_REPEATS"],
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("%w: %s", err, out)
		}
		raw, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatal(err)
		}
		got := make(map[string]string)
		for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
			k, v, ok := strings.Cut(strings.TrimRight(line, "\r"), "=")
			if ok {
				got[k] = v
			}
		}
		return got, nil
	}

	cases := []struct {
		name        string
		env         map[string]string
		wantCache   string
		wantRepeats string
		wantSamples string
		wantModes   string
		wantErr     bool
	}{
		{
			name:        "pull_request defaults to cold with 1 repeat",
			env:         map[string]string{"EVENT_NAME": "pull_request", "INPUT_CACHE": "warm"},
			wantCache:   "cold",
			wantRepeats: "1",
			wantSamples: `["net_http", "gin"]`,
			wantModes:   `["standard", "orchestrion", "otelc"]`,
		},
		{
			name:        "push defaults to cold with 3 repeats",
			env:         map[string]string{"EVENT_NAME": "push", "INPUT_CACHE": "warm"},
			wantCache:   "cold",
			wantRepeats: "3",
			wantSamples: `["net_http", "gin"]`,
			wantModes:   `["standard", "orchestrion", "otelc"]`,
		},
		{
			name:        "workflow_dispatch honors warm input and subset selection",
			env:         map[string]string{"EVENT_NAME": "workflow_dispatch", "INPUT_CACHE": "warm", "INPUT_SAMPLES": "net_http", "INPUT_MODES": "standard,otelc", "INPUT_REPEATS": "2"},
			wantCache:   "warm",
			wantRepeats: "2",
			wantSamples: `["net_http"]`,
			wantModes:   `["standard", "otelc"]`,
		},
		{
			name:        "workflow_dispatch honors cold input",
			env:         map[string]string{"EVENT_NAME": "workflow_dispatch", "INPUT_CACHE": "cold"},
			wantCache:   "cold",
			wantRepeats: "3",
			wantSamples: `["net_http", "gin"]`,
			wantModes:   `["standard", "orchestrion", "otelc"]`,
		},
		{
			name:    "rejects invalid cache policy",
			env:     map[string]string{"EVENT_NAME": "workflow_dispatch", "INPUT_CACHE": "bogus"},
			wantErr: true,
		},
		{
			name:    "rejects invalid mode",
			env:     map[string]string{"EVENT_NAME": "workflow_dispatch", "INPUT_CACHE": "cold", "INPUT_MODES": "bogus"},
			wantErr: true,
		},
		{
			name:    "rejects zero repeats",
			env:     map[string]string{"EVENT_NAME": "workflow_dispatch", "INPUT_CACHE": "cold", "INPUT_REPEATS": "0"},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := runCfg(t, tc.env)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got outputs %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("cfg python failed: %v", err)
			}
			if got["cache_mode"] != tc.wantCache {
				t.Errorf("cache_mode = %q, want %q", got["cache_mode"], tc.wantCache)
			}
			if got["repeats"] != tc.wantRepeats {
				t.Errorf("repeats = %q, want %q", got["repeats"], tc.wantRepeats)
			}
			if got["samples"] != tc.wantSamples {
				t.Errorf("samples = %q, want %q", got["samples"], tc.wantSamples)
			}
			if got["modes"] != tc.wantModes {
				t.Errorf("modes = %q, want %q", got["modes"], tc.wantModes)
			}
		})
	}
}

func TestBuildMetricsNeverSeedsAndMatchesSeededVariants(t *testing.T) {
	root, _ := workflowPaths(t)
	join := func(name string) string {
		return filepath.Join(root, workflowDir, name)
	}
	doc, _ := parseWorkflow(t, join("build-metrics.yml"))
	jobs, _ := doc["jobs"].(map[string]any)
	if jobs == nil {
		t.Fatalf("build-metrics has no jobs map")
	}

	cfgRun, variantRun, workloadExpr := inspectBuildMetricsSteps(t, jobs)
	if !strings.Contains(cfgRun, `go run ./scripts/ciselect -list-otelc-suites`) {
		t.Error("build-metrics must discover samples via ciselect -list-otelc-suites instead of hardcoding them")
	}
	t.Run("cfg script", func(t *testing.T) {
		verifyBuildMetricsCfgScript(t, cfgRun)
	})
	if !strings.Contains(workloadExpr, "format('{0}-integration', matrix.mode)") {
		t.Errorf("build-metrics setup-go workload = %q, must format '<mode>-integration'", workloadExpr)
	}

	suites, err := loadOtelcSuitesOnly(root)
	if err != nil {
		t.Fatalf("loadOtelcSuitesOnly() = %v", err)
	}
	if got := len(suites) * 3; got > 256 {
		t.Errorf("build-metrics matrix has %d jobs, exceeds GitHub 256-job cap", got)
	}

	jqVariants := parseJQVariantObjects(t, variantRun)
	lanes := []struct {
		mode       string
		workflow   string
		exprValues map[string]string
	}{
		{
			mode:     "orchestrion",
			workflow: "orchestrion.yml",
			exprValues: map[string]string{
				"runner":   "ubuntu",
				"mode":     "DRIVER",
				"coverage": "none",
				"version":  "$v",
			},
		},
		{
			mode:     "otelc",
			workflow: "otelc.yml",
			exprValues: map[string]string{
				"runner":  "ubuntu",
				"version": "$v",
			},
		},
	}

	for _, lane := range lanes {
		seededWith := setupGoStep(t, join(lane.workflow), "integration-test")
		wantWorkload := lane.mode + "-integration"
		if got := fmt.Sprint(seededWith["workload"]); got != wantWorkload {
			t.Errorf("%s integration-test workload = %q, want %q", lane.workflow, got, wantWorkload)
		}
		seededVariant := parseWorkflowVariant(t, fmt.Sprint(seededWith["variant"]))

		gotObj, ok := jqVariants[lane.mode]
		if !ok {
			t.Errorf("build-metrics cache-variant missing jq object for %q", lane.mode)
			continue
		}
		gotKeys := slices.Sorted(maps.Keys(gotObj))
		wantKeys := slices.Sorted(maps.Keys(seededVariant))
		if !slices.Equal(gotKeys, wantKeys) {
			t.Errorf("build-metrics %s cache-variant keys = %v, want %v from %s", lane.mode, gotKeys, wantKeys, lane.workflow)
		}
		for k, seededVal := range seededVariant {
			if seededVal != "<expr>" && gotObj[k] != seededVal {
				t.Errorf("build-metrics %s cache-variant[%q] = %q, want %q from %s", lane.mode, k, gotObj[k], seededVal, lane.workflow)
			}
		}
		for k, wantVal := range lane.exprValues {
			if gotObj[k] != wantVal {
				t.Errorf("build-metrics %s cache-variant[%q] = %q, want %q", lane.mode, k, gotObj[k], wantVal)
			}
		}
	}
}

func TestParametricTestsSharding(t *testing.T) {
	root, _ := workflowPaths(t)
	doc, _ := parseWorkflow(t, filepath.Join(root, workflowDir, "parametric-tests.yml"))
	jobs, ok := doc["jobs"].(map[string]any)
	if !ok {
		t.Fatal("parametric-tests.yml has no jobs")
	}
	job, ok := jobs["parametric-tests"].(map[string]any)
	if !ok {
		t.Fatal("parametric-tests.yml has no parametric-tests job")
	}
	strategy, _ := job["strategy"].(map[string]any)
	matrix, _ := strategy["matrix"].(map[string]any)
	shards, ok := matrix["shard"].([]any)
	if !ok || len(shards) < 2 {
		t.Fatalf("matrix.shard = %v, want at least 2 shards", matrix["shard"])
	}
	var wantShards []int
	for i := 1; i <= len(shards); i++ {
		wantShards = append(wantShards, i)
	}
	if got := fmt.Sprint(shards); got != fmt.Sprint(wantShards) {
		t.Errorf("matrix.shard = %s, want %v", got, wantShards)
	}
	steps, ok := job["steps"].([]any)
	if !ok {
		t.Fatal("parametric-tests job has no steps")
	}
	var foundSetupGo, foundRun bool
	for _, raw := range steps {
		step, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if uses, _ := step["uses"].(string); strings.HasPrefix(uses, "actions/setup-go@") {
			foundSetupGo = true
			with, _ := step["with"].(map[string]any)
			if got := with["cache"]; got != false {
				t.Errorf("setup-go cache = %v, want false", got)
			}
		}
		if step["name"] == "Run" {
			foundRun = true
			runCmd, _ := step["run"].(string)
			for _, flag := range []string{"--splits=${{ strategy.job-total }}", "--group=${{ matrix.shard }}"} {
				if !strings.Contains(runCmd, flag) {
					t.Errorf("Run step %q is missing %q", runCmd, flag)
				}
			}
		}
	}
	if !foundSetupGo || !foundRun {
		t.Fatal("parametric-tests must keep the setup-go and Run steps")
	}
}

// setupGoStep returns the `with` mapping of the job's Setup Go step, the
// step that uses the repository's setup-go composite action.
func setupGoStep(t *testing.T, path, jobID string) map[string]any {
	t.Helper()
	doc, _ := parseWorkflow(t, path)
	jobs, _ := doc["jobs"].(map[string]any)
	job, _ := jobs[jobID].(map[string]any)
	if job == nil {
		t.Fatalf("%s has no job %q", path, jobID)
	}
	steps, _ := job["steps"].([]any)
	for _, s := range steps {
		step, _ := s.(map[string]any)
		uses, _ := step["uses"].(string)
		if strings.HasSuffix(uses, "actions/setup-go") {
			with, _ := step["with"].(map[string]any)
			if with == nil {
				t.Fatalf("%s job %q: the setup-go step has no with block", path, jobID)
			}
			return with
		}
	}
	t.Fatalf("%s job %q has no step using the setup-go action", path, jobID)
	return nil
}

// TestGoCachePolicyPerOS pins the per-OS cache policy of APMLP-2249:
// every Windows stratum skips the isolated Go caches — the multios
// measurements in APMLP-2248 put a 1.4 GiB restore at 2.6-3.3m of
// tar.exe extraction for about 2m of saved build time — and the lanes
// whose Windows strata skip cache therefore gate both `cache` and
// `seed` on a non-Windows runner. The integration lanes additionally
// seed only their stable-alias strata, because the shared pool sat at
// its 100 GiB eviction boundary when this was decided, and a dispatch
// that overrides the pinned otelc version must stay restore-only
// because no ordinary pull request can restore that variant. A
// silently dropped condition reverts a stratum to a pointless restore
// or an unbounded seed, and actionlint cannot catch that.
func TestGoCachePolicyPerOS(t *testing.T) {
	root, _ := workflowPaths(t)
	join := func(name string) string {
		return filepath.Join(root, workflowDir, name)
	}

	// Lanes whose Windows matrix strata skip the Go caches. The runner
	// exclusion keys on what the matrix defines: matrix.runs-on for the
	// integration lanes, runner.os for the multios caller. The seed
	// gates carry each lane's extra bounds (stable alias, DRIVER mode,
	// pinned tool version).
	lanes := []struct{ name, jobID, cacheWant, seedWant string }{
		{
			name: "orchestrion.yml", jobID: "integration-test",
			cacheWant: "${{ matrix.runs-on != 'windows' }}",
			seedWant:  "${{ matrix.runs-on != 'windows' && matrix.go-version == 'stable' && matrix.mode == 'DRIVER' }}",
		},
		{
			name: "otelc.yml", jobID: "integration-test",
			cacheWant: "${{ matrix.runs-on != 'windows' }}",
			seedWant:  "${{ matrix.runs-on != 'windows' && matrix.go-version == 'stable' && inputs.otelc-version == '' }}",
		},
		{
			name: "multios-unit-tests.yml", jobID: "test-multi-os",
			cacheWant: "${{ runner.os != 'Windows' }}",
			seedWant:  "${{ runner.os != 'Windows' }}",
		},
	}
	for _, lane := range lanes {
		with := setupGoStep(t, join(lane.name), lane.jobID)
		for _, input := range []struct{ key, want string }{
			{"cache", lane.cacheWant},
			{"seed", lane.seedWant},
		} {
			got, _ := with[input.key].(string)
			if got != input.want {
				t.Errorf("%s job %q: setup-go %s = %q, want %q", lane.name, lane.jobID, input.key, got, input.want)
			}
		}
	}

	// cache: false without quotes decodes as a boolean, so a string-only
	// check can be silently bypassed.
	cacheDisabled := func(v any) bool {
		switch c := v.(type) {
		case bool:
			return !c
		case string:
			return c == "false"
		}
		return false
	}

	// The AppSec macOS matrix job seeds the isolated caches: the setup-go
	// step must keep the default (cloudx) provider and an unconditional
	// seed literal, or the strata silently stop saving on the nightly
	// run. It must also drop the restored test-result entries (go clean
	// -testcache): Go caches -v output and coverage profiles in GOCACHE,
	// so without the clean a package unchanged since the nightly seed
	// can pass without executing on the pull request's runner.
	with := setupGoStep(t, join("appsec.yml"), "macos")
	if got, _ := with["seed"].(string); got != "true" {
		t.Errorf("appsec.yml job macos: setup-go seed = %q, want the literal true", got)
	}
	if cacheDisabled(with["cache"]) {
		t.Error("appsec.yml job macos: setup-go cache is disabled, but the job needs the isolated caches")
	}
	if got, _ := with["cache-provider"].(string); got != "" {
		t.Errorf("appsec.yml job macos: setup-go cache-provider = %q, want the default cloudx provider", got)
	}
	if got, _ := with["workload"].(string); got == "" {
		t.Error("appsec.yml job macos: setup-go workload is empty, so the cache key family falls back to the job name")
	}
	if !jobRunsTestCacheClean(t, join("appsec.yml"), "macos") {
		t.Error("appsec.yml job macos: no go clean -testcache step, so a restored GOCACHE can replay cached test results")
	}
}

// TestMultiosWindowsKeepsAModuleCache pins the proxy-resilience half of
// the Windows policy: the multios lane skips the isolated caches on
// Windows because the combined restore measured net-negative there
// (APMLP-2248), but a fully cold runner also re-fetches the whole
// workspace dependency set from proxy.golang.org on every run, and a
// saturated proxy turns minutes into tens of minutes through the |direct
// fallback. The lane therefore restores a module-only archive on
// Windows (the AppSec go-pkg-mod pattern), seeded by the nightly run
// alone: the restore step must never save on pull requests, and the save
// step must stay gated on the seeding events. A dropped step pair
// silently re-exposes the lane to the proxy, and actionlint cannot
// catch that.
func TestMultiosWindowsKeepsAModuleCache(t *testing.T) {
	root, _ := workflowPaths(t)
	doc, _ := parseWorkflow(t, filepath.Join(root, workflowDir, "multios-unit-tests.yml"))
	jobs, _ := doc["jobs"].(map[string]any)
	job, _ := jobs["test-multi-os"].(map[string]any)
	if job == nil {
		t.Fatal("multios-unit-tests.yml has no job test-multi-os")
	}
	const wantKey = "go-pkg-mod-multios-${{ hashFiles('**/go.sum') }}"
	steps, _ := job["steps"].([]any)
	var restore, save map[string]any
	for _, s := range steps {
		step, _ := s.(map[string]any)
		uses, _ := step["uses"].(string)
		switch {
		case strings.Contains(uses, "cache/restore"):
			restore = step
		case strings.Contains(uses, "cache/save"):
			save = step
		}
	}
	if restore == nil {
		t.Fatal("multios test-multi-os has no actions/cache/restore step")
	}
	if save == nil {
		t.Fatal("multios test-multi-os has no actions/cache/save step")
	}
	for _, step := range []struct {
		name string
		m    map[string]any
	}{{"restore", restore}, {"save", save}} {
		with, _ := step.m["with"].(map[string]any)
		if got, _ := with["key"].(string); got != wantKey {
			t.Errorf("multios module-cache %s key = %q, want %q", step.name, got, wantKey)
		}
		// The archive must live outside the workspace: extracted module
		// trees under the workspace are swept up by the test step's
		// `go list ./...`, and their go.sum files re-key hashFiles between
		// the restore and the save.
		if got, _ := with["path"].(string); got != "${{ runner.temp }}/go_pkg_mod_cache" {
			t.Errorf("multios module-cache %s path = %q, want the RUNNER_TEMP path outside the workspace", step.name, got)
		}
		ifCond, _ := step.m["if"].(string)
		if !strings.Contains(ifCond, "runner.os == 'Windows'") {
			t.Errorf("multios module-cache %s gate %q must target the Windows stratum", step.name, ifCond)
		}
	}
	// The restore must exist on every event and never write: only the
	// save step writes, and only on the seeding events (the nightly
	// schedule through the main-branch-tests caller, or a dispatch on
	// the default branch).
	if got, _ := restore["if"].(string); strings.Contains(got, "github.event_name") {
		t.Errorf("multios module-cache restore gate %q must not exclude events: every run restores", got)
	}
	saveIf, _ := save["if"].(string)
	for _, want := range []string{
		"github.event_name == 'schedule'",
		"github.event_name == 'workflow_dispatch'",
		"github.ref == 'refs/heads/main'",
	} {
		if !strings.Contains(saveIf, want) {
			t.Errorf("multios module-cache save gate %q lacks %q: only seeding events may write", saveIf, want)
		}
	}
	// The save must not carry always(): a failed or cancelled run must not
	// publish a partial archive under an immutable key.
	if strings.Contains(saveIf, "always()") {
		t.Errorf("multios module-cache save gate %q must not force the save on failed runs", saveIf)
	}
	// The job must export GOMODCACHE at the restored directory through
	// GITHUB_ENV (an env var beats a `go env -w` default), before any go
	// command runs, or the restore is decoration.
	hasModcacheExport := false
	for _, s := range steps {
		step, _ := s.(map[string]any)
		run, _ := step["run"].(string)
		if strings.Contains(run, "GOMODCACHE=${RUNNER_TEMP}/go_pkg_mod_cache") && strings.Contains(run, "$GITHUB_ENV") {
			ifCond, _ := step["if"].(string)
			if strings.Contains(ifCond, "runner.os == 'Windows'") {
				hasModcacheExport = true
			}
		}
	}
	if !hasModcacheExport {
		t.Error("multios test-multi-os does not export GOMODCACHE at the RUNNER_TEMP module cache through GITHUB_ENV on Windows; the restored archive is unused")
	}
}

// jobRunsTestCacheClean reports whether the job runs go clean -testcache
// on its restored build cache.
func jobRunsTestCacheClean(t *testing.T, path, jobID string) bool {
	t.Helper()
	doc, _ := parseWorkflow(t, path)
	jobs, _ := doc["jobs"].(map[string]any)
	job, _ := jobs[jobID].(map[string]any)
	if job == nil {
		t.Fatalf("%s has no job %q", path, jobID)
	}
	steps, _ := job["steps"].([]any)
	for _, s := range steps {
		step, _ := s.(map[string]any)
		run, _ := step["run"].(string)
		if strings.Contains(run, "go clean -testcache") {
			return true
		}
	}
	return false
}

// TestAppSecWindowsDevDriveWiring pins the Windows-speedup wiring of the
// one Windows job that does not go through the setup-go action (which
// provisions the Dev Drive itself): the `disabled` job restores the module
// cache into the workspace, so its Dev Drive step must run before that
// restore (the build cache then lives on the Dev Drive before the first
// compile) and redirect only the build cache, because GOMODCACHE is
// managed by the workflow.
func TestAppSecWindowsDevDriveWiring(t *testing.T) {
	root, _ := workflowPaths(t)
	doc, _ := parseWorkflow(t, filepath.Join(root, workflowDir, "appsec.yml"))
	jobs, ok := doc["jobs"].(map[string]any)
	if !ok {
		t.Fatal("appsec.yml has no jobs")
	}
	disabled, ok := jobs["disabled"].(map[string]any)
	if !ok {
		t.Fatal("appsec.yml has no `disabled` job (renamed?)")
	}
	// The Dev Drive step is Windows-only: without a Windows runner in the
	// matrix the step is unreachable and the wiring above is dead.
	strategy, _ := disabled["strategy"].(map[string]any)
	matrix, _ := strategy["matrix"].(map[string]any)
	runsOn, _ := matrix["runs-on"].([]any)
	hasWindows := slices.ContainsFunc(runsOn, func(runner any) bool {
		label, ok := runner.(string)
		return ok && strings.Contains(strings.ToLower(label), "windows")
	})
	if !hasWindows {
		t.Error("appsec.yml `disabled` job needs a Windows runner to reach the Dev Drive step")
	}
	steps, ok := disabled["steps"].([]any)
	if !ok {
		t.Fatal("appsec.yml `disabled` job has no steps")
	}
	indexOf := func(match func(map[string]any) bool) int {
		for i, raw := range steps {
			if step, ok := raw.(map[string]any); ok && match(step) {
				return i
			}
		}
		return -1
	}
	devDrive := indexOf(func(step map[string]any) bool { return step["uses"] == "./.github/actions/windows-dev-drive" })
	if devDrive < 0 {
		t.Fatal("appsec.yml `disabled` job does not use ./.github/actions/windows-dev-drive; " +
			"its Windows builds and cache restore stay on the slow default volume")
	}
	step, _ := steps[devDrive].(map[string]any)
	if got := step["if"]; got != "runner.os == 'Windows'" {
		t.Errorf("the AppSec Dev Drive step has condition %v, want runner.os == 'Windows'", got)
	}
	if with, _ := step["with"].(map[string]any); with["redirect"] != "gocache" {
		t.Errorf("the Dev Drive step must redirect gocache only (GOMODCACHE is restored into the workspace by this job), got with %v", with)
	}
	restore := indexOf(func(step map[string]any) bool { return step["name"] == "Restore Go modules cache" })
	if restore < 0 {
		t.Error("appsec.yml `disabled` job has no `Restore Go modules cache` step (renamed?)")
	}
	if restore >= 0 && restore < devDrive {
		t.Error("the Dev Drive step runs after the module-cache restore; it must come first so the build cache lands on the Dev Drive before the first compile")
	}
}

func TestSeedGatesAndTraceCheckPairing(t *testing.T) {
	root, _ := workflowPaths(t)

	ui := readText(t, filepath.Join(root, workflowDir), "unit-integration-tests.yml")
	gates := regexp.MustCompile(`(?m)^\s+seed: .+$`).FindAllString(ui, -1)
	if len(gates) != 3 {
		t.Fatalf("unit-integration-tests.yml has %d seed literals, want 3", len(gates))
	}
	doc, _ := parseWorkflow(t, filepath.Join(root, workflowDir, "unit-integration-tests.yml"))
	jobs, _ := doc["jobs"].(map[string]any)
	for _, jobID := range []string{"test-contrib-matrix", "test-core", "test-telemetry-errors-e2e"} {
		job, _ := jobs[jobID].(map[string]any)
		steps, _ := job["steps"].([]any)
		var got any
		for _, raw := range steps {
			step, _ := raw.(map[string]any)
			if step["uses"] == "./.github/actions/setup-go" {
				with, _ := step["with"].(map[string]any)
				got = with["seed"]
			}
		}
		want := "true"
		if got != want {
			t.Errorf("%s seed gate = %q, want %q", jobID, got, want)
		}
	}

	// The push matrix keeps the single highest version; every other
	// event runs both supported versions.
	mb := readText(t, filepath.Join(root, workflowDir), "main-branch-tests.yml")
	const wantMatrix = `go-version: ${{ fromJSON(github.event_name == 'push' && '["stable"]' || '["oldstable", "stable"]') }}`
	if !strings.Contains(mb, wantMatrix) {
		t.Errorf("main-branch-tests.yml lacks the push-gated version matrix %q", wantMatrix)
	}

	// The trace-check download pattern pairs with the upload name.
	var name, pattern string
	for _, jobAny := range []any{jobs["test-contrib-matrix"], jobs["test-contrib"]} {
		job, _ := jobAny.(map[string]any)
		steps, _ := job["steps"].([]any)
		for _, s := range steps {
			step, _ := s.(map[string]any)
			uses, _ := step["uses"].(string)
			with, _ := step["with"].(map[string]any)
			switch {
			case strings.Contains(uses, "upload-artifact"):
				name, _ = with["name"].(string)
			case strings.Contains(uses, "download-artifact"):
				pattern, _ = with["pattern"].(string)
			}
		}
	}
	if name == "" || pattern == "" {
		t.Fatalf("trace-check upload name %q or download pattern %q not found", name, pattern)
	}
	if !strings.HasPrefix(pattern, strings.TrimSuffix(name, "-${{ strategy.job-index }}")) {
		t.Errorf("pattern %q does not pair with upload name %q", pattern, name)
	}
}

func TestUnitIntegrationTestCoreSharding(t *testing.T) {
	root, _ := workflowPaths(t)
	doc, _ := parseWorkflow(t, filepath.Join(root, workflowDir, "unit-integration-tests.yml"))
	jobs, _ := doc["jobs"].(map[string]any)
	job, _ := jobs["test-core"].(map[string]any)
	strategy, _ := job["strategy"].(map[string]any)
	matrix, _ := strategy["matrix"].(map[string]any)
	const wantShardExpr = `${{ fromJSON((github.event_name == 'schedule' || github.event_name == 'workflow_dispatch') && '["all"]' || '["gotesting", "other"]') }}`
	if matrix["shard"] != wantShardExpr {
		t.Errorf("test-core shard matrix = %q, want %q", matrix["shard"], wantShardExpr)
	}
	steps, _ := job["steps"].([]any)
	checked := make(map[string]bool)
	for _, raw := range steps {
		step, _ := raw.(map[string]any)
		name, _ := step["name"].(string)
		with, _ := step["with"].(map[string]any)
		switch name {
		case "Test Core":
			env, _ := step["env"].(map[string]any)
			if env["CORE_SHARD"] != "${{ matrix.shard }}" {
				t.Errorf("Test Core CORE_SHARD = %q", env["CORE_SHARD"])
			}
		case "Upload Coverage to Datadog":
			const wantFiles = "${{ matrix.shard == 'gotesting' && 'coverage.txt' || 'coverage.txt coverage-noshuffle.txt ./internal/exectracetest/coverage.txt' }}"
			if with["files"] != wantFiles {
				t.Errorf("core coverage files = %q, want %q", with["files"], wantFiles)
			}
		case "Start CI service containers", "Wait for CI service containers", "Install orchestrion binary":
			if step["if"] != "matrix.shard != 'gotesting'" {
				t.Errorf("%s condition = %q", name, step["if"])
			}
		case "Stop CI service containers":
			if step["if"] != "always() && matrix.shard != 'gotesting'" {
				t.Errorf("%s condition = %q", name, step["if"])
			}
		default:
			continue
		}
		checked[name] = true
	}
	for _, name := range []string{
		"Test Core", "Upload Coverage to Datadog", "Start CI service containers",
		"Wait for CI service containers", "Install orchestrion binary", "Stop CI service containers",
	} {
		if !checked[name] {
			t.Errorf("missing test-core step %q", name)
		}
	}
}

var (
	seedLiteral       = regexp.MustCompile(`(?m)^\s+seed:`)
	cacheFalseLiteral = regexp.MustCompile(`(?m)^\s+cache: "false"$`)
	// bareRefGroup matches a concurrency group that is nothing but the ref,
	// with any spacing between the handlebars.
	bareRefGroup = regexp.MustCompile(`^\s*\$\{\{\s*github\.ref\s*\}\}\s*$`)
)

// TestConcurrencyGroupsAreNamespaced rejects a concurrency group that is
// nothing but the ref.
//
// Group names are repository-scoped, not workflow-scoped, so two workflows
// with a bare-ref group collide on every shared ref. On 2026-10-30 that
// exact collision made the smoke-tests nightly cancel the main-branch-tests
// nightly -- both ran on refs/heads/main with cancel-in-progress -- and
// neither workflow can be distinguished from a future workflow reintroducing
// the same mistake by review alone. A group is therefore only valid when it
// carries something workflow-identifying (a literal prefix, github.workflow,
// or any other expression) alongside the ref.
func TestConcurrencyGroupsAreNamespaced(t *testing.T) {
	root, files := workflowPaths(t)

	for _, f := range files {
		doc, _ := parseWorkflow(t, filepath.Join(root, workflowDir, f))
		for where, group := range concurrencyGroups(doc) {
			if err := bareRefGroupError(f, where, group); err != nil {
				t.Error(err)
			}
		}
	}
}

// concurrencyGroups collects every concurrency group declared in a parsed
// workflow: the workflow-level one under "workflow", job-level ones under
// the job's name. Both declaration forms count -- the mapping with a group
// key, and the scalar shorthand `concurrency: <group>`.
func concurrencyGroups(doc map[string]any) map[string]string {
	groups := map[string]string{}
	add := func(where string, conc any) {
		switch c := conc.(type) {
		case map[string]any:
			group, _ := c["group"].(string)
			groups[where] = group
		case string:
			groups[where] = c
		}
	}
	add("workflow", doc["concurrency"])
	jobs, _ := doc["jobs"].(map[string]any)
	for name, raw := range jobs {
		job, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		add("job "+name, job["concurrency"])
	}
	return groups
}

// bareRefGroupError reports a group that is nothing but the ref, or a
// declared concurrency block with no group at all.
func bareRefGroupError(f, where, group string) error {
	if group == "" {
		return fmt.Errorf("%s: %s declares concurrency without a group", f, where)
	}
	if bareRefGroup.MatchString(group) {
		return fmt.Errorf("%s: %s concurrency group %q is a bare ref. Group names are "+
			"repository-scoped, so a second workflow with the same group on the "+
			"same ref would cancel this one's runs (the 2026-10-30 nightly "+
			"collision). Prefix the group with github.workflow or a literal, "+
			"e.g. ${{ github.workflow }}-%s", f, where, group, group)
	}
	return nil
}

// TestConcurrencyGroupForms covers every declaration shape the invariant
// must police. The scalar shorthand `concurrency: <group>` is valid GitHub
// Actions syntax and parses as a plain string, so a check that reads only the
// mapping form would let a bare-ref group slip through it.
func TestConcurrencyGroupForms(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr bool
	}{
		{
			name:    "scalar bare ref",
			yaml:    "concurrency: ${{ github.ref }}",
			wantErr: true,
		},
		{
			name: "scalar namespaced",
			yaml: "concurrency: smoke-${{ github.ref }}",
		},
		{
			name:    "mapping bare ref",
			yaml:    "concurrency:\n  group: ${{ github.ref }}\n  cancel-in-progress: true",
			wantErr: true,
		},
		{
			name: "mapping namespaced",
			yaml: "concurrency:\n  group: ${{ github.workflow }}-${{ github.ref }}\n  cancel-in-progress: true",
		},
		{
			name:    "job-level scalar bare ref",
			yaml:    "jobs:\n  test:\n    concurrency: ${{ github.ref }}",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var doc map[string]any
			if err := yaml.Unmarshal([]byte(tt.yaml), &doc); err != nil {
				t.Fatalf("parse: %v", err)
			}
			groups := concurrencyGroups(doc)
			if len(groups) == 0 {
				t.Fatalf("no concurrency group collected from %q", tt.yaml)
			}
			for where, group := range groups {
				err := bareRefGroupError("test.yml", where, group)
				if got := err != nil; got != tt.wantErr {
					t.Errorf("bareRefGroupError(%q) = %v, want error: %t", group, err, tt.wantErr)
				}
			}
		})
	}
}

// TestNativePathFiltersAreDeclared pins down which workflows are allowed to
// filter themselves with a native `paths:` block. Native filters are an
// allowlist and therefore unsafe by default -- a new directory matches nothing
// and the workflow silently stops running -- so adding one has to be a
// deliberate edit to the table, not just to a workflow.
func TestNativePathFiltersAreDeclared(t *testing.T) {
	tab, _, root := testTable(t)
	_, files := workflowPaths(t)

	allowed := map[string]bool{}
	for _, f := range tab.NativePathFilters {
		allowed[f] = true
	}

	for _, f := range files {
		_, on := parseWorkflow(t, filepath.Join(root, workflowDir, f))
		pr, ok := on["pull_request"].(map[string]any)
		if !ok {
			continue
		}
		raw, hasPaths := pr["paths"]
		_, hasIgnore := pr["paths-ignore"]
		if hasPaths && hasIgnore {
			t.Errorf("%s sets both paths and paths-ignore on pull_request; GitHub rejects that", f)
		}
		if !hasPaths {
			if allowed[f] {
				t.Errorf("%s is listed under native-path-filters but has no pull_request paths block", f)
			}
			continue
		}
		if !allowed[f] {
			t.Errorf("%s uses a native pull_request paths filter but is not listed under "+
				"native-path-filters in %s. Either add it there with a rationale, or gate the "+
				"workflow through the changes job instead.", f, tableRelPath)
			continue
		}

		globs, _ := raw.([]any)
		selfReferenced := false
		for _, g := range globs {
			glob, _ := g.(string)
			if strings.HasSuffix(glob, "/"+f) || glob == f {
				selfReferenced = true
			}
		}
		if !selfReferenced {
			t.Errorf("%s does not list itself in its own paths filter, so editing it "+
				"cannot be validated by running it", f)
		}
	}
}

// TestNativePathFilterGlobsAreLive catches a filter that has outlived the
// directory it names. In an allowlist a dead glob quietly narrows coverage.
func TestNativePathFilterGlobsAreLive(t *testing.T) {
	tab, _, root := testTable(t)
	tracked := trackedFiles(t, root)

	for _, f := range tab.NativePathFilters {
		_, on := parseWorkflow(t, filepath.Join(root, workflowDir, f))
		pr, ok := on["pull_request"].(map[string]any)
		if !ok {
			continue
		}
		globs, _ := pr["paths"].([]any)
		for _, g := range globs {
			glob, _ := g.(string)
			// A leading '!' excludes; later patterns win. The exclusion still
			// has to name something real, or it is dead weight hiding the fact
			// that the pattern it was meant to narrow is now unbounded.
			glob = strings.TrimPrefix(glob, "!")
			p, err := parseGitHubGlob(glob)
			if err != nil {
				t.Errorf("%s: paths entry %q: %v", f, glob, err)
				continue
			}
			if !slices.ContainsFunc(tracked, p.match) {
				t.Errorf("%s: paths entry %q matches no tracked file", f, glob)
			}
		}
	}
}

// parseGitHubGlob accepts the handful of extra shapes the existing native
// filters use on top of the four forms the rule table allows.
func parseGitHubGlob(glob string) (pattern, error) {
	if p, err := parsePattern(glob); err == nil {
		return p, nil
	}
	// "contrib/**/appsec.go": any depth under a prefix, fixed basename.
	if i := strings.Index(glob, "/**/"); i > 0 {
		prefix := glob[:i]
		rest := glob[i+len("/**/"):]
		if !strings.Contains(rest, "/") && !strings.Contains(rest, "*") {
			return pattern{raw: glob, subtree: prefix, glob: rest, anyDepth: true}, nil
		}
	}
	return pattern{}, errors.New("unsupported glob shape")
}

// TestGatedWorkflowsHaveAChangesJob asserts the wiring is actually present: a
// workflow whose jobs reference needs.changes must define that job, and every
// join job must depend on it so a dead classifier cannot report green.
func TestGatedWorkflowsHaveAChangesJob(t *testing.T) {
	root, files := workflowPaths(t)

	joinJobs := map[string]string{
		"pull-request.yml":   "pull-request-tests-done",
		"system-tests.yml":   "system-tests-done",
		"orchestrion.yml":    "integration-test-done",
		"otelc.yml":          "integration-test-done",
		"dynamic-checks.yml": "dynamic-checks-summary",
		"smoke-tests.yml":    "smoke-tests-done",
	}

	for _, f := range files {
		path := filepath.Join(root, workflowDir, f)
		usesChanges := strings.Contains(readText(t, root, workflowDir+"/"+f), "needs.changes.")
		doc, _ := parseWorkflow(t, path)
		jobs, _ := doc["jobs"].(map[string]any)

		if usesChanges {
			if _, ok := jobs["changes"]; !ok {
				t.Errorf("%s references needs.changes but defines no `changes` job", f)
			}
		}

		join, expected := joinJobs[f]
		if !expected {
			continue
		}
		jobRaw, ok := jobs[join]
		if !ok {
			t.Errorf("%s: join job %q is missing; it mints a stable check name and must not be renamed", f, join)
			continue
		}
		if !usesChanges {
			continue
		}
		job, _ := jobRaw.(map[string]any)
		needs := needsList(job["needs"])
		if !contains(needs, "changes") {
			t.Errorf("%s: join job %q does not list `changes` in needs. Without it a failed "+
				"classifier leaves every dependency 'skipped' and the gate reports green.", f, join)
		}
		if cond, _ := job["if"].(string); usesChanges && !strings.Contains(cond, "cancelled") {
			t.Errorf("%s: join job %q has if: %q; it must run unless cancelled so the check "+
				"name always reports", f, join, cond)
		}
	}
}

func needsList(v any) []string {
	switch n := v.(type) {
	case string:
		return []string{n}
	case []any:
		var out []string
		for _, e := range n {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func contains(haystack []string, needle string) bool {
	return slices.Contains(haystack, needle)
}

// TestCIConfigGateRunsTheseTests closes the loop opened by the component
// table: .github/workflows/** and .gitlab/** enable `static-actions` so these
// invariants run when the files they check are edited. That only works if the
// job behind that gate actually runs them.
//
// Without this, a workflow-only pull request enables static-actions and nothing
// else -- not static-copyright, whose `make lint/misc` is the other caller --
// so workflows_test.go and gitlab_test.go would silently not run on precisely
// the changes they exist to police.
func TestCIConfigGateRunsTheseTests(t *testing.T) {
	tab, _, root := testTable(t)

	const gate = "static-actions"
	for _, id := range []string{"workflows", "workflow-codegen", "gitlab"} {
		var found *component
		for i := range tab.Components {
			if tab.Components[i].ID == id {
				found = &tab.Components[i]
				break
			}
		}
		if found == nil {
			t.Errorf("component %q is missing from %s", id, tableRelPath)
			continue
		}
		gates, err := tab.expand(found.Gates, nil)
		if err != nil {
			t.Fatalf("component %q: %v", id, err)
		}
		if !contains(gates, gate) {
			t.Errorf("component %q does not enable %q, so editing its paths would not run "+
				"the scripts/ciselect invariants that check those very files", id, gate)
		}
	}

	// The job behind the gate has to run them.
	body := readText(t, root, workflowDir+"/static-checks.yml")
	job := body[strings.Index(body, "  check-github-actions:"):]
	if end := strings.Index(job, "\n  check-modules:"); end > 0 {
		job = job[:end]
	}
	if !strings.Contains(job, "go test ./scripts/ciselect/") {
		t.Errorf("static-checks.yml job check-github-actions (gated on %q) does not run "+
			"`go test ./scripts/ciselect/`; the gate would then be decorative", gate)
	}
}

// TestJoinJobsRejectDependencyInducedSkips pins the correction to the join
// jobs.
//
// GitHub applies an implicit success() to every `needs:`, so a job whose
// prerequisite failed reports 'skipped' -- the same conclusion a deliberately
// gated-off job reports. A join job that accepts every skip therefore goes
// green when an upstream job failed, which is strictly worse than the
// `!= 'success'` test it replaced. The fix is a clause requiring real success
// whenever the classifier says the gate is on, and it is easy to drop while
// editing these conditions, so assert its shape.
func TestJoinJobsRejectDependencyInducedSkips(t *testing.T) {
	_, _, root := testTable(t)

	tests := []struct {
		workflow string
		job      string
		// strict is the guard that must appear in the failure condition.
		strict []string
		// deps must all be listed in `needs:`, so a direct failure is caught
		// even when it is not upstream of the gated job.
		deps []string
	}{
		{
			workflow: "pull-request.yml",
			job:      "pull-request-tests-done",
			strict:   []string{"needs.changes.outputs.pull-request-tests == 'true'"},
			deps:     []string{"changes", "warm-repo-cache", "unit-integration-tests", "multios-unit-tests"},
		},
		{
			workflow: "system-tests.yml",
			job:      "system-tests-done",
			strict:   []string{"needs.changes.outputs.system-tests == 'true'"},
			deps: []string{
				"changes", "build-system-tests-binaries",
				"build-service-extensions-callout", "build-haproxy",
				"build-apim-callout", "system-tests",
			},
		},
		{
			workflow: "orchestrion.yml",
			job:      "integration-test-done",
			strict:   []string{"needs.changes.outputs.orchestrion == 'true'"},
			deps: []string{
				"changes", "generate", "go-versions-matrix",
				"service-containers", "integration-test",
			},
		},
		{
			workflow: "otelc.yml",
			job:      "integration-test-done",
			strict: []string{
				"needs.changes.outputs.otelc == 'true'",
				"needs.changes.outputs.otelc-suites != 'NONE'",
				"needs.integration-test.result != 'success'",
				"needs.external-app.result != 'success'",
			},
			deps: []string{"changes", "go-versions-matrix", "service-containers", "integration-test", "external-app"},
		},
		{
			workflow: "benchmark-apps.yml",
			job:      "benchmark-apps-done",
			strict:   []string{"needs.changes.outputs.benchmark-apps == 'true'"},
			deps:     []string{"changes", "benchmark-apps"},
		},
		{
			workflow: "unit-integration-tests.yml",
			job:      "test-contrib",
			strict:   []string{"needs.set-up.outputs.has-contribs == 'true'"},
			deps:     []string{"set-up", "test-contrib-matrix"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.workflow+"/"+tt.job, func(t *testing.T) {
			path := filepath.Join(root, workflowDir, tt.workflow)
			doc, _ := parseWorkflow(t, path)
			jobs, _ := doc["jobs"].(map[string]any)
			job, ok := jobs[tt.job].(map[string]any)
			if !ok {
				t.Fatalf("%s: job %q is missing", tt.workflow, tt.job)
			}

			needs := needsList(job["needs"])
			for _, d := range tt.deps {
				if !contains(needs, d) {
					t.Errorf("%s job %q does not list %q in needs; a direct failure there "+
						"would not be caught", tt.workflow, tt.job, d)
				}
			}

			// Find the Failure step's condition.
			steps, _ := job["steps"].([]any)
			var cond string
			for _, raw := range steps {
				step, _ := raw.(map[string]any)
				if name, _ := step["name"].(string); name == "Failure" {
					cond, _ = step["if"].(string)
				}
			}
			if cond == "" {
				t.Fatalf("%s job %q has no Failure step with an if: condition", tt.workflow, tt.job)
			}
			for _, want := range tt.strict {
				if !strings.Contains(cond, want) {
					t.Errorf("%s job %q failure condition is missing %q. Without it a "+
						"prerequisite failure reports 'skipped' and this gate reports green.",
						tt.workflow, tt.job, want)
				}
			}
			for _, d := range tt.deps {
				if d == "changes" || d == "set-up" {
					continue // checked by their own explicit result != 'success' clause
				}
				marker := "needs." + d + ".result"
				if !strings.Contains(cond, marker) {
					t.Errorf("%s job %q failure condition never inspects %s", tt.workflow, tt.job, marker)
				}
			}
		})
	}
}

// TestCoverageUploadsRespectRetries pins the guard that keeps a retried run
// from publishing coverage.
//
// gotestsum's --rerun-fails overwrites -coverprofile with the partial profile
// of the rerun, so a job that retried has a collapsed coverage figure. Both
// Upload Coverage steps therefore have to skip when retries are on. They run
// `if: always()`, so dropping the clause does not fail anything: the upload
// just silently publishes the wrong number against the pull request's SHA.
// That is the bug this guard exists to prevent from coming back.
//
// The RERUN_FAILS env assertion is the other half. Without it the scripts
// never see the input, so retries would be off while the upload was skipped --
// the inverse mistake, and equally silent.
func TestCoverageUploadsRespectRetries(t *testing.T) {
	_, _, root := testTable(t)

	const (
		workflow = "unit-integration-tests.yml"
		stepName = "Upload Coverage to Datadog"
	)
	// Both values the scripts treat as "retries off" must appear, or a caller
	// passing the other one loses its coverage upload while running no retries.
	wantClauses := []string{
		"inputs.rerun-fails == ''",
		"inputs.rerun-fails == '0'",
	}

	doc, _ := parseWorkflow(t, filepath.Join(root, workflowDir, workflow))
	jobs, _ := doc["jobs"].(map[string]any)

	found := 0
	for _, jobName := range []string{"test-core", "test-contrib-matrix"} {
		job, ok := jobs[jobName].(map[string]any)
		if !ok {
			t.Errorf("%s: job %q is missing", workflow, jobName)
			continue
		}
		steps, _ := job["steps"].([]any)

		var sawRerunEnv bool
		for _, raw := range steps {
			step, _ := raw.(map[string]any)
			if env, ok := step["env"].(map[string]any); ok {
				if v, ok := env["RERUN_FAILS"].(string); ok && strings.Contains(v, "inputs.rerun-fails") {
					sawRerunEnv = true
				}
			}
			name, _ := step["name"].(string)
			if name != stepName {
				continue
			}
			found++
			cond, _ := step["if"].(string)
			if cond == "" {
				t.Errorf("%s job %q: step %q has no if: condition, so it uploads coverage "+
					"even from a run that retried", workflow, jobName, stepName)
				continue
			}
			for _, want := range wantClauses {
				if !strings.Contains(cond, want) {
					t.Errorf("%s job %q: step %q condition %q is missing %q. A retried run "+
						"would publish the rerun's partial coverprofile for this SHA.",
						workflow, jobName, stepName, cond, want)
				}
			}
		}
		if !sawRerunEnv {
			t.Errorf("%s job %q never passes inputs.rerun-fails through as RERUN_FAILS, so "+
				"the test scripts cannot act on it", workflow, jobName)
		}
	}
	if found != 2 {
		t.Errorf("found %d %q steps in %s, want 2 (one per test job); a renamed or added "+
			"upload step needs this guard too", found, stepName, workflow)
	}
}

func TestOTelcVersionPinsMatch(t *testing.T) {
	_, _, root := testTable(t)
	doc, _ := parseWorkflow(t, filepath.Join(root, workflowDir, "otelc.yml"))
	env, _ := doc["env"].(map[string]any)
	expr, _ := env["OTELC_VERSION"].(string)
	fallback := regexp.MustCompile(`\|\|\s*'([^']*)'\s*\}\}$`).FindStringSubmatch(expr)
	if len(fallback) != 2 || fallback[1] == "" {
		t.Fatalf("otelc.yml env.OTELC_VERSION = %q, want a non-empty single-quoted fallback version", expr)
	}

	doc, _ = parseWorkflow(t, filepath.Join(root, workflowDir, "build-metrics.yml"))
	env, _ = doc["env"].(map[string]any)
	ref, _ := env["OTELC_REF"].(string)
	if ref == "" {
		t.Fatal("build-metrics.yml env.OTELC_REF is empty")
	}
	if fallback[1] != ref {
		t.Errorf("otelc.yml env.OTELC_VERSION fallback = %q, build-metrics.yml env.OTELC_REF = %q, want matching versions", fallback[1], ref)
	}
}

// TestOTelcGatedJobsKeepTheClassifierCondition pins the if: on the expensive
// jobs. Nothing else asserts it: deleting the condition re-runs the full
// three-OS matrix on every pull request, and the suite stays green.
func TestOTelcGatedJobsKeepTheClassifierCondition(t *testing.T) {
	_, _, root := testTable(t)
	path := filepath.Join(root, workflowDir, "otelc.yml")
	doc, _ := parseWorkflow(t, path)
	jobs, _ := doc["jobs"].(map[string]any)
	for _, job := range []string{"go-versions-matrix", "integration-test", "external-app"} {
		j, _ := jobs[job].(map[string]any)
		cond, _ := j["if"].(string)
		if !strings.Contains(cond, "needs.changes.outputs.otelc == 'true'") {
			t.Errorf("%s lost the classifier condition", job)
		}
	}
}

// TestOTelcWorkflowUsesCiselectDiscoveryFlags verifies that otelc.yml invokes
// ciselect with -list-otelc-modules in both integration-test and external-app,
// and with -list-otelc-suites in integration-test, and that running ciselect
// with both flags succeeds.
func TestOTelcWorkflowUsesCiselectDiscoveryFlags(t *testing.T) {
	_, _, root := testTable(t)
	body := readText(t, root, workflowDir+"/otelc.yml")

	// -list-otelc-modules must appear in both integration-test and external-app.
	if count := strings.Count(body, "-list-otelc-modules"); count < 2 {
		t.Errorf("otelc.yml contains -list-otelc-modules %d time(s), want at least 2 "+
			"(one in integration-test, one in external-app)", count)
	}
	// -list-otelc-suites must appear in integration-test.
	if !strings.Contains(body, "-list-otelc-suites") {
		t.Error("otelc.yml does not contain -list-otelc-suites")
	}

	// Both flags must succeed when ciselect is invoked directly.
	for _, flag := range []string{"-list-otelc-modules", "-list-otelc-suites"} {
		var stdout strings.Builder
		if err := run([]string{flag}, strings.NewReader(""), &stdout); err != nil {
			t.Errorf("run(%s) failed: %v", flag, err)
			continue
		}
		if stdout.Len() == 0 {
			t.Errorf("run(%s) produced no output", flag)
		}
	}
}

// TestOrchestrionRunsOnTheMergeQueue pins the merge-queue push trigger on the
// orchestrion lane: it is what makes a narrowed pull-request run safe, and
// removing it stops the full lane run before landing on main with no test
// failing.
func TestOrchestrionRunsOnTheMergeQueue(t *testing.T) {
	_, _, root := testTable(t)
	body := readText(t, root, workflowDir+"/orchestrion.yml")
	if !strings.Contains(body, "- mq-working-branch-**") {
		t.Errorf("orchestrion.yml stopped triggering on merge-queue pushes")
	}
}

// TestOTelcSkipsTheMergeQueue is the counterpart of
// TestOrchestrionRunsOnTheMergeQueue: the merge queue deliberately excludes
// the OTelc lane (see .github/AGENTS.md).
func TestOTelcSkipsTheMergeQueue(t *testing.T) {
	assertSkipsTheMergeQueue(t, "otelc.yml", "OTelc lane")
}

// TestRequiredModuleTagsSkipsTheMergeQueue keeps the required module tags check
// out of the merge queue. The workflow relies on pull_request event context and
// prints tag commands for the pull request head rather than an ephemeral queue
// commit.
func TestRequiredModuleTagsSkipsTheMergeQueue(t *testing.T) {
	assertSkipsTheMergeQueue(t, "required-module-tags.yml", "required module tags lane")
}

// assertSkipsTheMergeQueue asserts that the on.push.branches list of file
// keeps every merge-queue branch out. GitHub evaluates the entries in order,
// so a "!" entry after a positive entry legitimately excludes the queue, and
// the check honors that ordering. The trigger is decoded as YAML rather than
// searched as text, because the explanatory comment in a workflow can name
// the forbidden pattern.
func assertSkipsTheMergeQueue(t *testing.T, file, lane string) {
	t.Helper()
	_, _, root := testTable(t)
	doc, _ := parseWorkflow(t, filepath.Join(root, workflowDir, file))

	// parseWorkflow handles the decoder's boolean-key rules for the "on"
	// mapping, but the event list ("on: [push, schedule]") and the single
	// event ("on: push") shapes need the raw value.
	var onVal any
	for _, key := range []any{"on", true} {
		if v, ok := doc[fmt.Sprint(key)]; ok {
			onVal = v
		}
	}
	unfiltered := func(why string) {
		t.Errorf("%s: %s, so push events run on every branch, including "+
			"the queue's. The %s is deliberately excluded from the merge "+
			"queue (see .github/AGENTS.md).", file, why, lane)
	}
	var patterns []string // on.push.branches entries, if the push event is filtered
	switch on := onVal.(type) {
	case nil:
		return // no event triggers: nothing runs on merge-queue branches
	case string:
		if on == "push" {
			unfiltered(`on: push carries no branch filter`)
		}
		return
	case []any:
		if slices.ContainsFunc(on, func(v any) bool {
			s, _ := v.(string)
			return s == "push"
		}) {
			unfiltered(`the push event in the "on" list carries no branch filter`)
		}
		return
	case map[string]any:
		pushRaw, has := on["push"]
		if !has {
			return // no push trigger: nothing runs on merge-queue pushes
		}
		push, ok := pushRaw.(map[string]any)
		if !ok {
			unfiltered("on.push is a bare event, not a mapping with a branches filter")
			return
		}
		raw, has := push["branches"]
		if !has || raw == nil {
			// A branchless push event still never runs on a queue branch when
			// branches-ignore excludes the whole queue namespace, or - only
			// without a branches-ignore - when its tags filter keeps it to tag
			// pushes (GitHub: tags or tags-ignore alone suppresses branch pushes;
			// with branches-ignore also defined, branch pushes follow the
			// branches-ignore list instead).
			if ignored := push["branches-ignore"]; ignored != nil {
				for _, pat := range patternList(ignored) {
					wide, err := queueWideBranchFilter(pat)
					if err != nil {
						t.Errorf("%s: on.push.branches-ignore %q: %v", file, pat, err)
						continue
					}
					if wide {
						return
					}
				}
				t.Errorf("%s: on.push.branches-ignore has no queue-wide pattern "+
					"(one of the shape mq-working-branch-** or shorter, such as mq-**; "+
					"a single '*' cannot cross '/'). Branch pushes the list does not "+
					"ignore run the %s on a merge-queue branch. The lane is "+
					"deliberately excluded from the merge queue (see .github/AGENTS.md).", file, lane)
				return
			}
			if push["tags"] != nil || push["tags-ignore"] != nil {
				return // tag-only: branch pushes never trigger this workflow
			}
			unfiltered("on.push has no branches filter")
			return
		}
		patterns = patternList(raw)
	default:
		t.Errorf("%s: the on key decoded to %T, want a mapping or a list", file, onVal)
		return
	}
	if offender, err := branchListRunsQueueBranch(patterns); err != nil {
		t.Errorf("%s: %v", file, err)
	} else if offender != "" {
		t.Errorf("%s: on.push.branches %q would run the %s on a "+
			"merge-queue branch that no later \"!\" entry excludes. The lane is "+
			"deliberately excluded from the merge queue (see .github/AGENTS.md).",
			file, offender, lane)
	}
}

// branchFilterToken is one element of a parsed GitHub branch-filter pattern.
// Per GitHub's filter-pattern rules: "*" matches zero or more characters but
// stops at "/", "**" matches anything, and "?" makes the preceding character
// optional (it matches zero or one of it).
type branchFilterToken struct {
	lit   byte // literal character; 0 for wildcards
	star  bool // "*"
	dstar bool // "**"
	opt   bool // a trailing "?" made this literal optional
}

// parseBranchFilter compiles a branch-filter pattern. Syntax the matchers do
// not support ("!", "+", "[", "\\", a "?" with nothing to modify) is an error,
// so callers fail rather than guess.
func parseBranchFilter(pat string) ([]branchFilterToken, error) {
	if pat == "" {
		return nil, errors.New("empty pattern")
	}
	for _, bad := range []string{"!", "+", "[", "\\"} {
		if strings.Contains(pat, bad) {
			return nil, fmt.Errorf("pattern %q uses unsupported syntax %q", pat, bad)
		}
	}
	var toks []branchFilterToken
	for i := 0; i < len(pat); i++ {
		switch c := pat[i]; c {
		case '*':
			if i+1 < len(pat) && pat[i+1] == '*' {
				toks = append(toks, branchFilterToken{dstar: true})
				i++
			} else {
				toks = append(toks, branchFilterToken{star: true})
			}
		case '?':
			last := len(toks) - 1
			if last < 0 || toks[last].lit == 0 || toks[last].opt {
				return nil, fmt.Errorf("pattern %q: '?' must follow a plain literal character", pat)
			}
			toks[last].opt = true
		default:
			toks = append(toks, branchFilterToken{lit: c})
		}
	}
	return toks, nil
}

// branchPattern is one parsed on.push.branches entry. A leading "!" marks a
// negative pattern: GitHub evaluates the entries in order, a matching
// negative pattern after a positive match excludes the branch, and a
// matching positive pattern after a negative match re-includes the branch.
type branchPattern struct {
	negative bool
	toks     []branchFilterToken
}

// parseBranchPattern parses one branches entry, with the leading "!" of a
// negative entry stripped. A "!" anywhere else stays unsupported syntax, and
// so does a "!" in the -ignore lists: GitHub documents negation for branches
// and paths only.
func parseBranchPattern(pat string) (branchPattern, error) {
	p := branchPattern{}
	if strings.HasPrefix(pat, "!") {
		p.negative = true
		pat = pat[1:]
	}
	toks, err := parseBranchFilter(pat)
	if err != nil {
		return branchPattern{}, err
	}
	p.toks = toks
	return p, nil
}

// matchesBranchFilter reports whether one pattern matches one branch name.
func matchesBranchFilter(pat, branch string) (bool, error) {
	toks, err := parseBranchFilter(pat)
	if err != nil {
		return false, err
	}
	var re strings.Builder
	re.WriteString("^")
	for _, t := range toks {
		switch {
		case t.dstar:
			re.WriteString(".*")
		case t.star:
			re.WriteString("[^/]*")
		default:
			q := regexp.QuoteMeta(string(t.lit))
			if t.opt {
				re.WriteString("(?:" + q + ")?")
			} else {
				re.WriteString(q)
			}
		}
	}
	re.WriteString("$")
	return regexp.MustCompile(re.String()).MatchString(branch), nil
}

func TestMatchesBranchFilter(t *testing.T) {
	for _, tt := range []struct {
		pattern, branch string
		want            bool
	}{
		{"release-v*", "mq-working-branch-main-1a2b3c4d", false},
		{"release-v*", "release-v1.72", true},
		{"mq-working-branch-**", "mq-working-branch-main-1a2b3c4d", true},
		{"mq-*", "mq-working-branch-main-1a2b3c4d", true},
		{"**", "mq-working-branch-main-1a2b3c4d", true},
		// A queue branch has no "/", so a bare "*" matches it; a slash stops "*".
		{"*", "mq-working-branch-main-1a2b3c4d", true},
		{"*", "topic/branch", false},
		{"mq-working-branch-*", "mq-working-branch/main", false},
		// "?" matches zero or one of the preceding character.
		{"colou?r", "color", true},
		{"colou?r", "colour", true},
		{"colou?r", "colouur", false},
		{"mq-working-branch-main-**d?", "mq-working-branch-main-1a2b3c4d", true},
		{"mq-working-branch-main-**d?", "mq-working-branch-main-1a2b3c4", true},
	} {
		got, err := matchesBranchFilter(tt.pattern, tt.branch)
		if err != nil {
			t.Errorf("matchesBranchFilter(%q, %q) unexpected error: %v", tt.pattern, tt.branch, err)
			continue
		}
		if got != tt.want {
			t.Errorf("matchesBranchFilter(%q, %q) = %v, want %v", tt.pattern, tt.branch, got, tt.want)
		}
	}
	for _, pat := range []string{"!mq-*", "mq-+", "mq-[w]*", `mq-\*`, "*?", "a??", "?"} {
		if _, err := matchesBranchFilter(pat, "main"); err == nil {
			t.Errorf("matchesBranchFilter(%q, ...) succeeded, want an error for unsupported syntax", pat)
		}
	}
}

// matchesAnyQueueBranch reports whether a pattern can match any branch the
// merge queue builds on, not just one sample: the queue names them
// mq-working-branch-<target>-<hash>, where <target> is the merged-into
// branch (any character a git ref name allows — including "/", so a
// target such as release/1.x is covered — of any length; modeled
// permissively so a pattern that pins an unlikely target still counts as a
// queue match) and <hash> is a hexadecimal string. Queue branches contain no
// "/", so "*" and "**" agree on them; what separates patterns is where
// their literals can land.
func matchesAnyQueueBranch(pat string) (bool, error) {
	toks, err := parseBranchFilter(pat)
	if err != nil {
		return false, err
	}
	// Forward reachability over (token index, queue position) states, each
	// step consuming zero or one character. Iterating instead of recursing
	// keeps the inTarget→inTarget and inHash→inHash loops from exhausting
	// the stack.
	seen := map[[2]int]bool{{0, 0}: true}
	frontier := [][2]int{{0, 0}}
	for len(frontier) > 0 {
		st := frontier[0]
		frontier = frontier[1:]
		j, s := st[0], st[1]
		if j == len(toks) {
			// The branch may end only once a hash character is consumed.
			if s == inHash {
				return true, nil
			}
			continue
		}
		push := func(nj, ns int) {
			if !seen[[2]int{nj, ns}] {
				seen[[2]int{nj, ns}] = true
				frontier = append(frontier, [2]int{nj, ns})
			}
		}
		t := toks[j]
		switch {
		case t.star || t.dstar:
			// A wildcard may match zero characters, one and stop, or one
			// and keep consuming.
			push(j+1, s)
			for _, ns := range queueStep(s, 0, true) {
				push(j+1, ns)
				push(j, ns)
			}
		case t.opt:
			push(j+1, s) // the optional literal matches nothing
			for _, ns := range queueStep(s, t.lit, false) {
				push(j+1, ns)
			}
		default:
			for _, ns := range queueStep(s, t.lit, false) {
				push(j+1, ns)
			}
		}
	}
	return false, nil
}

// Positions of the symbolic queue branch mq-working-branch-<target>-<hash>:
// each character of the fixed prefix, then the first target character
// (targets are never empty), the remaining target characters, and the hash
// characters (hexadecimal, never empty). The target and the hash have no
// length bound — a real ref may use any of the 255 bytes GitHub allows — so
// the matcher walks these positions instead of enumerating lengths. The
// branch ends once inHash is reached: the "-" separator is behind us by then
// and at least one hash character is consumed.
const queuePrefix = "mq-working-branch-"

const (
	firstTarget = iota + len(queuePrefix) // 18: first <target> character
	inTarget                              // a further <target> character, or the "-" separator
	firstHash                             // first <hash> character
	inHash                                // a further <hash> character; the branch may end here
)

// queueStep returns the positions reachable by consuming one character at
// position s: the literal lit when wild is false, or any character a wildcard
// can match when wild is true (both "*" and "**" match every character of a
// queue branch that a valid ref name can hold: the witness string chooses
// where to place a "/", so "*" never needs to cross one).
func queueStep(s int, lit byte, wild bool) []int {
	switch {
	case s < len(queuePrefix):
		if wild || lit == queuePrefix[s] {
			return []int{s + 1}
		}
	case s == firstTarget:
		// A ref name cannot start with "/".
		if wild || (isRefNameChar(lit) && lit != '/') {
			return []int{inTarget}
		}
	case s == inTarget:
		// The target itself may contain "-" and "/", so one of those is
		// either a target character or (for "-") the separator before <hash>.
		var next []int
		if wild || isRefNameChar(lit) {
			next = append(next, inTarget)
		}
		if wild || lit == '-' {
			next = append(next, firstHash)
		}
		return next
	case s == firstHash, s == inHash:
		if wild || isHexDigit(lit) {
			return []int{inHash}
		}
	}
	return nil
}

func isHexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f'
}

// isRefNameChar reports whether c may appear in a git ref name: git rejects
// ASCII control characters, space, and "~", "^", ":", "?", "*", "[", "\".
// Positional rules (no leading or trailing "/", no "//", no "..", ...) are
// deliberately not modeled: the matcher stays permissive, which can only fire
// the guard on a pattern no real queue branch satisfies, never miss one.
func isRefNameChar(c byte) bool {
	return c > 0x20 && c != '~' && c != '^' && c != ':' && c != '?' &&
		c != '*' && c != '[' && c != '\\'
}

// patternList decodes a branches, branches-ignore, or tags filter entry: a
// single pattern or a list of them.
func patternList(v any) []string {
	switch v := v.(type) {
	case string:
		return []string{v}
	case []any:
		pats := make([]string, 0, len(v))
		for _, p := range v {
			s, _ := p.(string)
			pats = append(pats, s)
		}
		return pats
	default:
		return nil
	}
}

// queueWideBranchFilter reports whether a branches-ignore pattern excludes
// every merge-queue branch, so a branchless push filtered only by
// branches-ignore still keeps the queue out. Only the shape
// <a prefix of mq-working-branch->** qualifies: a "**" matches any
// continuation of the prefix, while anything else (a single "*", which
// cannot cross "/"; trailing literals; a prefix of its own) can leave a queue
// branch unignored. Shapes the helper cannot prove wide fail the guard
// rather than guess.
func queueWideBranchFilter(pat string) (bool, error) {
	toks, err := parseBranchFilter(pat)
	if err != nil {
		return false, err
	}
	k := 0
	for k < len(toks) && k < len(queuePrefix) &&
		toks[k].lit == queuePrefix[k] && !toks[k].opt && !toks[k].star && !toks[k].dstar {
		k++
	}
	return k < len(toks) && toks[k].dstar && !toks[k].opt && k+1 == len(toks), nil
}

func TestQueueWideBranchFilter(t *testing.T) {
	for _, tt := range []struct {
		pattern string
		want    bool
	}{
		{"**", true},
		{"mq-**", true},
		{"mq-working-**", true},
		{"mq-working-branch-**", true},
		{"mq-working-branch-*", false}, // a single "*" cannot cross "/"
		{"mq-working-branch-main-**", false},
		{"release-v**", false},
		{"mq-working-branch-**-x", false},
	} {
		got, err := queueWideBranchFilter(tt.pattern)
		if err != nil {
			t.Errorf("queueWideBranchFilter(%q) unexpected error: %v", tt.pattern, err)
			continue
		}
		if got != tt.want {
			t.Errorf("queueWideBranchFilter(%q) = %v, want %v", tt.pattern, got, tt.want)
		}
	}
}

func TestMatchesAnyQueueBranch(t *testing.T) {
	for _, tt := range []struct {
		pattern string
		want    bool
	}{
		// Patterns are anchored, so anything not naming the queue prefix
		// matches no queue branch.
		{"release-v*", false},
		{"main-*", false},
		{"**", true},
		{"*", true}, // queue branches contain no "/"
		{"mq-*", true},
		{"mq-working-branch-**", true},
		{"mq-working-branch-main-*", true},
		// A single sample branch cannot stand in for the namespace: some hash
		// ends in "e" or "cd", and GitHub's "?" keeps the last "d" optional.
		{"mq-working-branch-main-*e", true},
		{"mq-working-branch-main-*cd", true},
		{"mq-working-branch-main-**d?", true},
		{"mq-working-branch-release-v*-**", true},
		// Targets may contain "/" (a target such as release/1.x names the
		// branch mq-working-branch-release/1.x-<hash>); "*" cannot cross it,
		// "**" can, and a target never starts or ends with a hash.
		{"mq-working-branch-release/**-*", true},
		{"mq-working-branch-release/1.x-*", true},
		{"mq-working-branch-release/1.x", false},
		{"mq-working-branch-/x-*", false},    // a ref name cannot start with "/"
		{"mq-working-branch-main~-*", false}, // "~" is invalid in ref names
		// Neither the target nor the hash has a length bound.
		{"mq-working-branch-" + strings.Repeat("a", 40) + "-*", true},
		{"mq-working-branch-main-" + strings.Repeat("0", 45), true},
		{"mq-working-branch-" + strings.Repeat("b", 60), false}, // never reaches "-<hash>"
		// The queue always appends "-<hash>", so the bare target never matches.
		{"mq-working-branch-main", false},
	} {
		got, err := matchesAnyQueueBranch(tt.pattern)
		if err != nil {
			t.Errorf("matchesAnyQueueBranch(%q) unexpected error: %v", tt.pattern, err)
			continue
		}
		if got != tt.want {
			t.Errorf("matchesAnyQueueBranch(%q) = %v, want %v", tt.pattern, got, tt.want)
		}
	}
}

// branchListRunsQueueBranch evaluates an ordered on.push.branches list the
// way GitHub does: the last matching entry decides whether a branch runs, so
// a negative entry excludes only the branches that no later positive entry
// re-includes. A merge-queue branch runs the workflow when some positive entry
// matches the branch and every negative entry after that entry fails to
// match it. The function returns that entry, or "" when the list keeps every
// queue branch out.
func branchListRunsQueueBranch(pats []string) (string, error) {
	parsed := make([]branchPattern, len(pats))
	for i, pat := range pats {
		p, err := parseBranchPattern(pat)
		if err != nil {
			return "", fmt.Errorf("on.push.branches %q: %w", pat, err)
		}
		parsed[i] = p
	}
	for i, p := range parsed {
		if p.negative {
			continue
		}
		var negs []branchPattern
		for _, later := range parsed[i+1:] {
			if later.negative {
				negs = append(negs, later)
			}
		}
		var runs bool
		var err error
		if len(negs) == 0 {
			runs, err = matchesAnyQueueBranch(pats[i])
		} else {
			runs, err = queueBranchSurvivesNegatives(p, negs)
		}
		if err != nil {
			return "", err
		}
		if runs {
			return pats[i], nil
		}
	}
	return "", nil
}

// queueBranchSurvivesNegatives reports whether some merge-queue branch
// matches the positive pattern while no negative pattern in negs matches
// the branch. Per GitHub's ordered rules, only such a branch runs the
// workflow. The search builds the witness one character at a time over the
// symbolic queue branch, tracking the token states of every pattern at
// once: the positive pattern must consume its last token exactly when the
// branch ends in its hash, and every negative pattern must fail to.
//
// The token states of a pattern form a bitmask: bit k holds when token k can
// still match the witness consumed so far, and bit len(toks) holds when the
// pattern already matched the witness. Negative patterns match permissively
// here exactly as GitHub does: a single "*" cannot cross "/", so a "!"
// entry over-excludes nothing.
func queueBranchSurvivesNegatives(positive branchPattern, negs []branchPattern) (bool, error) {
	all := append([]branchPattern{positive}, negs...)
	for _, p := range all {
		if len(p.toks) > 63 {
			return false, fmt.Errorf("on.push.branches entry with %d tokens: too many to model", len(p.toks))
		}
	}
	lits := map[byte]bool{}
	for _, p := range all {
		for _, t := range p.toks {
			if t.lit != 0 {
				lits[t.lit] = true
			}
		}
	}
	generic, err := genericRefNameChar(lits)
	if err != nil {
		return false, err
	}
	accept := make([]uint64, len(all))
	for i, p := range all {
		accept[i] = 1 << len(p.toks)
	}
	start := make([]uint64, len(all))
	for i, p := range all {
		start[i] = closeStates(p.toks, 1)
	}
	type witness struct {
		s     int
		masks []uint64
	}
	seen := map[string]bool{fmt.Sprintf("%d/%v", 0, start): true}
	frontier := []witness{{0, start}}
	for len(frontier) > 0 {
		w := frontier[0]
		frontier = frontier[1:]
		// The witness ends here when the positive pattern matched and every
		// negative pattern did not.
		if w.s == inHash && w.masks[0]&accept[0] != 0 {
			excluded := false
			for i := 1; i < len(all); i++ {
				if w.masks[i]&accept[i] != 0 {
					excluded = true
					break
				}
			}
			if !excluded {
				return true, nil
			}
		}
		for _, c := range queueEdgeChars(w.s, lits, generic) {
			next := queueNext(w.s, c)
			if len(next) == 0 {
				continue // a merge-queue branch holds no such character here
			}
			masks := make([]uint64, len(all))
			for i, p := range all {
				masks[i] = advanceStates(p.toks, w.masks[i], c)
			}
			if masks[0] == 0 {
				continue // the witness stopped matching the positive pattern
			}
			for _, s := range next {
				key := fmt.Sprintf("%d/%v", s, masks)
				if !seen[key] {
					seen[key] = true
					frontier = append(frontier, witness{s, masks})
				}
			}
		}
	}
	return false, nil
}

// closeStates adds the token states a pattern reaches without consuming a
// character: a wildcard can also match nothing, and a trailing "?" keeps its
// literal optional.
func closeStates(toks []branchFilterToken, states uint64) uint64 {
	for changed := true; changed; {
		changed = false
		for k := range toks {
			t := toks[k]
			if states&(1<<k) != 0 && (t.star || t.dstar || t.opt) && states&(1<<(k+1)) == 0 {
				states |= 1 << (k + 1)
				changed = true
			}
		}
	}
	return states
}

// advanceStates returns the token states reachable after the witness
// consumes character c. A literal consumes c when both are equal, a single
// "*" keeps its state when c is not "/", and a "**" keeps its state on every
// character.
func advanceStates(toks []branchFilterToken, states uint64, c byte) uint64 {
	var next uint64
	for k := range toks {
		if states&(1<<k) == 0 {
			continue
		}
		t := toks[k]
		switch {
		case t.star:
			if c != '/' {
				next |= 1 << k
			}
		case t.dstar:
			next |= 1 << k
		case t.lit == c:
			next |= 1 << (k + 1)
		}
	}
	return closeStates(toks, next)
}

// queueNext returns the positions a merge-queue branch reaches by holding
// character c at position s: one fixed prefix character, a character a ref
// name allows for the target, the "-" separator, or one hexadecimal
// character for the hash.
func queueNext(s int, c byte) []int {
	switch {
	case s < len(queuePrefix):
		if c == queuePrefix[s] {
			return []int{s + 1}
		}
	case s == firstTarget:
		if isRefNameChar(c) && c != '/' {
			return []int{inTarget}
		}
	case s == inTarget:
		var next []int
		if isRefNameChar(c) {
			next = append(next, inTarget)
		}
		if c == '-' {
			next = append(next, firstHash)
		}
		return next
	default: // firstHash and inHash hold hexadecimal hash characters
		if isHexDigit(c) {
			return []int{inHash}
		}
	}
	return nil
}

// queueEdgeChars returns the characters the witness search may place at
// position s. Every prefix position holds one fixed character and the hash
// positions hold hexadecimal characters; a target position holds any
// character a ref name allows. Characters that no pattern distinguishes
// behave the same, so the literals of the patterns plus one representative
// per remaining class suffice: "-", the character that separates the target
// from the hash or continues the target, "/", the one character a single
// "*" cannot cross, and one character no pattern pins.
func queueEdgeChars(s int, lits map[byte]bool, generic byte) []byte {
	switch {
	case s < len(queuePrefix):
		return []byte{queuePrefix[s]}
	case s == firstHash, s == inHash:
		return []byte("0123456789abcdef")
	}
	cs := make([]byte, 0, len(lits)+3)
	for c := range lits {
		cs = append(cs, c)
	}
	slices.Sort(cs)
	return append(cs, '-', '/', generic)
}

// genericRefNameChar returns a character that no pattern pins. Characters
// that equal no literal of any pattern behave the same for every pattern
// and for the queue branch itself, so one representative covers them all.
func genericRefNameChar(lits map[byte]bool) (byte, error) {
	for c := byte('g'); c <= '~'; c++ {
		if !lits[c] && c != '-' && c != '/' && isRefNameChar(c) {
			return c, nil
		}
	}
	return 0, errors.New("no unpinned ref-name character is left to witness with")
}

func TestBranchListRunsQueueBranch(t *testing.T) {
	for _, tt := range []struct {
		patterns []string
		want     string // the entry that runs the lane on a queue branch, "" when none does
		wantErr  bool
	}{
		// A list of positive entries alone: the entry that can match a queue
		// branch runs the lane on it.
		{patterns: []string{"release-v*"}},
		{patterns: []string{"mq-working-branch-**"}, want: "mq-working-branch-**"},
		{patterns: []string{"mq-*"}, want: "mq-*"}, // a target without "/" lets a single "*" match
		// An ordered "!mq-working-branch-**" entry keeps every queue branch out;
		// a "!mq-*" entry does not, because a single "*" cannot cross the "/" of
		// a target such as release/1.x.
		{patterns: []string{"**", "!mq-working-branch-**"}},
		{patterns: []string{"**", "!mq-*"}, want: "**"},
		{patterns: []string{"**", "!**"}},
		// The entries evaluate in order: a negative entry excludes only the
		// branches of earlier positive entries, and a later positive entry
		// re-includes.
		{patterns: []string{"!mq-**", "**"}, want: "**"},
		{patterns: []string{"**", "!mq-working-branch-**", "mq-**"}, want: "mq-**"},
		{patterns: []string{"mq-working-branch-main-**", "!mq-working-branch-main-**"}},
		// A hash that does not end in "e" escapes the negative entry.
		{patterns: []string{"mq-working-branch-main-*", "!mq-working-branch-main-*e"}, want: "mq-working-branch-main-*"},
		// The negative entries together cover the main and release targets
		// only; every other target survives.
		{patterns: []string{"**", "!mq-working-branch-main-**", "!mq-working-branch-release-**"}, want: "**"},
		{patterns: []string{"**", "!mq-working-branch-release/1.x-**"}, want: "**"},
		// A trailing "?" keeps its literal optional, so "mq-**d?" still matches
		// every queue branch: with "d" absent, "**" swallows the rest.
		{patterns: []string{"**", "!mq-**d?"}},
		// No positive entry: no branch runs at all (GitHub requires a positive
		// entry before a negative one).
		{patterns: []string{"!**", "!mq-**"}},
		// Unsupported syntax fails the check rather than guess: "!" only at
		// the front, and the rest of the syntax rules still hold.
		{patterns: []string{"**", "!mq-["}, wantErr: true},
		{patterns: []string{"**", "mq!x"}, wantErr: true},
		{patterns: []string{"!"}, wantErr: true},
		// More tokens than the witness search tracks.
		{patterns: []string{"**", "!" + strings.Repeat("a", 64)}, wantErr: true},
	} {
		got, err := branchListRunsQueueBranch(tt.patterns)
		if tt.wantErr {
			if err == nil {
				t.Errorf("branchListRunsQueueBranch(%q) succeeded, want an error for unsupported syntax", tt.patterns)
			}
			continue
		}
		if err != nil {
			t.Errorf("branchListRunsQueueBranch(%q) unexpected error: %v", tt.patterns, err)
			continue
		}
		if got != tt.want {
			t.Errorf("branchListRunsQueueBranch(%q) = %q, want %q", tt.patterns, got, tt.want)
		}
	}
}

// TestToolsCacheVersionKeyComesFromRepoAction pins the wiring a past
// regression showed: the tools cache keys on setup-go's go-version-key
// output, which only the repository's setup-go action provides. A
// tools-cache caller that reads it from the upstream actions/setup-go
// keys every restore on an empty version.
func TestToolsCacheVersionKeyComesFromRepoAction(t *testing.T) {
	root, _ := workflowPaths(t)
	files, err := filepath.Glob(filepath.Join(root, workflowDir, "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	refRe := regexp.MustCompile(`steps\.([A-Za-z0-9_-]+)\.outputs\.go-version-key`)
	for _, file := range files {
		doc, _ := parseWorkflow(t, file)
		jobs, _ := doc["jobs"].(map[string]any)
		for jobName, jobAny := range jobs {
			job, _ := jobAny.(map[string]any)
			steps, _ := job["steps"].([]any)
			usesByID := map[string]string{}
			for _, s := range steps {
				step, _ := s.(map[string]any)
				id, _ := step["id"].(string)
				uses, _ := step["uses"].(string)
				if id != "" {
					usesByID[id] = uses
				}
			}
			for _, s := range steps {
				step, _ := s.(map[string]any)
				uses, _ := step["uses"].(string)
				if !strings.Contains(uses, "actions/tools-cache") {
					continue
				}
				with, _ := step["with"].(map[string]any)
				version, _ := with["go-version-key"].(string)
				m := refRe.FindStringSubmatch(version)
				if m == nil {
					t.Errorf("%s job %s: tools-cache go-version-key = %q, want steps.<id>.outputs.go-version-key",
						filepath.Base(file), jobName, version)
					continue
				}
				source, ok := usesByID[m[1]]
				if !ok {
					t.Errorf("%s job %s: tools-cache reads go-version-key from missing step %q",
						filepath.Base(file), jobName, m[1])
					continue
				}
				if source != "./.github/actions/setup-go" && source != "./dd-trace-go/.github/actions/setup-go" {
					t.Errorf("%s job %s: tools-cache reads go-version-key from %q, want the repository's setup-go action",
						filepath.Base(file), jobName, source)
				}
			}
		}
	}
}

// TestGoFloorPinsMatchGoModDirective checks the deliberate numeric
// floor pins (appsec Docker matrices and the smoke floor probe) against
// the root go.mod go directive. When a Go release moves oldstable, these
// pins and the directive move together on release day; a silent drift
// leaves the floor untested.
func TestGoFloorPinsMatchGoModDirective(t *testing.T) {
	root, _ := workflowPaths(t)
	directiveBytes, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	directive := regexp.MustCompile(`(?m)^go (1\.[0-9]+)`).FindSubmatch(directiveBytes)
	if directive == nil {
		t.Fatal("root go.mod has no go directive")
	}
	floor := string(directive[1])
	pins := map[string]string{
		"appsec.yml":      `(?m)^\s*go-version: \[ "1\.27", "(1\.[0-9]+)" \]$`,
		"smoke-tests.yml": `(?m)^\s*go-version: "(1\.[0-9]+)" # lowest supported version`,
	}
	for name, pinRe := range pins {
		body := readText(t, filepath.Join(root, workflowDir), name)
		re := regexp.MustCompile(pinRe)
		m := re.FindAllStringSubmatch(body, -1)
		if len(m) == 0 {
			t.Errorf("%s has no numeric floor pin matching %s", name, pinRe)
			continue
		}
		for _, match := range m {
			if match[1] != floor {
				t.Errorf("%s floor pin %q does not match the go.mod directive %q", name, match[1], floor)
			}
		}
	}
}

// TestGoRCMatrixOnlyRunsOnNonGatingEvents pins that both instrumentation lanes
// keep upcoming Go release candidates off pull_request, push (release-v*,
// mq-working-branch-**), and schedule runs. A freshly tagged Go RC frequently
// changes compiler and export internals ahead of upstream Orchestrion and OTelc
// support. Keeping RCs off these events avoids blocking merges and avoids
// polluting default-branch test health.
func TestGoRCMatrixOnlyRunsOnNonGatingEvents(t *testing.T) {
	root, _ := workflowPaths(t)

	lanes := []struct {
		name         string
		wantExpr     string
		wantTriggers []string
	}{
		{
			name:         "orchestrion.yml",
			wantExpr:     "${{ github.event_name == 'workflow_dispatch' || inputs.orchestrion-version != '' }}",
			wantTriggers: []string{"workflow_dispatch", "inputs.orchestrion-version != ''"},
		},
		{
			name:         "otelc.yml",
			wantExpr:     "${{ github.event_name == 'workflow_dispatch' }}",
			wantTriggers: []string{"workflow_dispatch"},
		},
	}

	for _, lane := range lanes {
		doc, _ := parseWorkflow(t, filepath.Join(root, workflowDir, lane.name))
		jobs, _ := doc["jobs"].(map[string]any)
		job, _ := jobs["go-versions-matrix"].(map[string]any)
		if job == nil {
			t.Fatalf("%s has no go-versions-matrix job", lane.name)
		}
		steps, _ := job["steps"].([]any)
		var matrixStep map[string]any
		for _, raw := range steps {
			step, _ := raw.(map[string]any)
			if step["id"] == "matrix" {
				matrixStep = step
				break
			}
		}
		if matrixStep == nil {
			t.Fatalf("%s go-versions-matrix has no step with id 'matrix'", lane.name)
		}
		env, _ := matrixStep["env"].(map[string]any)
		gotExpr, _ := env["INCLUDE_RC"].(string)
		if gotExpr != lane.wantExpr {
			t.Errorf("%s matrix step INCLUDE_RC = %q, want %q", lane.name, gotExpr, lane.wantExpr)
		}
		run, _ := matrixStep["run"].(string)
		if !strings.Contains(run, `"-include-rc=${INCLUDE_RC}"`) {
			t.Errorf("%s matrix step run does not pass -include-rc=${INCLUDE_RC}: %q", lane.name, run)
		}
		for _, forbidden := range []string{"pull_request", "push", "schedule", "workflow_call"} {
			if strings.Contains(gotExpr, forbidden) {
				t.Errorf("%s matrix step INCLUDE_RC must not check %q: %q", lane.name, forbidden, gotExpr)
			}
		}
		for _, trigger := range lane.wantTriggers {
			if !strings.Contains(gotExpr, trigger) {
				t.Errorf("%s matrix step INCLUDE_RC must enable RCs on %q: %q", lane.name, trigger, gotExpr)
			}
		}
	}
}

func TestStaticChecksMakeOverrideTargetsExist(t *testing.T) {
	root, _ := workflowPaths(t)
	makefileRaw, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	targetRe := regexp.MustCompile(`(?m)^([A-Za-z0-9_./-]+):`)
	targets := make(map[string]bool)
	for _, m := range targetRe.FindAllStringSubmatch(string(makefileRaw), -1) {
		targets[m[1]] = true
	}

	doc, _ := parseWorkflow(t, filepath.Join(root, workflowDir, "static-checks.yml"))
	jobs, _ := doc["jobs"].(map[string]any)
	makeOldRe := regexp.MustCompile(`make\s+-o\s+([A-Za-z0-9_./-]+)`)
	var found int
	for jobID, rawJob := range jobs {
		job, _ := rawJob.(map[string]any)
		steps, _ := job["steps"].([]any)
		for _, rawStep := range steps {
			step, _ := rawStep.(map[string]any)
			run, _ := step["run"].(string)
			for _, m := range makeOldRe.FindAllStringSubmatch(run, -1) {
				found++
				if !targets[m[1]] {
					t.Errorf("static-checks.yml job %s references make -o %s, which does not exist in Makefile", jobID, m[1])
				}
			}
		}
	}
	if found == 0 {
		t.Fatal("static-checks.yml has no make -o targets to verify")
	}
}

// TestCoverageJobsPrewarmCovdata checks that every CI workflow job and CI
// test script that runs go test with -coverprofile warms the cached covdata
// binary before the first coverage test runs (golang/go#78204). Remove the
// warm-ups and this test once every supported CI Go release includes upstream
// commit 4bbe2752.
func TestCoverageJobsPrewarmCovdata(t *testing.T) {
	root, paths := workflowPaths(t)
	covdataRe := regexp.MustCompile(`(?:\bgo|"\$GO_CMD"|\$GO_CMD)\s+tool\s+-n\s+covdata\b`)
	coverTestRe := regexp.MustCompile(`-coverprofile=`)
	stripComments := func(s string) string {
		var b strings.Builder
		for line := range strings.SplitSeq(s, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			b.WriteString(line)
			b.WriteByte('\n')
		}
		return b.String()
	}

	var checkedJobs int
	for _, p := range paths {
		doc, _ := parseWorkflow(t, filepath.Join(root, workflowDir, p))
		jobs, _ := doc["jobs"].(map[string]any)
		for jobID, rawJob := range jobs {
			job, _ := rawJob.(map[string]any)
			steps, _ := job["steps"].([]any)
			warmIdx := -1
			coverIdx := -1
			for i, rawStep := range steps {
				step, _ := rawStep.(map[string]any)
				run, _ := step["run"].(string)
				if run == "" {
					continue
				}
				code := stripComments(run)
				wLoc := covdataRe.FindStringIndex(code)
				cLoc := coverTestRe.FindStringIndex(code)
				if wLoc != nil && warmIdx == -1 {
					warmIdx = i
				}
				if cLoc != nil && coverIdx == -1 {
					coverIdx = i
					if warmIdx == i && wLoc[0] > cLoc[0] {
						t.Errorf("%s job %s: go tool -n covdata must run before -coverprofile", filepath.Base(p), jobID)
					}
				}
			}
			if coverIdx == -1 {
				continue
			}
			checkedJobs++
			if warmIdx == -1 || warmIdx > coverIdx {
				t.Errorf("%s job %s runs tests with -coverprofile without warming covdata first", filepath.Base(p), jobID)
			}
		}
	}
	if checkedJobs == 0 {
		t.Fatal("found no workflow jobs running -coverprofile")
	}

	// Verify appsec.yml golang-linux-container warms both CGO settings inside the container,
	// and macos warms every CGO_ENABLED x GOEXPERIMENT combination.
	appsecDoc, _ := parseWorkflow(t, filepath.Join(root, workflowDir, "appsec.yml"))
	appsecJobs, _ := appsecDoc["jobs"].(map[string]any)
	linuxJob, _ := appsecJobs["golang-linux-container"].(map[string]any)
	linuxSteps, _ := linuxJob["steps"].([]any)
	var warmedCGO0, warmedCGO1 bool
	for _, rawStep := range linuxSteps {
		step, _ := rawStep.(map[string]any)
		run, _ := step["run"].(string)
		code := stripComments(run)
		if strings.Contains(code, "-e CGO_ENABLED=0 test.runner go tool -n covdata") {
			warmedCGO0 = true
		}
		if strings.Contains(code, "-e CGO_ENABLED=1 test.runner go tool -n covdata") {
			warmedCGO1 = true
		}
	}
	if !warmedCGO0 || !warmedCGO1 {
		t.Errorf("appsec.yml golang-linux-container must warm covdata inside test.runner for CGO_ENABLED=0 (%v) and CGO_ENABLED=1 (%v)", warmedCGO0, warmedCGO1)
	}

	macosJob, _ := appsecJobs["macos"].(map[string]any)
	macosSteps, _ := macosJob["steps"].([]any)
	var warmedMacosMatrix bool
	for _, rawStep := range macosSteps {
		step, _ := rawStep.(map[string]any)
		run, _ := step["run"].(string)
		code := stripComments(run)
		wLoc := covdataRe.FindStringIndex(code)
		cLoc := coverTestRe.FindStringIndex(code)
		if wLoc != nil && cLoc != nil && wLoc[0] < cLoc[0] {
			prefix := code[:cLoc[0]]
			if strings.Contains(prefix, `for cgo in "0" "1"`) &&
				strings.Contains(prefix, `for goexp in "${goexperiments[@]}"`) &&
				strings.Contains(prefix, "GOEXPERIMENT=") {
				warmedMacosMatrix = true
			}
		}
	}
	if !warmedMacosMatrix {
		t.Error("appsec.yml macos must warm covdata across both cgo and goexperiments before running tests")
	}

	// Verify CI test scripts warm covdata before -coverprofile.
	for _, rel := range []string{"scripts/ci_test_core.sh", "scripts/ci_test_contrib.sh"} {
		raw, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		code := stripComments(string(raw))
		wLoc := covdataRe.FindStringIndex(code)
		cLoc := coverTestRe.FindStringIndex(code)
		if cLoc == nil {
			t.Fatalf("%s has no -coverprofile invocation", rel)
		}
		if wLoc == nil || wLoc[0] > cLoc[0] {
			t.Errorf("%s must warm covdata with go tool -n covdata before -coverprofile", rel)
		}
	}
}
