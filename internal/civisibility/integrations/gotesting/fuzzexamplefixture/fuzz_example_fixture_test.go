// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package fuzzexamplefixture

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DataDog/dd-trace-go/v2/internal/bazel"
	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/integrations/gotesting/internal/orchtool"
)

const (
	// fixtureBuildTimeout caps one mode's fixture build. fixtureBuildBudget
	// shortens it when the test deadline is closer.
	fixtureBuildTimeout = 10 * time.Minute
	// fixtureBuildDeadlineReserve is the time fixtureBuildBudget keeps before
	// the test deadline so that a scenario can still run and report its result.
	fixtureBuildDeadlineReserve = fixtureScenarioTimeout + fixtureRunGrace
	// fixtureScenarioTimeout is the native -test.timeout of a scenario process
	// that runs its tests in-process.
	fixtureScenarioTimeout = 2 * time.Minute
	// fixtureStalledChildTimeout is the longest one fixture child can run
	// before its harness gives up: fuzzfixture's fixtureChildDeadline, a
	// one-minute child budget plus a 45s grace. A scenario that spawns children
	// runs them one after another, so a single stalled child adds this much.
	fixtureStalledChildTimeout = time.Minute + 45*time.Second
	// fixtureRunGrace is the wall-clock time runFixtureCommand grants beyond
	// the scenario's own -test.timeout, for its goroutine dump and exit. The
	// harness deadline must stay behind the scenario's own timeout, or the
	// cancellation hides the scenario's result.
	fixtureRunGrace = time.Minute
	// The orchestrion build resolves the orchestrion toolchain from the
	// module proxy when the module cache does not hold it. The warm-up gets
	// its own budget so that a slow proxy cannot spend the whole
	// fixtureBuildTimeout on downloads before compilation starts.
	fixtureModuleDownloadTimeout = 10 * time.Minute
)

// fixtureBuildBudget returns the timeout for one mode's fixture build:
// fixtureBuildTimeout, shortened so the build ends
// fixtureBuildDeadlineReserve before the test deadline. A build that runs out
// of budget then fails with its own output instead of the package's "test
// timed out" panic.
func fixtureBuildBudget(t *testing.T) time.Duration {
	deadline, ok := t.Deadline()
	if !ok {
		return fixtureBuildTimeout
	}
	return buildBudgetUntil(time.Until(deadline))
}

func buildBudgetUntil(remaining time.Duration) time.Duration {
	budget := remaining - fixtureBuildDeadlineReserve
	if budget <= 0 {
		// Too close to the deadline to reserve scenario time; let the build
		// use what is left so it still reports its own failure.
		return max(remaining, time.Second)
	}
	return min(budget, fixtureBuildTimeout)
}

// fixtureScenarioBudget returns the native -test.timeout for a scenario. The
// scenarios that spawn fixture children absorb one fully stalled child on top
// of their healthy budget, so a child timeout surfaces as the child's own
// failure, not as the parent's "test timed out" panic.
func fixtureScenarioBudget(scenario string) time.Duration {
	switch scenario {
	case "skip-lifecycle", "fatal-shutdown", "corpus-lifecycle", "parallel-duration":
		return fixtureScenarioTimeout + fixtureStalledChildTimeout
	}
	return fixtureScenarioTimeout
}

var fixtureScenarios = []string{
	"pass",
	"fuzz-failure",
	"seed-lifecycle",
	"root-cleanup-goexit",
	"fuzz-missing-call",
	"example-mismatch",
	"example-panic",
	"example-panic-nil",
	"test-management",
	"active-fuzz",
	"filtered",
	"empty",
	"fatal-shutdown",
	"skip-lifecycle",
	"parallel-duration",
	"corpus-lifecycle",
	"repeat-run",
}

func TestFuzzAndExampleFixture(t *testing.T) {
	goCommand := fixtureGoCommand()
	orchestrionPath := orchtool.Locate()
	if orchestrionPath == "" {
		t.Logf("%s is unset; using the go run fallback", orchtool.OrchestrionBinEnv)
	} else {
		t.Logf("using the exported orchestrion binary %s", orchestrionPath)
	}
	// Reuse the runner's build cache; fixtureEnv isolates CI Visibility state.
	goCache := goEnv(t, "GOCACHE")
	goModCache := goEnv(t, "GOMODCACHE")
	for _, mode := range fixtureModes(goCommand) {
		// Compile each mode once. Re-running go test for every scenario repeats
		// Orchestrion weaving and can exhaust the package timeout on Windows.
		binaryName := "fuzzexample-" + mode + ".test"
		if runtime.GOOS == "windows" {
			binaryName += ".exe"
		}
		binaryPath := filepath.Join(t.TempDir(), binaryName)
		buildDir, buildExec, buildArgs := fixtureBuildCommand(goCommand, orchestrionPath, mode, binaryPath)
		if mode == "orchestrion" && orchestrionPath == "" {
			// go mod download is a no-op when the module cache is warm, so it
			// only costs time when the module cache is cold.
			runFixtureCommand(t, fixtureModuleDownloadTimeout, buildDir, fixtureEnv(t, mode, "build", goCache, goModCache), goCommand, "mod", "download")
		}
		runFixtureCommand(t, fixtureBuildBudget(t), buildDir, fixtureEnv(t, mode, "build", goCache, goModCache), buildExec, buildArgs...)

		for _, scenario := range fixtureScenarios {
			t.Run(mode+"/"+scenario, func(t *testing.T) {
				runFixtureCommand(t, fixtureScenarioBudget(scenario)+fixtureRunGrace, fixtureRunDir(mode), fixtureEnv(t, mode, scenario, goCache, goModCache), binaryPath, fixtureScenarioArgs(scenario, filepath.Join(t.TempDir(), "fuzzcache"))...)
			})
		}
	}
}

func fixtureGoCommand() string {
	if command := os.Getenv("GO_CMD"); command != "" {
		return command
	}
	return "go"
}

func fixtureModes(goCommand string) []string {
	if filepath.Base(goCommand) == "gotip" || filepath.Base(goCommand) == "gotip.exe" {
		// Orchestrion does not yet support Go tip's -exportfd compiler flag:
		// https://github.com/DataDog/orchestrion/pull/899
		return []string{"manual"}
	}
	return []string{"manual", "orchestrion"}
}

func TestFixtureGoCommandAndModes(t *testing.T) {
	for _, command := range []string{"", "go", "gotip", filepath.Join("custom", "gotip"), "gotip.exe", filepath.Join("custom toolchain", "go")} {
		t.Run(command, func(t *testing.T) {
			t.Setenv("GO_CMD", command)
			wantCommand := command
			if wantCommand == "" {
				wantCommand = "go"
			}
			if got := fixtureGoCommand(); got != wantCommand {
				t.Fatalf("Go command = %q, want %q", got, wantCommand)
			}
			wantModes := []string{"manual", "orchestrion"}
			if filepath.Base(command) == "gotip" || filepath.Base(command) == "gotip.exe" {
				wantModes = []string{"manual"}
			}
			if got := fixtureModes(fixtureGoCommand()); !slices.Equal(got, wantModes) {
				t.Fatalf("fixture modes = %q, want %q", got, wantModes)
			}
		})
	}
}

func fixtureBuildCommand(goCommand, orchestrionPath, mode, binaryPath string) (string, string, []string) {
	if mode == "orchestrion" {
		executable, args := orchtool.Command(orchestrionPath, goCommand,
			"go", "test", "-c", "-mod=readonly",
			"-tags=fuzzexamplefixture", "-o", binaryPath, "./fuzzexample")
		return filepath.Join("..", "fixtures", "itrbackfill", "orchestrion"), executable, args
	}
	return filepath.Join("..", "fixtures", "itrbackfill", "fuzzexample", "app"), goCommand, []string{
		"test", "-c", "-mod=readonly", "-o", binaryPath, ".",
	}
}

func fixtureRunDir(mode string) string {
	if mode == "orchestrion" {
		return filepath.Join("..", "fixtures", "itrbackfill", "orchestrion", "fuzzexample")
	}
	return filepath.Join("..", "fixtures", "itrbackfill", "fuzzexample", "app")
}

func fixtureScenarioArgs(scenario, fuzzCacheDir string) []string {
	args := []string{"-test.count=1", "-test.timeout=" + fixtureScenarioBudget(scenario).String()}
	switch scenario {
	case "corpus-lifecycle":
		return append(args, "-test.run=^TestFuzzCorpusLifecycle$", "-test.v=true")
	case "repeat-run":
		return append(args, "-test.run=^FuzzNativeParity$")
	case "fatal-shutdown":
		return append(args, "-test.run=^TestFuzzFatalShutdown$")
	case "skip-lifecycle":
		return append(args, "-test.run=^TestFuzzSkipLifecycle$")
	case "parallel-duration":
		return append(args, "-test.run=^TestFuzzParallelDuration$")
	case "seed-lifecycle":
		return append(args, "-test.run=^FuzzSeed(CleanupFailure|CleanupSkip|ParallelFailure)$")
	case "root-cleanup-goexit":
		return append(args, "-test.run=^FuzzRootCleanupGoexit$")
	case "fuzz-missing-call":
		return append(args, "-test.run=^FuzzMissingCall$")
	case "example-panic-nil":
		return append(args, "-test.run=^ExamplePanicNil$")
	case "test-management":
		return append(args, "-test.v=true", "-test.run=^(FuzzManaged|ExampleManaged)")
	case "active-fuzz":
		return append(args, "-test.run=^FuzzActiveOther$", "-test.fuzz=^FuzzNativeParity$", "-test.fuzztime=1x", "-test.fuzzcachedir="+fuzzCacheDir)
	case "filtered":
		return append(args, "-test.run=^TestNormalSelection$")
	case "empty":
		return append(args, "-test.run=^$")
	default:
		return append(args, "-test.v=true", "-test.run=^(FuzzNative|ExampleNative)")
	}
}

func runFixtureCommand(t *testing.T, timeout time.Duration, dir string, env []string, executable string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Dir = dir
	cmd.Env = env
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			t.Fatalf("fixture command timed out after %s: %s\n%s", timeout, strings.Join(cmd.Args, " "), output.String())
		}
		t.Fatalf("fixture command failed: %s: %v\n%s", strings.Join(cmd.Args, " "), err, output.String())
	}
	if strings.Contains(output.String(), "CORPUS_MEMORY") {
		t.Log(output.String())
	}
}

func TestBuildBudgetUntil(t *testing.T) {
	for _, test := range []struct {
		name      string
		remaining time.Duration
		want      time.Duration
	}{
		{name: "far deadline", remaining: time.Hour, want: fixtureBuildTimeout},
		{name: "near deadline", remaining: fixtureBuildDeadlineReserve + time.Minute, want: time.Minute},
		{name: "within reserve", remaining: time.Minute, want: time.Minute},
		{name: "past deadline", remaining: -time.Minute, want: time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := buildBudgetUntil(test.remaining); got != test.want {
				t.Fatalf("buildBudgetUntil(%s) = %s, want %s", test.remaining, got, test.want)
			}
		})
	}
}

func TestFixtureBuildCommands(t *testing.T) {
	binaryPath := filepath.Join("tmp", "fuzzexample.test")
	orchestrionArgs := []string{
		"go", "test", "-c", "-mod=readonly",
		"-tags=fuzzexamplefixture", "-o", binaryPath, "./fuzzexample",
	}
	tests := []struct {
		name            string
		mode            string
		orchestrionPath string
		wantDir         string
		wantExec        string
		wantArgs        []string
	}{
		{
			name:            "manual",
			mode:            "manual",
			orchestrionPath: "/ci/orchestrion",
			wantDir:         filepath.Join("..", "fixtures", "itrbackfill", "fuzzexample", "app"),
			wantExec:        "go",
			wantArgs: []string{
				"test", "-c", "-mod=readonly", "-o", binaryPath, ".",
			},
		},
		{
			name:            "orchestrion with a binary on PATH",
			mode:            "orchestrion",
			orchestrionPath: "/ci/orchestrion",
			wantDir:         filepath.Join("..", "fixtures", "itrbackfill", "orchestrion"),
			wantExec:        "/ci/orchestrion",
			wantArgs:        slices.Clone(orchestrionArgs),
		},
		{
			name:     "orchestrion falls back to go run",
			mode:     "orchestrion",
			wantDir:  filepath.Join("..", "fixtures", "itrbackfill", "orchestrion"),
			wantExec: "go",
			wantArgs: append([]string{"run", "-mod=readonly", "github.com/DataDog/orchestrion"}, orchestrionArgs...),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir, executable, args := fixtureBuildCommand("go", test.orchestrionPath, test.mode, binaryPath)
			if dir != test.wantDir {
				t.Errorf("build dir = %q, want %q", dir, test.wantDir)
			}
			if executable != test.wantExec {
				t.Errorf("build executable = %q, want %q", executable, test.wantExec)
			}
			if !slices.Equal(args, test.wantArgs) {
				t.Errorf("build args = %q, want %q", args, test.wantArgs)
			}
		})
	}
}

func TestFixtureScenarioArgs(t *testing.T) {
	common := []string{"-test.count=1", "-test.timeout=2m0s"}
	spawning := []string{"-test.count=1", "-test.timeout=3m45s"}
	fuzzCacheDir := filepath.Join("tmp", "fuzzcache")
	tests := []struct {
		scenario string
		want     []string
	}{
		{scenario: "pass", want: append(slices.Clone(common), "-test.v=true", "-test.run=^(FuzzNative|ExampleNative)")},
		{scenario: "fuzz-failure", want: append(slices.Clone(common), "-test.v=true", "-test.run=^(FuzzNative|ExampleNative)")},
		{scenario: "seed-lifecycle", want: append(slices.Clone(common), "-test.run=^FuzzSeed(CleanupFailure|CleanupSkip|ParallelFailure)$")},
		{scenario: "root-cleanup-goexit", want: append(slices.Clone(common), "-test.run=^FuzzRootCleanupGoexit$")},
		{scenario: "fuzz-missing-call", want: append(slices.Clone(common), "-test.run=^FuzzMissingCall$")},
		{scenario: "example-mismatch", want: append(slices.Clone(common), "-test.v=true", "-test.run=^(FuzzNative|ExampleNative)")},
		{scenario: "example-panic", want: append(slices.Clone(common), "-test.v=true", "-test.run=^(FuzzNative|ExampleNative)")},
		{scenario: "example-panic-nil", want: append(slices.Clone(common), "-test.run=^ExamplePanicNil$")},
		{scenario: "test-management", want: append(slices.Clone(common), "-test.v=true", "-test.run=^(FuzzManaged|ExampleManaged)")},
		{scenario: "active-fuzz", want: append(slices.Clone(common), "-test.run=^FuzzActiveOther$", "-test.fuzz=^FuzzNativeParity$", "-test.fuzztime=1x", "-test.fuzzcachedir="+fuzzCacheDir)},
		{scenario: "filtered", want: append(slices.Clone(common), "-test.run=^TestNormalSelection$")},
		{scenario: "empty", want: append(slices.Clone(common), "-test.run=^$")},
		{scenario: "fatal-shutdown", want: append(slices.Clone(spawning), "-test.run=^TestFuzzFatalShutdown$")},
		{scenario: "skip-lifecycle", want: append(slices.Clone(spawning), "-test.run=^TestFuzzSkipLifecycle$")},
		{scenario: "parallel-duration", want: append(slices.Clone(spawning), "-test.run=^TestFuzzParallelDuration$")},
		{scenario: "corpus-lifecycle", want: append(slices.Clone(spawning), "-test.run=^TestFuzzCorpusLifecycle$", "-test.v=true")},
		{scenario: "repeat-run", want: append(slices.Clone(common), "-test.run=^FuzzNativeParity$")},
	}
	gotScenarios := make([]string, 0, len(tests))
	for _, test := range tests {
		gotScenarios = append(gotScenarios, test.scenario)
		t.Run(test.scenario, func(t *testing.T) {
			if got := fixtureScenarioArgs(test.scenario, fuzzCacheDir); !slices.Equal(got, test.want) {
				t.Errorf("scenario args = %q, want %q", got, test.want)
			}
		})
	}
	if !slices.Equal(gotScenarios, fixtureScenarios) {
		t.Errorf("tested scenarios = %q, want %q", gotScenarios, fixtureScenarios)
	}
}

func TestOrchestrionFuzzFixtureIsExcludedFromITRPackageList(t *testing.T) {
	fixtureDir := filepath.Join("..", "fixtures", "itrbackfill", "orchestrion")
	cmd := exec.Command(fixtureGoCommand(), "list", "-mod=readonly", "./...")
	cmd.Dir = fixtureDir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("list ITR fixture packages: %v\n%s", err, output)
	}
	if strings.Contains(string(output), "/fuzzexample") {
		t.Fatalf("fuzz/example fixture leaked into the ITR package list:\n%s", output)
	}

	cmd = exec.Command(fixtureGoCommand(), "list", "-mod=readonly", "-tags=fuzzexamplefixture", "./fuzzexample")
	cmd.Dir = fixtureDir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	if output, err = cmd.CombinedOutput(); err != nil {
		t.Fatalf("list tagged fuzz/example fixture: %v\n%s", err, output)
	}
}

func fixtureEnv(t *testing.T, mode, scenario, goCache, goModCache string) []string {
	t.Helper()
	tempRoot := t.TempDir()
	env := make([]string, 0, len(os.Environ())+10)
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		if strings.HasPrefix(key, "DD_") || strings.HasPrefix(key, "OTEL_") || strings.HasPrefix(key, "CI") ||
			key == "GOFLAGS" || key == "GOWORK" || (key == "HOME" && scenario != "build") || key == "XDG_CACHE_HOME" || key == "GOCACHE" || key == "GOMODCACHE" ||
			(scenario == "example-panic-nil" && key == "GODEBUG") {
			continue
		}
		env = append(env, item)
	}
	env = append(env,
		"DD_FUZZ_EXAMPLE_MODE="+mode,
		"DD_FUZZ_EXAMPLE_SCENARIO="+scenario,
		"DD_SERVICE=fuzz-example-"+mode,
		"DD_APPSEC_ENABLED=false",
		"DD_APPSEC_SCA_ENABLED=false",
		"DD_INSTRUMENTATION_TELEMETRY_ENABLED=false",
		// The fixture process and every grandchild it spawns bootstrap CI
		// Visibility; none of the scenarios assert git tags, so skip repository
		// git work (including shallow-clone network fetches) entirely.
		bazel.GitCLIDisabledEnv+"=true",
		"XDG_CACHE_HOME="+filepath.Join(tempRoot, "xdg"),
		"GOCACHE="+goCache,
		"GOMODCACHE="+goModCache,
		"GOWORK=off",
		"GOFLAGS=",
	)
	// Go command wrappers such as gotip locate their SDK under the real HOME.
	// Only the test binary needs an isolated home for CI Visibility state.
	if scenario != "build" {
		env = append(env, "HOME="+filepath.Join(tempRoot, "home"))
	}
	if scenario == "example-panic-nil" {
		env = append(env, "GODEBUG=panicnil=1")
	}
	return env
}

func goEnv(t *testing.T, name string) string {
	t.Helper()

	output, err := exec.Command(fixtureGoCommand(), "env", name).Output()
	if err != nil {
		t.Fatalf("go env %s failed: %v", name, err)
	}
	return strings.TrimSpace(string(output))
}

func TestFixtureEnvUsesExplicitGoCaches(t *testing.T) {
	t.Setenv("GOCACHE", filepath.Join(t.TempDir(), "inherited-gocache"))
	t.Setenv("GOMODCACHE", filepath.Join(t.TempDir(), "inherited-gomodcache"))

	goCache := filepath.Join(t.TempDir(), "gocache")
	goModCache := filepath.Join(t.TempDir(), "gomodcache")
	env := fixtureEnv(t, "manual", "pass", goCache, goModCache)

	want := map[string]string{
		"GOCACHE":    goCache,
		"GOMODCACHE": goModCache,
	}
	seen := make(map[string]int, len(want))
	for _, item := range env {
		key, value, _ := strings.Cut(item, "=")
		if _, ok := want[key]; !ok {
			continue
		}
		seen[key]++
		if value != want[key] {
			t.Errorf("%s = %q, want %q", key, value, want[key])
		}
	}
	for key := range want {
		if seen[key] != 1 {
			t.Errorf("%s appears %d times, want exactly once", key, seen[key])
		}
	}
}

func TestFixtureEnvPreservesBuildHome(t *testing.T) {
	inheritedHome := filepath.Join(t.TempDir(), "sdk-home")
	t.Setenv("HOME", inheritedHome)
	for _, scenario := range []string{"build", "pass"} {
		t.Run(scenario, func(t *testing.T) {
			seen := 0
			for _, item := range fixtureEnv(t, "manual", scenario, "gocache", "gomodcache") {
				key, value, _ := strings.Cut(item, "=")
				if key != "HOME" {
					continue
				}
				seen++
				if (value == inheritedHome) != (scenario == "build") {
					t.Errorf("HOME = %q for %s; only builds must retain the inherited home", value, scenario)
				}
			}
			if seen != 1 {
				t.Errorf("HOME appears %d times, want exactly once", seen)
			}
		})
	}
}
