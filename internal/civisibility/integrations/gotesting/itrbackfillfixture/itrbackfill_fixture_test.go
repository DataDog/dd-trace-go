// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package itrbackfillfixture

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/integrations/gotesting/internal/orchtool"
)

func TestITRCoverageBackfillManualFixture(t *testing.T) {
	goCommand := fixtureGoCommand()
	fixtureDir := filepath.Join("..", "fixtures", "itrbackfill", "manual")
	goCache := goEnv(t, goCommand, "GOCACHE")
	goModCache := goEnv(t, goCommand, "GOMODCACHE")
	binaryPath, err := buildFixture(t, goCommand, fixtureDir, t.TempDir(), goCache, goModCache, "count", false, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name              string
		extraEnv          []string
		skipProfileAssert bool
		expectFailure     bool
	}{
		{name: "manual-count"},
		{name: "manual-codecoverage-disabled", extraEnv: []string{"DD_ITR_BACKFILL_CODE_COVERAGE=false"}},
		{name: "manual-flaky-retry", extraEnv: []string{"DD_ITR_BACKFILL_FLAKY_RETRY=true"}},
		{name: "manual-coverage-report-disabled", extraEnv: []string{"DD_CIVISIBILITY_CODE_COVERAGE_REPORT_UPLOAD_ENABLED=false"}},
		{name: "manual-partial-coverage", extraEnv: []string{"DD_ITR_BACKFILL_PARTIAL_COVERAGE=true"}, skipProfileAssert: true},
		{name: "manual-producer-bitmap-upload", skipProfileAssert: true},
		{name: "manual-process-coverage-merge-failure", skipProfileAssert: true, expectFailure: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			profile := filepath.Join(t.TempDir(), test.name+".out")
			output := runFixtureCommand(t, filepath.Join(fixtureDir, "app"), test.name, profile, goCache, goModCache, test.extraEnv, test.expectFailure, 5*time.Minute,
				binaryPath, "-test.count=1", "-test.timeout=2m", "-test.coverprofile="+profile)
			if test.expectFailure && !strings.Contains(output, "process coverage merge failure publication suppressed") {
				t.Fatalf("fixture did not verify failed-merge publication behavior:\n%s", output)
			}
			if !test.skipProfileAssert {
				assertProfileMode(t, profile, "count")
				assertProfileContainsPositiveCounts(t, profile, "fixtures/itrbackfill/manual/lib/lib.go")
			}
		})
	}
}

func TestITRCoverageBackfillOrchestrionFixture(t *testing.T) {
	goCommand := fixtureGoCommand()
	if goTipCommand(goCommand) {
		t.Skip("waiting for an Orchestrion release with support for Go tip's -exportfd compiler flag: https://github.com/DataDog/orchestrion/pull/899")
	}

	fixtureDir := filepath.Join("..", "fixtures", "itrbackfill", "orchestrion")
	assertOrchestrionFixtureDoesNotUseManualRunM(t, fixtureDir)
	goCache := goEnv(t, goCommand, "GOCACHE")
	goModCache := goEnv(t, goCommand, "GOMODCACHE")
	orchestrionPath := orchtool.Locate()
	if orchestrionPath == "" {
		t.Logf("%s is unset; using the go run fallback", orchtool.OrchestrionBinEnv)
	} else {
		t.Logf("using the exported orchestrion binary %s", orchestrionPath)
	}

	binDir := t.TempDir()
	type buildResult struct {
		path string
		err  error
	}
	binaries := make(map[string]buildResult, 3)
	binaryForMode := func(t *testing.T, coverMode string) string {
		t.Helper()
		res, ok := binaries[coverMode]
		if !ok {
			res.path, res.err = buildFixture(t, goCommand, fixtureDir, binDir, goCache, goModCache, coverMode, true, orchestrionPath)
			binaries[coverMode] = res
		}
		if res.err != nil {
			t.Fatalf("fixture build failed for %s coverage mode: %v", coverMode, res.err)
		}
		return res.path
	}
	for _, test := range []struct {
		name              string
		coverMode         string
		withProfile       bool
		extraEnv          []string
		extraTestArgs     []string
		profilePaths      []string
		skipProfileAssert bool
	}{
		{name: "positive", coverMode: "count", withProfile: true},
		{name: "atomic", coverMode: "atomic", withProfile: true},
		{name: "no-coverprofile", coverMode: "count"},
		{name: "codecoverage-disabled", coverMode: "count", withProfile: true, extraEnv: []string{"DD_ITR_BACKFILL_CODE_COVERAGE=false"}},
		{name: "runs-candidate-marked-missing-line-coverage", coverMode: "count", withProfile: true},
		{name: "skips-safe-candidate-runs-missing-line-candidate", coverMode: "count", withProfile: true, profilePaths: []string{
			"fixtures/itrbackfill/orchestrion/lib/lib.go",
			"fixtures/itrbackfill/orchestrion/otherlib/otherlib.go",
		}},
		{name: "multi-package", coverMode: "count", withProfile: true, profilePaths: []string{
			"fixtures/itrbackfill/orchestrion/lib/lib.go",
			"fixtures/itrbackfill/orchestrion/otherlib/otherlib.go",
		}},
		{name: "producer-bitmap-upload", coverMode: "count", withProfile: true, skipProfileAssert: true},
		{name: "repo-wide-backend-coverage", coverMode: "count", withProfile: true},
		{name: "backfill-ignores-out-of-process-test", coverMode: "count", withProfile: true},
		{name: "backfill-disabled-when-response-has-parameters", coverMode: "count", withProfile: true},
		{name: "backfill-disabled-without-backend-coverage", coverMode: "count", withProfile: true, skipProfileAssert: true},
		{name: "backfill-disabled-when-backend-coverage-does-not-match-profile", coverMode: "count", withProfile: true, skipProfileAssert: true},
		{name: "narrowing-run", coverMode: "count", withProfile: true, extraTestArgs: []string{"-test.run", "TestCoversLib"}, skipProfileAssert: true},
		{name: "backfill-disabled-for-set-covermode", coverMode: "set", withProfile: true, skipProfileAssert: true},
		{name: "no-skippable", coverMode: "count", withProfile: true},
		{name: "production-helper-subtest-module", coverMode: "count", withProfile: true, extraTestArgs: []string{"-test.run", "^TestProductionHelperSubtestModule$"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var profile string
			args := []string{"-test.count=1", "-test.timeout=2m"}
			if test.withProfile {
				profile = filepath.Join(t.TempDir(), "orchestrion-"+test.name+".out")
				args = append(args, "-test.coverprofile="+profile)
			}
			args = append(args, test.extraTestArgs...)
			runFixtureCommand(t, filepath.Join(fixtureDir, "app"), test.name, profile, goCache, goModCache, test.extraEnv, false, 5*time.Minute, binaryForMode(t, test.coverMode), args...)
			if test.withProfile {
				assertProfileMode(t, profile, test.coverMode)
				if !test.skipProfileAssert {
					profilePaths := test.profilePaths
					if len(profilePaths) == 0 {
						profilePaths = []string{"fixtures/itrbackfill/orchestrion/lib/lib.go"}
					}
					assertProfileContainsPositiveCounts(t, profile, profilePaths...)
				}
			}
		})
	}
}

func fixtureGoCommand() string {
	if command := os.Getenv("GO_CMD"); command != "" {
		return command
	}
	return "go"
}

// goTipCommand reports whether the Go command runs a Go tip toolchain. The
// sibling fuzzexamplefixture detects gotip the same way, so a path form such
// as /usr/local/bin/gotip does not slip past the guard.
func goTipCommand(command string) bool {
	base := filepath.Base(command)
	return base == "gotip" || base == "gotip.exe"
}

func TestGoTipCommand(t *testing.T) {
	for _, test := range []struct {
		command string
		want    bool
	}{
		{command: "", want: false},
		{command: "go", want: false},
		{command: "gotip", want: true},
		{command: filepath.Join("custom", "gotip"), want: true},
		{command: "gotip.exe", want: true},
		{command: filepath.Join("custom toolchain", "go"), want: false},
	} {
		t.Run(test.command, func(t *testing.T) {
			t.Setenv("GO_CMD", test.command)
			wantCommand := test.command
			if wantCommand == "" {
				wantCommand = "go"
			}
			if got := fixtureGoCommand(); got != wantCommand {
				t.Fatalf("fixtureGoCommand() = %q, want %q", got, wantCommand)
			}
			if got := goTipCommand(fixtureGoCommand()); got != test.want {
				t.Fatalf("Go tip detection for %q = %v, want %v", test.command, got, test.want)
			}
		})
	}
}

func TestFixtureBuildCommand(t *testing.T) {
	binaryPath := filepath.Join("tmp", "itrbackfill-count.test")
	wantGoTest := []string{"test", "-c", "-mod=readonly", "-o", binaryPath, "./app", "-cover", "-covermode=count", "-coverpkg", "./..."}

	t.Run("manual", func(t *testing.T) {
		gotExec, gotArgs := fixtureBuildCommand("custom-go", "", "count", binaryPath, false)
		if gotExec != "custom-go" || !slices.Equal(gotArgs, wantGoTest) {
			t.Fatalf("manual build = (%q, %q), want (%q, %q)", gotExec, gotArgs, "custom-go", wantGoTest)
		}
	})

	t.Run("orchestrion-binary", func(t *testing.T) {
		gotExec, gotArgs := fixtureBuildCommand("custom-go", "/bin/orchestrion", "count", binaryPath, true)
		wantArgs := append([]string{"go"}, wantGoTest...)
		if gotExec != "/bin/orchestrion" || !slices.Equal(gotArgs, wantArgs) {
			t.Fatalf("orchestrion binary build = (%q, %q), want (%q, %q)", gotExec, gotArgs, "/bin/orchestrion", wantArgs)
		}
	})

	t.Run("orchestrion-fallback", func(t *testing.T) {
		gotExec, gotArgs := fixtureBuildCommand("custom-go", "", "atomic", binaryPath, true)
		wantArgs := []string{"run", "-mod=readonly", "github.com/DataDog/orchestrion", "go", "test", "-c", "-mod=readonly", "-o", binaryPath, "./app", "-cover", "-covermode=atomic", "-coverpkg", "./..."}
		if gotExec != "custom-go" || !slices.Equal(gotArgs, wantArgs) {
			t.Fatalf("orchestrion fallback build = (%q, %q), want (%q, %q)", gotExec, gotArgs, "custom-go", wantArgs)
		}
	})
}

func TestITRCoverageBackfillFixtureTestPackages(t *testing.T) {
	goCommand := fixtureGoCommand()
	goCache := goEnv(t, goCommand, "GOCACHE")
	goModCache := goEnv(t, goCommand, "GOMODCACHE")
	for _, mode := range []string{"manual", "orchestrion"} {
		t.Run(mode, func(t *testing.T) {
			fixtureDir := filepath.Join("..", "fixtures", "itrbackfill", mode)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, goCommand, "list", "-mod=readonly", "-f", "{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}", "./...")
			cmd.Dir = fixtureDir
			cmd.Env = isolatedFixtureEnv(t, "build", goCache, goModCache)
			cmd.WaitDelay = 10 * time.Second
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			output, err := cmd.Output()
			if err != nil {
				t.Fatalf("list fixture test packages (ctx=%v): %v\n%s", ctx.Err(), err, stderr.String())
			}
			packages := strings.Fields(string(output))
			if len(packages) != 1 || !strings.HasSuffix(packages[0], "/"+mode+"/app") {
				t.Fatalf("fixture test packages = %q, want only %s/app", packages, mode)
			}
		})
	}
}

func fixtureBuildCommand(goCommand, orchestrionPath, coverMode, binaryPath string, orchestrion bool) (string, []string) {
	args := []string{"test", "-c", "-mod=readonly", "-o", binaryPath, "./app",
		"-cover", "-covermode=" + coverMode, "-coverpkg", "./..."}
	if orchestrion {
		return orchtool.Command(orchestrionPath, goCommand, append([]string{"go"}, args...)...)
	}
	return goCommand, args
}

func buildFixture(t *testing.T, goCommand, fixtureDir, outDir, goCache, goModCache, coverMode string, orchestrion bool, orchestrionPath string) (string, error) {
	t.Helper()

	binaryName := "itrbackfill-" + coverMode + ".test"
	if runtime.GOOS == "windows" {
		binaryName += ".exe"
	}
	binaryPath, err := filepath.Abs(filepath.Join(outDir, binaryName))
	if err != nil {
		return "", err
	}
	executable, args := fixtureBuildCommand(goCommand, orchestrionPath, coverMode, binaryPath, orchestrion)
	if _, err := execFixtureCommand(t, fixtureDir, "build", "", goCache, goModCache, nil, false, 10*time.Minute, executable, args...); err != nil {
		return "", err
	}
	return binaryPath, nil
}

func execFixtureCommand(t *testing.T, dir, scenario, profile, goCache, goModCache string, extraEnv []string, expectFailure bool, timeout time.Duration, executable string, args ...string) (string, error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.WaitDelay = 10 * time.Second
	cmd.Dir = dir
	cmd.Env = isolatedFixtureEnv(t, scenario, goCache, goModCache)
	cmd.Env = append(cmd.Env, extraEnv...)

	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	err := cmd.Run()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return output.String(), fmt.Errorf("fixture command timed out after %s (%w): %s\n%s", timeout, err, strings.Join(cmd.Args, " "), output.String())
	}
	if ctx.Err() != nil {
		return output.String(), fmt.Errorf("fixture command canceled (%v, %w): %s\n%s", ctx.Err(), err, strings.Join(cmd.Args, " "), output.String())
	}
	if expectFailure {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); !ok || exitErr.ExitCode() != 1 {
			return output.String(), fmt.Errorf("fixture command exit = %v, want 1\n%s", err, output.String())
		}
	} else if err != nil {
		return output.String(), fmt.Errorf("fixture command failed: %w\n%s", err, output.String())
	}
	if profile != "" {
		if _, err := os.Stat(profile); err != nil {
			return output.String(), fmt.Errorf("expected coverprofile %s: %w\n%s", profile, err, output.String())
		}
	}
	return output.String(), nil
}

func runFixtureCommand(t *testing.T, dir, scenario, profile, goCache, goModCache string, extraEnv []string, expectFailure bool, timeout time.Duration, executable string, args ...string) string {
	t.Helper()

	output, err := execFixtureCommand(t, dir, scenario, profile, goCache, goModCache, extraEnv, expectFailure, timeout, executable, args...)
	if err != nil {
		t.Fatal(err)
	}
	return output
}

func isolatedFixtureEnv(t *testing.T, scenario, goCache, goModCache string) []string {
	t.Helper()

	tempRoot := t.TempDir()
	env := make([]string, 0, len(os.Environ())+18)
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		switch {
		case strings.HasPrefix(key, "DD_"), strings.HasPrefix(key, "OTEL_"), strings.HasPrefix(key, "CI"):
			continue
		case key == "HOME" && scenario != "build":
			continue
		}
		switch key {
		case "GOFLAGS", "GOWORK", "XDG_CACHE_HOME", "GOCACHE", "GOMODCACHE", "GOCOVERDIR":
			continue
		}
		env = append(env, item)
	}

	if goModCache == "" {
		goModCache = goEnv(t, fixtureGoCommand(), "GOMODCACHE")
	}
	if goCache == "" {
		goCache = filepath.Join(tempRoot, "gocache")
	}

	env = append(env,
		"DD_ITR_BACKFILL_FIXTURE=1",
		"DD_ITR_BACKFILL_SCENARIO="+scenario,
		"DD_SERVICE=itr-backfill-"+scenario,
		"DD_ENV=itr-backfill-"+scenario,
		"XDG_CACHE_HOME="+filepath.Join(tempRoot, "xdg"),
		"GOCACHE="+goCache,
		"GOMODCACHE="+goModCache,
		"GOWORK=off",
		"GOFLAGS= ",
	)
	if scenario != "build" {
		env = append(env, "HOME="+filepath.Join(tempRoot, "home"))
	}
	return env
}

func TestIsolatedFixtureEnvStripsGOCOVERDIR(t *testing.T) {
	t.Setenv("GOCOVERDIR", t.TempDir())
	if envHasKey(isolatedFixtureEnv(t, "build", "/tmp/gocache", "/tmp/gomodcache"), "GOCOVERDIR") {
		t.Fatal("fixture environment contains GOCOVERDIR")
	}
}

func TestIsolatedFixtureEnvPreservesHomeForBuild(t *testing.T) {
	hostHome := t.TempDir()
	t.Setenv("HOME", hostHome)

	buildHome, ok := envValue(isolatedFixtureEnv(t, "build", "/tmp/gocache", "/tmp/gomodcache"), "HOME")
	if !ok || buildHome != hostHome {
		t.Fatalf("build HOME = (%q, %v), want (%q, true)", buildHome, ok, hostHome)
	}

	runHome, ok := envValue(isolatedFixtureEnv(t, "manual-count", "/tmp/gocache", "/tmp/gomodcache"), "HOME")
	if !ok || runHome == hostHome || runHome == "" {
		t.Fatalf("scenario HOME = (%q, %v), want isolated non-empty path != %q", runHome, ok, hostHome)
	}

	writeEnv := exec.Command(fixtureGoCommand(), "env", "-w", "GOFLAGS=-race")
	writeEnv.Env = append(os.Environ(), "HOME="+hostHome, "XDG_CONFIG_HOME="+filepath.Join(hostHome, ".config"), "GOENV=")
	if out, err := writeEnv.CombinedOutput(); err != nil {
		t.Fatalf("go env -w GOFLAGS=-race failed: %v\n%s", err, out)
	}
	readEnv := exec.Command(fixtureGoCommand(), "env", "GOFLAGS")
	readEnv.Env = append(isolatedFixtureEnv(t, "build", "/tmp/gocache", "/tmp/gomodcache"), "XDG_CONFIG_HOME="+filepath.Join(hostHome, ".config"), "GOENV=")
	out, err := readEnv.CombinedOutput()
	if err != nil {
		t.Fatalf("go env GOFLAGS failed: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "" {
		t.Fatalf("build GOFLAGS = %q, want empty (saved go env -w GOFLAGS must not leak)", got)
	}
}

func envValue(env []string, key string) (string, bool) {
	prefix := key + "="
	for _, item := range env {
		if value, ok := strings.CutPrefix(item, prefix); ok {
			return value, true
		}
	}
	return "", false
}

func envHasKey(env []string, key string) bool {
	_, ok := envValue(env, key)
	return ok
}

func goEnv(t *testing.T, goCommand, name string) string {
	t.Helper()

	output, err := exec.Command(goCommand, "env", name).Output()
	if err != nil {
		t.Fatalf("%s env %s failed: %v", goCommand, name, err)
	}
	return strings.TrimSpace(string(output))
}

func assertProfileMode(t *testing.T, profile, wantMode string) {
	t.Helper()

	file, err := os.Open(profile)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	var header string
	for scanner.Scan() {
		if header = scanner.Text(); strings.TrimSpace(header) != "" {
			break
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if header != "mode: "+wantMode {
		t.Fatalf("profile header = %q, want %q", header, "mode: "+wantMode)
	}
}

func assertProfileContainsPositiveCounts(t *testing.T, profile string, pathContains ...string) {
	t.Helper()

	if len(pathContains) == 0 {
		t.Fatalf("expected at least one profile path assertion for %s", profile)
	}

	file, err := os.Open(profile)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	found := make(map[string]bool, len(pathContains))
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		if strings.TrimSpace(scanner.Text()) != "" {
			break
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	for scanner.Scan() {
		line := scanner.Text()
		slashedLine := filepath.ToSlash(line)
		for _, path := range pathContains {
			if found[path] || !strings.Contains(slashedLine, path) {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) < 3 {
				continue
			}
			count, err := strconv.Atoi(fields[2])
			if err == nil && count > 0 {
				found[path] = true
			}
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	missing := make([]string, 0, len(pathContains))
	for _, path := range pathContains {
		if !found[path] {
			missing = append(missing, path)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("expected %s to contain a positive count for %s", profile, strings.Join(missing, ", "))
	}
}

func assertOrchestrionFixtureDoesNotUseManualRunM(t *testing.T, fixtureDir string) {
	t.Helper()

	err := filepath.WalkDir(fixtureDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || filepath.Ext(path) != ".go" {
			return err
		}
		contents, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		source := string(contents)
		if strings.Contains(source, "gotesting.RunM") {
			t.Fatalf("Orchestrion fixture must use testing.M.Run instrumentation, not gotesting.RunM: %s", path)
		}
		if filepath.Base(path) != "orchestrion.tool.go" &&
			strings.Contains(source, "\"github.com/DataDog/dd-trace-go/v2/internal/civisibility/integrations/gotesting\"") {
			t.Fatalf("Orchestrion runtime fixture files must not import gotesting directly: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
