// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package main

import (
	"bytes"
	"encoding/json"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const modRoot = "github.com/DataDog/dd-trace-go/v2"

const (
	rueidisPkg = "github.com/DataDog/dd-trace-go/contrib/redis/rueidis/v2"
	goredisPkg = "github.com/DataDog/dd-trace-go/contrib/go-redis/redis/v2"
)

// fakeBenchGraph returns a small graph. BenchmarkUnregistered is declared but
// not registered. Only openfeature tests import internal/testonly.
func fakeBenchGraph() *benchGraph {
	g := &benchGraph{
		PkgDirs: map[string]string{
			".":                      modRoot,
			"ddtrace/tracer":         modRoot + "/ddtrace/tracer",
			"openfeature":            modRoot + "/openfeature",
			"internal/log":           modRoot + "/internal/log",
			"internal/testonly":      modRoot + "/internal/testonly",
			"internal/unrelated":     modRoot + "/internal/unrelated",
			"contrib/redis/rueidis":  rueidisPkg,
			"contrib/go-redis/redis": goredisPkg,
			"scripts/ciselect":       modRoot + "/scripts/ciselect",
		},
		Embedded: map[string]string{
			"openfeature/testdata/flags.json": modRoot + "/openfeature",
			"internal/log/banner.md":          modRoot + "/internal/log",
		},
		Declared: map[string][]benchmarkID{},
		Deps: map[string]map[string]bool{
			modRoot + "/ddtrace/tracer": {modRoot + "/internal/log": true},
			modRoot + "/openfeature":    {modRoot + "/ddtrace/tracer": true, modRoot + "/internal/log": true, modRoot + "/internal/testonly": true},
			rueidisPkg:                  {modRoot + "/ddtrace/tracer": true, modRoot + "/internal/log": true},
			goredisPkg:                  {modRoot + "/ddtrace/tracer": true, modRoot + "/internal/log": true},
		},
	}
	declare := func(dir, fn string) {
		g.Declared[fn] = append(g.Declared[fn], benchmarkID{Package: g.PkgDirs[dir], Dir: dir, Function: fn})
	}
	declare("ddtrace/tracer", "BenchmarkStartSpan")
	declare("ddtrace/tracer", "BenchmarkUnregistered")
	declare("openfeature", "BenchmarkEvaluation")
	declare("contrib/redis/rueidis", "BenchmarkStartSpan")
	declare("contrib/go-redis/redis", "BenchmarkStartSpan")

	regs, err := parseRegistrations([]byte(`
microbenchmarks-1:
  variables:
    BENCHMARKS: "ddtrace/tracer.BenchmarkStartSpan|BenchmarkEvaluation"
microbenchmarks-2:
  variables:
    BENCHMARKS: "contrib/redis/rueidis.BenchmarkStartSpan|contrib/go-redis/redis.BenchmarkStartSpan"
`))
	if err != nil {
		panic(err)
	}
	g.Registrations = resolveRegistrations(regs, g.Declared)
	return g
}

func selectedNames(sel *benchSelection) []string {
	out := make([]string, 0, len(sel.Selected))
	for _, s := range sel.Selected {
		out = append(out, s.String())
	}
	return out
}

func changesOf(paths ...string) []fileChange {
	out := make([]fileChange, 0, len(paths))
	for _, p := range paths {
		out = append(out, fileChange{Status: "M", Path: p})
	}
	return out
}

func TestSelectBenchmarks(t *testing.T) {
	const (
		tracer      = "ddtrace/tracer.BenchmarkStartSpan"
		openfeature = "openfeature.BenchmarkEvaluation"
		rueidis     = "contrib/redis/rueidis.BenchmarkStartSpan"
		goredis     = "contrib/go-redis/redis.BenchmarkStartSpan"
	)
	all := []string{goredis, rueidis, tracer, openfeature}
	for _, tc := range []struct {
		name     string
		changes  []fileChange
		wantMode string
		want     []string
	}{
		{
			name:     "documentation only",
			changes:  changesOf("README.md", "ddtrace/tracer/README.md", "ddtrace/tracer/doc.go"),
			wantMode: benchModeNone,
		},
		{
			name:     "documentation and code",
			changes:  changesOf("README.md", "openfeature/provider.go"),
			wantMode: benchModeSelected,
			want:     []string{openfeature},
		},
		{
			name:     "benchmark package",
			changes:  changesOf("contrib/redis/rueidis/rueidis.go"),
			wantMode: benchModeSelected,
			want:     []string{rueidis},
		},
		{
			name:     "tracer package",
			changes:  changesOf("ddtrace/tracer/span.go"),
			wantMode: benchModeSelected,
			want:     all,
		},
		{
			name:     "shared dependency",
			changes:  changesOf("internal/log/log.go"),
			wantMode: benchModeSelected,
			want:     all,
		},
		{
			name:     "code that no registered benchmark depends on",
			changes:  changesOf("internal/unrelated/x.go"),
			wantMode: benchModeSelected,
		},
		{
			name:     "import only in test files",
			changes:  changesOf("internal/testonly/helper.go"),
			wantMode: benchModeSelected,
			want:     []string{openfeature},
		},
		{
			name:     "benchmark test file",
			changes:  changesOf("openfeature/bench_test.go"),
			wantMode: benchModeSelected,
			want:     []string{openfeature},
		},
		{
			name:     "embedded file",
			changes:  changesOf("openfeature/testdata/flags.json"),
			wantMode: benchModeSelected,
			want:     []string{openfeature},
		},
		{
			name:     "doc.go fixture is not documentation",
			changes:  changesOf("internal/unrelated/testdata/doc.go"),
			wantMode: benchModeSelected,
		},
		{
			name:     "embedded Markdown is not documentation",
			changes:  changesOf("internal/log/banner.md"),
			wantMode: benchModeSelected,
			want:     all,
		},
		{
			name:     "Markdown fixture is not documentation",
			changes:  changesOf("internal/unrelated/testdata/golden.md"),
			wantMode: benchModeSelected,
		},
		{
			name:     "rename into a benchmark package",
			changes:  []fileChange{{Status: "R", Old: "internal/unrelated/x.go", Path: "contrib/redis/rueidis/x.go"}},
			wantMode: benchModeSelected,
			want:     []string{rueidis},
		},
		{
			name:     "nested module file",
			changes:  changesOf("contrib/redis/rueidis/go.mod"),
			wantMode: benchModeFull,
			want:     all,
		},
		{
			name:     "workspace file",
			changes:  changesOf("go.work"),
			wantMode: benchModeFull,
			want:     all,
		},
		{
			name:     "benchmark configuration",
			changes:  changesOf(".gitlab/benchmarks/micro/gitlab-ci.yml"),
			wantMode: benchModeFull,
			want:     all,
		},
		{
			name:     "benchmark script",
			changes:  changesOf(".github/workflows/apps/go-retry.sh"),
			wantMode: benchModeFull,
			want:     all,
		},
		{
			name:     "selector code",
			changes:  changesOf("scripts/ciselect/bench.go"),
			wantMode: benchModeFull,
			want:     all,
		},
		{
			name:     "selector test file",
			changes:  changesOf("scripts/ciselect/workflows_test.go"),
			wantMode: benchModeSelected,
		},
		{
			name:     "repository metadata",
			changes:  changesOf("CODEOWNERS", "LICENSE-3rdparty.csv", "NOTICE", ".gitignore", ".claude/settings.json"),
			wantMode: benchModeNone,
		},
		{
			name:     "GitHub workflow files only",
			changes:  changesOf(".github/ci-components.yml", ".github/workflows/otelc.yml"),
			wantMode: benchModeNone,
		},
		{
			name:     "workflow file and documentation",
			changes:  changesOf(".github/workflows/otelc.yml", "README.md"),
			wantMode: benchModeNone,
		},
		{
			name:     "GitLab and root workflow files",
			changes:  changesOf(".gitlab-ci.yml", ".gitlab/one-pipeline.locked.yml", "repository.datadog.yml", ".golangci.yml"),
			wantMode: benchModeNone,
		},
		{
			name:     "workflow file and code",
			changes:  changesOf(".github/workflows/otelc.yml", "openfeature/provider.go"),
			wantMode: benchModeSelected,
			want:     []string{openfeature},
		},
		{
			name:     "Go file in the GitHub directory without a package",
			changes:  changesOf(".github/tools/main.go"),
			wantMode: benchModeFull,
			want:     all,
		},
		{
			name:     "module file in the GitHub directory",
			changes:  changesOf(".github/workflows/apps/go.mod"),
			wantMode: benchModeFull,
			want:     all,
		},
		{
			name:     "unknown path",
			changes:  changesOf("_tools/config.yaml"),
			wantMode: benchModeFull,
			want:     all,
		},
		{
			name:     "file in a directory without a package",
			changes:  changesOf("internal/unrelated/data/input.yaml"),
			wantMode: benchModeFull,
			want:     all,
		},
		{
			name:     "deleted package without a merge-base graph",
			changes:  []fileChange{{Status: "D", Path: "internal/gone/gone.go"}},
			wantMode: benchModeFull,
			want:     all,
		},
		{
			name:     "empty change set",
			wantMode: benchModeFull,
			want:     all,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sel := selectBenchmarks(fakeBenchGraph(), nil, tc.changes)
			if sel.Mode != tc.wantMode {
				t.Errorf("mode = %q, want %q (reasons %v)", sel.Mode, tc.wantMode, sel.Reasons)
			}
			if got := selectedNames(sel); !slices.Equal(got, tc.want) {
				t.Errorf("selected = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSelectBenchmarksReasons(t *testing.T) {
	sel := selectBenchmarks(fakeBenchGraph(), nil, changesOf("ddtrace/tracer/span.go"))
	want := map[string][]string{
		"ddtrace/tracer.BenchmarkStartSpan":         {"changed package"},
		"openfeature.BenchmarkEvaluation":           {"dependency " + modRoot + "/ddtrace/tracer"},
		"contrib/redis/rueidis.BenchmarkStartSpan":  {"dependency " + modRoot + "/ddtrace/tracer"},
		"contrib/go-redis/redis.BenchmarkStartSpan": {"dependency " + modRoot + "/ddtrace/tracer"},
	}
	for _, s := range sel.Selected {
		if !slices.Equal(s.Reasons, want[s.String()]) {
			t.Errorf("%s reasons = %v, want %v", s, s.Reasons, want[s.String()])
		}
	}
	if len(sel.Selected) != len(want) {
		t.Errorf("selected %d benchmarks, want %d", len(sel.Selected), len(want))
	}
}

func TestSelectBenchmarksIncompleteGraph(t *testing.T) {
	g := fakeBenchGraph()
	g.Errors = []string{"contrib/broken: cannot find module"}
	sel := selectBenchmarks(g, nil, changesOf("internal/unrelated/x.go"))
	if sel.Mode != benchModeFull {
		t.Fatalf("mode = %q, want full", sel.Mode)
	}
	if !strings.Contains(sel.Reasons[0], "incomplete") {
		t.Errorf("reasons = %v, want the incomplete graph as the reason", sel.Reasons)
	}
}

func TestSelectBenchmarksUsesTheMergeBaseGraph(t *testing.T) {
	head := fakeBenchGraph()
	base := fakeBenchGraph()

	// The head deletes internal/testonly and its import.
	delete(head.Deps[modRoot+"/openfeature"], modRoot+"/internal/testonly")
	delete(head.PkgDirs, "internal/testonly")

	changes := []fileChange{{Status: "D", Path: "internal/testonly/helper.go"}}
	sel := selectBenchmarks(head, base, changes)
	if sel.Mode != benchModeSelected {
		t.Fatalf("mode = %q, want selected (reasons %v)", sel.Mode, sel.Reasons)
	}
	want := []string{"openfeature.BenchmarkEvaluation"}
	if got := selectedNames(sel); !slices.Equal(got, want) {
		t.Errorf("selected = %v, want %v", got, want)
	}
}

func TestDiffRegistrations(t *testing.T) {
	head := fakeBenchGraph()
	base := fakeBenchGraph()

	moved := benchmarkID{Package: modRoot + "/openfeature/v2", Dir: "openfeature/v2", Function: "BenchmarkEvaluation"}
	head.Registrations[1].Locations = []benchmarkID{moved}
	head.Registrations = append(head.Registrations, registration{
		Entry: "BenchmarkUnregistered", Function: "BenchmarkUnregistered",
		Locations: head.Declared["BenchmarkUnregistered"],
	})

	added, removed, movedList := diffRegistrations(head, base)
	wantAdded := []string{"ddtrace/tracer.BenchmarkUnregistered", "openfeature/v2.BenchmarkEvaluation"}
	gotAdded := make([]string, 0, len(added))
	for _, id := range added {
		gotAdded = append(gotAdded, id.String())
	}
	if !slices.Equal(gotAdded, wantAdded) {
		t.Errorf("added = %v, want %v", gotAdded, wantAdded)
	}
	if len(removed) != 1 || removed[0].String() != "openfeature.BenchmarkEvaluation" {
		t.Errorf("removed = %v, want openfeature.BenchmarkEvaluation", removed)
	}
	if want := []string{"openfeature.BenchmarkEvaluation -> openfeature/v2.BenchmarkEvaluation"}; !slices.Equal(movedList, want) {
		t.Errorf("moved = %v, want %v", movedList, want)
	}
}

func TestResolveRegistrations(t *testing.T) {
	g := fakeBenchGraph()
	regs := resolveRegistrations([]registration{
		{Entry: "BenchmarkStartSpan", Function: "BenchmarkStartSpan"},
		{Entry: "ddtrace/tracer.BenchmarkStartSpan", Dir: "ddtrace/tracer", Function: "BenchmarkStartSpan"},
		{Entry: "BenchmarkMissing", Function: "BenchmarkMissing"},
		{Entry: "openfeature.BenchmarkStartSpan", Dir: "openfeature", Function: "BenchmarkStartSpan"},
	}, g.Declared)
	for i, want := range []struct {
		err  string
		locs int
	}{
		{"ambiguous", 3},
		{"", 1},
		{"unresolved", 0},
		{"unresolved", 0},
	} {
		if regs[i].Error != want.err || len(regs[i].Locations) != want.locs {
			t.Errorf("%s: error %q with %d locations, want %q with %d",
				regs[i].Entry, regs[i].Error, len(regs[i].Locations), want.err, want.locs)
		}
	}
}

func TestParseRegistrations(t *testing.T) {
	regs, err := parseRegistrations([]byte(`
variables:
  BENCHMARKS: "not a job"
microbenchmarks-2:
  variables:
    BENCHMARKS: "BenchmarkB | contrib/gofiber/fiber.v2.BenchmarkFiberMiddleware|"
microbenchmarks-1:
  variables:
    BENCHMARKS: "BenchmarkA"
pr-performance-gates:
  script: [bp-runner]
`))
	if err != nil {
		t.Fatal(err)
	}
	want := []registration{
		{Entry: "BenchmarkA", Group: "microbenchmarks-1", Function: "BenchmarkA"},
		{Entry: "BenchmarkB", Group: "microbenchmarks-2", Function: "BenchmarkB"},
		{Entry: "contrib/gofiber/fiber.v2.BenchmarkFiberMiddleware", Group: "microbenchmarks-2",
			Dir: "contrib/gofiber/fiber.v2", Function: "BenchmarkFiberMiddleware"},
	}
	if len(regs) != len(want) {
		t.Fatalf("got %+v, want %+v", regs, want)
	}
	for i := range want {
		if regs[i].Entry != want[i].Entry || regs[i].Group != want[i].Group ||
			regs[i].Dir != want[i].Dir || regs[i].Function != want[i].Function {
			t.Errorf("registration %d = %+v, want %+v", i, regs[i], want[i])
		}
	}

	if _, err := parseRegistrations([]byte("job: {}\n")); err == nil {
		t.Error("a file with no BENCHMARKS variables must fail")
	}
}

func TestImpactMap(t *testing.T) {
	imp := impactMap(fakeBenchGraph())
	want := []string{
		"contrib/go-redis/redis.BenchmarkStartSpan",
		"contrib/redis/rueidis.BenchmarkStartSpan",
		"ddtrace/tracer.BenchmarkStartSpan",
		"openfeature.BenchmarkEvaluation",
	}
	if got := imp[modRoot+"/ddtrace/tracer"]; !slices.Equal(got, want) {
		t.Errorf("impact of ddtrace/tracer = %v, want %v", got, want)
	}
	if got := imp[modRoot+"/internal/testonly"]; !slices.Equal(got, []string{"openfeature.BenchmarkEvaluation"}) {
		t.Errorf("impact of internal/testonly = %v, want openfeature only", got)
	}
}

func TestParseBenchmarks(t *testing.T) {
	src := `package p

import (
	"testing"
	tt "testing"
)

func BenchmarkA(b *testing.B)                {}
func BenchmarkAlias(b *tt.B)                 {}
func Benchmark(b *testing.B)                 {}
func Benchmark_underscore(b *testing.B)      {}
func Benchmarklower(b *testing.B)            {}
func BenchmarkWrongParam(t *testing.T)       {}
func BenchmarkTwoParams(b *testing.B, n int) {}
func helperBenchmark(b *testing.B)           {}

type s struct{}

func (s) BenchmarkMethod(b *testing.B) {}
`
	got, err := parseBenchmarks("p_test.go", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"BenchmarkA", "BenchmarkAlias", "Benchmark", "Benchmark_underscore"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestParseNameStatus(t *testing.T) {
	got, err := parseNameStatus("M\x00a.go\x00R100\x00old/b.go\x00new/b.go\x00D\x00c.go\x00A\x00d.md\x00")
	if err != nil {
		t.Fatal(err)
	}
	want := []fileChange{
		{Status: "M", Path: "a.go"},
		{Status: "R", Old: "old/b.go", Path: "new/b.go"},
		{Status: "D", Path: "c.go"},
		{Status: "A", Path: "d.md"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got, err := parseNameStatus(""); err != nil || got != nil {
		t.Errorf("empty output = %v, %v; want nil, nil", got, err)
	}
	if _, err := parseNameStatus("R100\x00only-one\x00"); err == nil {
		t.Error("a rename with one path must fail")
	}
}

// TestBenchmarkRegistrationsResolve loads the graph of the real workspace.
func TestBenchmarkRegistrationsResolve(t *testing.T) {
	_, _, root := testTable(t)
	g, err := loadBenchGraph(root)
	if err != nil {
		t.Fatalf("loadBenchGraph() = %v", err)
	}
	for _, e := range g.Errors {
		t.Errorf("package graph error: %s", e)
	}

	for _, r := range g.Registrations {
		switch r.Error {
		case "unresolved":
			t.Errorf("%s registers %q, but no active test file declares it", r.Group, r.Entry)
		case "ambiguous":
			t.Errorf("%s registers %q, which %d packages declare. Qualify it with the package directory.",
				r.Group, r.Entry, len(r.Locations))
		}
	}

	imp := impactMap(g)
	for _, check := range []struct{ pkg, bench string }{
		{"ddtrace/tracer", "contrib/net/http.BenchmarkHttpServeTrace"},
		{"ddtrace/tracer", "openfeature.BenchmarkEvaluation"},
		{"instrumentation/httptrace", "contrib/net/http.BenchmarkHttpServeTrace"},
		{"internal/log", "ddtrace/tracer.BenchmarkStartSpan"},
	} {
		if !slices.Contains(imp[modRoot+"/"+check.pkg], check.bench) {
			t.Errorf("a change to %s does not select %s", check.pkg, check.bench)
		}
	}
}

// TestDocGoFilesHaveNoCode fails if a doc.go file declares code, because the
// selector counts every doc.go file as documentation.
func TestDocGoFilesHaveNoCode(t *testing.T) {
	_, _, root := testTable(t)
	for _, f := range trackedFiles(t, root) {
		if path.Base(f) != "doc.go" || slices.Contains(strings.Split(f, "/"), "testdata") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, f), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		if len(file.Decls) > 0 {
			t.Errorf("%s declares code. Move the code to another file.", f)
		}
	}
}

const benchSelectionJob = "microbenchmarks-selection"

func microPipeline(t *testing.T) (root string, jobs map[string]any) {
	t.Helper()
	_, _, root = testTable(t)
	if err := yaml.Unmarshal([]byte(readText(t, root, microBenchPath)), &jobs); err != nil {
		t.Fatal(err)
	}
	return root, jobs
}

func TestBenchmarkGroupsUseTheSelection(t *testing.T) {
	_, jobs := microPipeline(t)

	tmpl, _ := jobs[".microbenchmarks"].(map[string]any)
	if !slices.Contains(gitlabNeeds(tmpl["needs"]), benchSelectionJob) {
		t.Errorf(".microbenchmarks must need %s", benchSelectionJob)
	}
	script := strings.Join(needsList(tmpl["script"]), "\n")
	apply := strings.Index(script, "apply-selection.sh")
	runner := strings.Index(script, "bp-runner")
	if apply < 0 || runner < 0 || apply > runner {
		t.Error(".microbenchmarks must source apply-selection.sh before it runs bp-runner")
	}
	if _, ok := jobs[benchSelectionJob].(map[string]any); !ok {
		t.Fatalf("missing %s job", benchSelectionJob)
	}

	groupIDs := map[string]string{}
	for name, value := range jobs {
		job, _ := value.(map[string]any)
		vars, _ := job["variables"].(map[string]any)
		if _, ok := vars["BENCHMARKS"]; !ok {
			continue
		}
		if job["extends"] != ".microbenchmarks" {
			t.Errorf("%s must extend .microbenchmarks", name)
		}
		id, _ := vars["GROUP_ID"].(string)
		if other, ok := groupIDs[id]; ok || id == "" {
			t.Errorf("%s has GROUP_ID %q, which is empty or also used by %s", name, id, other)
		}
		groupIDs[id] = name
	}
}

func TestRegisteredFunctionNamesAreUnique(t *testing.T) {
	root, _ := microPipeline(t)
	regs, err := parseRegistrations([]byte(readText(t, root, microBenchPath)))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	for _, r := range regs {
		if other, ok := seen[r.Function]; ok {
			t.Errorf("%s and %s register the function %s", other, r.Entry, r.Function)
		}
		seen[r.Function] = r.Entry
	}
}

func TestBenchResultNameMatchesRunner(t *testing.T) {
	root, _ := microPipeline(t)
	runner := readText(t, root, ".gitlab/benchmarks/micro/bp-runner.yml")
	for _, want := range []string{
		`RESULT_ID="${PARALLEL_ITEM//\//_}"`,
		`$BASELINE_OR_CANDIDATE-$GROUP_ID-$RESULT_ID-go-bench.txt`,
	} {
		if !strings.Contains(runner, want) {
			t.Errorf("bp-runner.yml does not contain %s. Update benchResultName to match.", want)
		}
	}
	if got := benchResultName("group-2", "ddtrace/tracer.BenchmarkStartSpan"); got != "candidate-group-2-ddtrace_tracer.BenchmarkStartSpan-go-bench.txt" {
		t.Errorf("benchResultName = %q", got)
	}
}

func TestWriteSelectionFiles(t *testing.T) {
	g := fakeBenchGraph()
	sel := selectBenchmarks(g, nil, changesOf("openfeature/provider.go"))
	dir := t.TempDir()
	if err := writeSelectionFiles(dir, sel, g); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{
		"microbenchmarks-1.items": "openfeature.BenchmarkEvaluation",
		"microbenchmarks-2.items": "",
	} {
		got, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("%s = %q, want %q", file, got, want)
		}
	}
	for _, file := range []string{"selection.json", "summary.txt"} {
		if _, err := os.Stat(filepath.Join(dir, file)); err != nil {
			t.Error(err)
		}
	}
}

func TestCheckBenchResults(t *testing.T) {
	// fakeRoot holds a microBenchPath with two group jobs.
	fakeRoot := t.TempDir()
	cfg := filepath.Join(fakeRoot, microBenchPath)
	if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte(`
microbenchmarks-1:
  variables: {BENCHMARKS: "BenchmarkA", GROUP_ID: group-1}
microbenchmarks-2:
  variables: {BENCHMARKS: "pkg/b.BenchmarkB", GROUP_ID: group-2}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	write := func(t *testing.T, dir, name, body string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name         string
		manifests    map[string]string
		results      []string
		wantErr      bool
		wantLast     string
		noResultsDir bool
	}{
		{
			name: "every result present",
			manifests: map[string]string{
				"microbenchmarks-1": "pipeline=7\ngroup=group-1\nBenchmarkA\n",
				"microbenchmarks-2": "pipeline=7\ngroup=group-2\npkg/b.BenchmarkB\n",
			},
			results:  []string{"candidate-group-1-BenchmarkA-go-bench.txt", "nested/candidate-group-2-pkg_b.BenchmarkB-go-bench.txt"},
			wantLast: "expected=2 missing=0",
		},
		{
			name: "nothing selected",
			manifests: map[string]string{
				"microbenchmarks-1": "pipeline=7\ngroup=group-1\n",
				"microbenchmarks-2": "pipeline=7\ngroup=group-2\n",
			},
			wantLast: "expected=0 missing=0",
		},
		{
			name: "missing result",
			manifests: map[string]string{
				"microbenchmarks-1": "pipeline=7\ngroup=group-1\nBenchmarkA\n",
				"microbenchmarks-2": "pipeline=7\ngroup=group-2\npkg/b.BenchmarkB\n",
			},
			results:  []string{"candidate-group-1-BenchmarkA-go-bench.txt"},
			wantErr:  true,
			wantLast: "expected=2 missing=1",
		},
		{
			name: "manifest from an older pipeline",
			manifests: map[string]string{
				"microbenchmarks-1": "pipeline=6\ngroup=group-1\nBenchmarkA\n",
				"microbenchmarks-2": "pipeline=7\ngroup=group-2\n",
			},
			results:  []string{"candidate-group-1-BenchmarkA-go-bench.txt"},
			wantErr:  true,
			wantLast: "expected=0 missing=1",
		},
		{
			name: "nothing selected and no results directory",
			manifests: map[string]string{
				"microbenchmarks-1": "pipeline=7\ngroup=group-1\n",
				"microbenchmarks-2": "pipeline=7\ngroup=group-2\n",
			},
			noResultsDir: true,
			wantLast:     "expected=0 missing=0",
		},
		{
			name: "results expected and no results directory",
			manifests: map[string]string{
				"microbenchmarks-1": "pipeline=7\ngroup=group-1\nBenchmarkA\n",
				"microbenchmarks-2": "pipeline=7\ngroup=group-2\n",
			},
			noResultsDir: true,
			wantErr:      true,
			wantLast:     "expected=1 missing=1",
		},
		{
			name:      "missing manifest",
			manifests: map[string]string{"microbenchmarks-1": "pipeline=7\ngroup=group-1\n"},
			wantErr:   true,
			wantLast:  "expected=0 missing=1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			results, manifests := filepath.Join(dir, "artifacts"), filepath.Join(dir, "benchmark-run")
			if !tc.noResultsDir {
				if err := os.MkdirAll(results, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for job, body := range tc.manifests {
				write(t, manifests, job+".txt", body)
			}
			for _, r := range tc.results {
				write(t, filepath.Join(results, filepath.Dir(r)), filepath.Base(r), "")
			}
			var out bytes.Buffer
			err := checkBenchResults(fakeRoot, results, manifests, "7", &out)
			if (err != nil) != tc.wantErr {
				t.Errorf("err = %v, want error %t\n%s", err, tc.wantErr, out.String())
			}
			lines := strings.Split(strings.TrimSpace(out.String()), "\n")
			if got := lines[len(lines)-1]; got != tc.wantLast {
				t.Errorf("last line = %q, want %q\n%s", got, tc.wantLast, out.String())
			}
		})
	}
}

// runBenchmarksJSON runs `ciselect -benchmarks -json` the same way the CI job
// does, and decodes the selection.
func runBenchmarksJSON(t *testing.T, stdin string, args ...string) benchSelection {
	t.Helper()
	var stdout bytes.Buffer
	if err := run(append([]string{"-benchmarks", "-json"}, args...), strings.NewReader(stdin), &stdout); err != nil {
		t.Fatalf("run(%v) = %v", args, err)
	}
	var sel benchSelection
	if err := json.Unmarshal(stdout.Bytes(), &sel); err != nil {
		t.Fatalf("decode -json output: %v", err)
	}
	return sel
}

func TestRunBenchmarksChangedFiles(t *testing.T) {
	root, _ := microPipeline(t)
	changes := filepath.Join(t.TempDir(), "changes.txt")
	if err := os.WriteFile(changes, []byte("internal/log/log.go\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	sel := runBenchmarksJSON(t, "", "-changed-files", changes, "-bench-out", out)
	if sel.Mode != benchModeSelected {
		t.Fatalf("mode = %q, want selected (reasons %v)", sel.Mode, sel.Reasons)
	}
	if !slices.Contains(selectedNames(&sel), "ddtrace/tracer.BenchmarkStartSpan") {
		t.Errorf("a change to internal/log does not select ddtrace/tracer.BenchmarkStartSpan: %v", selectedNames(&sel))
	}

	regs, err := parseRegistrations([]byte(readText(t, root, microBenchPath)))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range regs {
		if _, err := os.Stat(filepath.Join(out, r.Group+benchItemsExt)); err != nil {
			t.Errorf("no items file for %s: %v", r.Group, err)
		}
	}
}

func TestRunBenchmarksBaseRefFailure(t *testing.T) {
	sel := runBenchmarksJSON(t, "", "-base-ref", "refs/heads/ciselect-test-no-such-ref")
	if sel.Mode != benchModeFull {
		t.Fatalf("mode = %q, want full (reasons %v)", sel.Mode, sel.Reasons)
	}
	if !strings.Contains(sel.Reasons[0], "merge base") {
		t.Errorf("reasons = %v, want the merge-base failure as the reason", sel.Reasons)
	}
	if len(sel.Selected) != sel.Registered {
		t.Errorf("selected %d of %d registered benchmarks, want all", len(sel.Selected), sel.Registered)
	}
}

func TestRunBenchmarksFullReason(t *testing.T) {
	sel := runBenchmarksJSON(t, "", "-base-ref", "refs/heads/ciselect-test-no-such-ref", "-bench-full", "test run")
	if sel.Mode != benchModeFull {
		t.Fatalf("mode = %q, want full (reasons %v)", sel.Mode, sel.Reasons)
	}
	if want := "full run requested: test run"; len(sel.Reasons) == 0 || sel.Reasons[0] != want {
		t.Errorf("reasons = %v, want %q first", sel.Reasons, want)
	}
	if len(sel.Selected) != sel.Registered {
		t.Errorf("selected %d of %d registered benchmarks, want all", len(sel.Selected), sel.Registered)
	}
	if sel.BaseGraph || sel.MergeBase != "" {
		t.Errorf("a full run loaded the merge base %q, want no merge-base graph", sel.MergeBase)
	}
}

// TestRunBenchmarksMergeBase compares HEAD with itself. The diff is empty, so
// the selection is full, but the merge-base worktree and graph must load.
func TestRunBenchmarksMergeBase(t *testing.T) {
	sel := runBenchmarksJSON(t, "", "-base-ref", "HEAD")
	if !sel.BaseGraph {
		t.Errorf("base_graph = false, want the merge-base graph (reasons %v)", sel.Reasons)
	}
	if sel.MergeBase == "" || sel.MergeBase != sel.Head {
		t.Errorf("merge base = %q, head = %q, want the same commit", sel.MergeBase, sel.Head)
	}
	if sel.Mode != benchModeFull {
		t.Errorf("mode = %q, want full for an empty change set", sel.Mode)
	}
}

func TestRunCheckBenchResults(t *testing.T) {
	var stdout bytes.Buffer
	err := run([]string{"-bench-check-results", t.TempDir(), "-bench-manifests", t.TempDir()}, strings.NewReader(""), &stdout)
	if err == nil {
		t.Fatalf("run(-bench-check-results) with no manifests = nil, want an error\n%s", stdout.String())
	}
	if !strings.Contains(stdout.String(), "no manifest") {
		t.Errorf("output does not report the missing manifests:\n%s", stdout.String())
	}
}

func TestRegistrationError(t *testing.T) {
	if err := registrationError(&benchSelection{}); err != nil {
		t.Errorf("registrationError() with no errors = %v, want nil", err)
	}
	sel := &benchSelection{RegistrationErrors: []registration{{Entry: "BenchmarkGone", Error: "unresolved"}}}
	err := registrationError(sel)
	if err == nil || !strings.Contains(err.Error(), "BenchmarkGone (unresolved)") {
		t.Errorf("registrationError() = %v, want an error that names BenchmarkGone", err)
	}
}

// TestBenchmarkChangesCoverEveryInput checks the coarse `changes:` filter in
// the microbenchmark pipeline. If the filter does not cover a new package
// directory, the benchmarks of that directory never run.
func TestBenchmarkChangesCoverEveryInput(t *testing.T) {
	root, jobs := microPipeline(t)
	block, _ := jobs[".benchmark-changes"].(map[string]any)
	var patterns []string
	for _, p := range needsList(block["paths"]) {
		if !gitlabGlobSupported(p) {
			t.Errorf(".benchmark-changes path %q uses a form that this test cannot check", p)
		}
		patterns = append(patterns, p)
	}
	if len(patterns) == 0 {
		t.Fatal("no .benchmark-changes paths found")
	}

	// With an empty package graph, every path that is not documentation,
	// workflow configuration, or repository metadata is a benchmark input.
	graphs := []*benchGraph{{}}
	for _, f := range trackedFiles(t, root) {
		switch classifyBenchPath(f, graphs).Class {
		case "doc", "workflow", "metadata":
			continue
		}
		if !slices.ContainsFunc(patterns, func(p string) bool { return gitlabGlobMatch(p, f) }) {
			t.Errorf("%s can select benchmarks, but no .benchmark-changes path covers it", f)
		}
	}
}

// gitlabGlobSupported reports whether p uses one of the forms that
// gitlabGlobMatch implements.
func gitlabGlobSupported(p string) bool {
	if prefix, ok := strings.CutSuffix(p, "/**/*"); ok {
		return !strings.Contains(prefix, "*")
	}
	if i := strings.Index(p, "**/"); i >= 0 {
		rest := p[i+len("**/"):]
		return !strings.Contains(p[:i], "*") && !strings.Contains(rest, "/")
	}
	return !strings.Contains(path.Dir(p), "*")
}

// gitlabGlobMatch matches f against p the way GitLab `changes:` does, for the
// forms that gitlabGlobSupported accepts.
func gitlabGlobMatch(p, f string) bool {
	if prefix, ok := strings.CutSuffix(p, "/**/*"); ok {
		return strings.HasPrefix(f, prefix+"/")
	}
	if i := strings.Index(p, "**/"); i >= 0 {
		ok, _ := path.Match(p[i+len("**/"):], path.Base(f))
		return ok && strings.HasPrefix(f, p[:i])
	}
	ok, _ := path.Match(p, f)
	return ok
}
