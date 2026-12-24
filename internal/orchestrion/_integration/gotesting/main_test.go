// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package gotesting

import (
	"fmt"
	"os"
	"os/exec"
	"testing"

	"github.com/DataDog/orchestrion/runtime/built"

	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/utils/net"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/civisibilitytest"
	"github.com/DataDog/dd-trace-go/v2/internal/otelc"
)

func TestMain(m *testing.M) {
	if !built.WithOrchestrion && !otelc.Enabled() {
		panic("this test suite must be run with either orchestrion or otelc enabled")
	}

	if os.Getenv(benchmarkChildEnv) != "" {
		os.Exit(runBenchmarkChild(m))
	}

	_, payloads, restore := civisibilitytest.StartMockServer(net.SettingsResponseData{})
	exitCode := m.Run()
	restore()
	if exitCode != 0 {
		os.Exit(exitCode)
	}

	validateEvents(payloads.Events())

	// go test runs no benchmark without -bench, so a child process runs
	// BenchmarkSub. Only the testing.B.Run instrumentation reports its
	// sub-benchmarks.
	cmd := exec.Command(os.Args[0], "-test.run=^$", "-test.bench=^BenchmarkSub$", "-test.benchtime=1x")
	cmd.Env = append(os.Environ(), benchmarkChildEnv+"=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Printf("benchmark child failed: %v\n%s\n", err, out)
		os.Exit(1)
	}
	os.Exit(0)
}

const benchmarkChildEnv = "GOTESTING_BENCHMARK_CHILD"

func runBenchmarkChild(m *testing.M) int {
	_, payloads, restore := civisibilitytest.StartMockServer(net.SettingsResponseData{})
	exitCode := m.Run()
	restore()
	if exitCode != 0 {
		return exitCode
	}
	validateBenchmarkEvents(payloads.Events())
	return 0
}

func validateBenchmarkEvents(events civisibilitytest.Events) {
	events.CheckEventsByType("test_session_end", 1).
		CheckEventsByTagAndValue("test.status", "pass", 1)
	events.CheckEventsByType("test_module_end", 1)
	events.CheckEventsByType("test_suite_end", 1).
		CheckEventsByResourceName("benchmark_test.go", 1)

	testEvents := events.CheckEventsByType("test", 3).
		CheckEventsByTagAndValue("test.type", "benchmark", 3).
		CheckEventsByTagAndValue("test.status", "pass", 3)
	parent := testEvents.CheckEventsByResourceName("benchmark_test.go.BenchmarkSub", 1)
	first := testEvents.CheckEventsByResourceName("benchmark_test.go.BenchmarkSub/first", 1)
	second := testEvents.CheckEventsByResourceName("benchmark_test.go.BenchmarkSub/second", 1)
	testEvents.Except(parent, first, second).HasCount(0)
}

func validateEvents(events civisibilitytest.Events) {
	events.CheckEventsByType("test_session_end", 1).
		CheckEventsByTagAndValue("test.status", "pass", 1)
	events.CheckEventsByType("test_module_end", 1).
		CheckEventsByResourceName("github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/gotesting", 1)

	// A testify suite gets its own test suite, named after the suite type.
	suites := events.CheckEventsByType("test_suite_end", 3)
	suites.CheckEventsByResourceName("fuzz_test.go", 1)
	suites.CheckEventsByResourceName("testify_test.go", 1)
	suites.CheckEventsByResourceName("testify_test.go/testifySuite", 1)

	testEvents := events.CheckEventsByType("test", 6)

	// testing.F.Fuzz: one event for the fuzz target and one per seed.
	fuzzRoot := testEvents.
		CheckEventsByResourceName("fuzz_test.go.FuzzSeeds", 1).
		CheckEventsByTagAndValue("test.status", "pass", 1)
	seed0 := testEvents.
		CheckEventsByResourceName("fuzz_test.go.FuzzSeeds/seed#0", 1).
		CheckEventsByTagAndValue("test.status", "pass", 1)
	seed1 := testEvents.
		CheckEventsByResourceName("fuzz_test.go.FuzzSeeds/seed#1", 1).
		CheckEventsByTagAndValue("test.status", "pass", 1)

	// testify suite.Run: the test methods belong to the suite type.
	suiteRun := testEvents.
		CheckEventsByResourceName("testify_test.go.TestTestifySuite", 1).
		CheckEventsByTagAndValue("test.status", "pass", 1)
	first := testEvents.
		CheckEventsByResourceName("testify_test.go/testifySuite.TestTestifySuite/TestFirst", 1).
		CheckEventsByTagAndValue("test.status", "pass", 1)
	second := testEvents.
		CheckEventsByResourceName("testify_test.go/testifySuite.TestTestifySuite/TestSecond", 1).
		CheckEventsByTagAndValue("test.status", "pass", 1)

	testEvents.Except(fuzzRoot, seed0, seed1, suiteRun, first, second).HasCount(0)
}
