// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package subtests

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/constants"
	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/integrations"
	gotesting "github.com/DataDog/dd-trace-go/v2/internal/civisibility/integrations/gotesting"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
)

// subtestMatrixStressEnv enables a repeated-run stress mode that invokes every scenario
// N times under the race detector to surface scheduling-sensitive bugs.  Set to a
// positive integer to activate; leave unset or 0 for normal operation.
const subtestMatrixStressEnv = "SUBTEST_MATRIX_STRESS"

const (
	subtestScenarioEnv = "SUBTEST_MATRIX_SCENARIO"
)

// TestMain forces subtest-specific features on and orchestrates scenario subprocesses so this suite exercises the flag-enabled paths.
func TestMain(m *testing.M) {
	if reason, ok := integrations.LookupProcessRetryChildTransport(constants.CIVisibilityInternalRetryProcessReason); ok && reason == "quarantined_race" {
		// A quarantined subtree child must reach RunM before this package's scenario
		// harness initializes another mock session. Ordinary process retries retain
		// the harness so their descendant spans keep the existing behavior.
		os.Exit(gotesting.RunM(m))
	}
	prevDD, hadDD := os.LookupEnv(constants.CIVisibilitySubtestFeaturesEnabled)

	if scenario := os.Getenv(subtestScenarioEnv); scenario != "" {
		code := runMatrixScenario(m, scenario)
		restoreEnv(constants.CIVisibilitySubtestFeaturesEnabled, prevDD, hadDD)
		os.Exit(code)
	}

	stressN := 0
	if v := os.Getenv(subtestMatrixStressEnv); v != "" {
		n, err := strconv.Atoi(v)
		if err == nil && n > 0 {
			stressN = n
		}
	}

	for _, scenario := range matrixScenarioNames() {
		runCount := 1
		if stressN > 0 {
			runCount = stressN
			fmt.Printf("\n**** [STRESS MODE: scenario %s will run %d times]\n", scenario, stressN)
		}

		for run := 1; run <= runCount; run++ {
			const maxInitRetries = 2
			for attempt := 0; ; attempt++ {
				cmd := exec.Command(os.Args[0], scenarioArgs(os.Args[1:])...)
				var buffer bytes.Buffer
				cmd.Stdout = &buffer
				cmd.Stderr = &buffer
				if log.DebugEnabled() {
					cmd.Stdout = os.Stdout
					cmd.Stderr = os.Stderr
				}
				cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%s", subtestScenarioEnv, scenario))

				if stressN > 0 {
					fmt.Printf("\n**** [RUNNING SUBTEST SCENARIO: %s (run %d/%d)]\n", scenario, run, stressN)
				} else {
					fmt.Printf("\n**** [RUNNING SUBTEST SCENARIO: %s]\n", scenario)
				}
				err := cmd.Run()
				if err == nil {
					if stressN > 0 {
						fmt.Printf("**** [SCENARIO %s RUN %d/%d COMPLETED]\n", scenario, run, stressN)
					} else {
						fmt.Printf("**** [SCENARIO %s COMPLETED]\n", scenario)
					}
					break
				}

				exitErr, ok := err.(*exec.ExitError)
				if !ok {
					fmt.Printf("failed to run scenario %s: %v\n", scenario, err)
					restoreEnv(constants.CIVisibilitySubtestFeaturesEnabled, prevDD, hadDD)
					os.Exit(1)
				}

				// scenarioInitFailureExitCode means CI Visibility features were not initialised
				// (transient settings/management fetch failure).  Retry up to maxInitRetries times
				// so a genuine one-shot network hiccup doesn't fail the whole test suite.
				if exitErr.ExitCode() == scenarioInitFailureExitCode && attempt < maxInitRetries {
					fmt.Printf("**** [SCENARIO %s INIT FAILURE (attempt %d/%d), retrying]\n", scenario, attempt+1, maxInitRetries)
					fmt.Printf("**** [SCENARIO %s OUTPUT]\n%s\n", scenario, buffer.String())
					continue
				}

				if stressN > 0 {
					fmt.Printf("\n**** [SCENARIO %s FAILED ON RUN %d/%d WITH EXIT CODE: %d]\n", scenario, run, stressN, exitErr.ExitCode())
				} else {
					fmt.Printf("\n**** [SCENARIO %s FAILED WITH EXIT CODE: %d]\n", scenario, exitErr.ExitCode())
				}
				fmt.Printf("**** [SCENARIO %s OUTPUT]\n%s\n", scenario, buffer.String())
				restoreEnv(constants.CIVisibilitySubtestFeaturesEnabled, prevDD, hadDD)
				os.Exit(exitErr.ExitCode())
			}
		}
	}

	code := m.Run()

	restoreEnv(constants.CIVisibilitySubtestFeaturesEnabled, prevDD, hadDD)

	os.Exit(code)
}

// scenarioArgs derives a scenario subprocess's arguments from the parent's. It
// runs each scenario exactly once (-test.count=1) and drops the test-selection
// flags (-run, -skip), because every scenario validates spans from the full
// fixture set. gotestsum --rerun-fails reruns all packages with a -test.run
// filter for another package's failed test; forwarding it would select no
// fixture here and fail every scenario.
func scenarioArgs(args []string) []string {
	out := make([]string, 0, len(args)+1)
	for idx := 0; idx < len(args); idx++ {
		arg := args[idx]
		if droppedScenarioFlag(arg) {
			idx++ // Also drop the flag's value, passed as the next argument.
			continue
		}
		if name, _, ok := strings.Cut(arg, "="); ok && droppedScenarioFlag(name) {
			continue
		}
		out = append(out, arg)
	}
	return append(out, "-test.count=1")
}

// droppedScenarioFlag reports whether scenarioArgs removes the named flag.
func droppedScenarioFlag(name string) bool {
	switch name {
	case "-count", "-test.count", "-run", "-test.run", "-skip", "-test.skip":
		return true
	}
	return false
}

// TestScenarioArgs is a pure function test, so it is safe to run both in the
// parent process and inside every scenario subprocess.
func TestScenarioArgs(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "no args",
			args: nil,
			want: []string{"-test.count=1"},
		},
		{
			name: "gotestsum rerun filter",
			args: []string{"-test.paniconexit0", "-test.shuffle=on", "-test.timeout=30m0s", "-test.run=^TestCleanupFatalRetryPasses$", "-test.count=1"},
			want: []string{"-test.paniconexit0", "-test.shuffle=on", "-test.timeout=30m0s", "-test.count=1"},
		},
		{
			name: "test.run with separate value",
			args: []string{"-test.run", "^X$", "-test.v=true"},
			want: []string{"-test.v=true", "-test.count=1"},
		},
		{
			name: "run with equals",
			args: []string{"-run=X", "-test.v=true"},
			want: []string{"-test.v=true", "-test.count=1"},
		},
		{
			name: "test.skip with equals",
			args: []string{"-test.skip=Y", "-test.v=true"},
			want: []string{"-test.v=true", "-test.count=1"},
		},
		{
			name: "skip with separate value",
			args: []string{"-skip", "Y", "-test.v=true"},
			want: []string{"-test.v=true", "-test.count=1"},
		},
		{
			name: "count with equals",
			args: []string{"-count=5", "-test.v=true"},
			want: []string{"-test.v=true", "-test.count=1"},
		},
		{
			name: "test.count with separate value",
			args: []string{"-test.count", "5", "-test.v=true"},
			want: []string{"-test.v=true", "-test.count=1"},
		},
		{
			name: "unrelated flags preserved in order",
			args: []string{"-test.coverprofile=/tmp/cover.out", "-test.run=^X$", "-test.shuffle=on", "-test.skip", "Y", "-test.timeout=30m0s", "-test.paniconexit0"},
			want: []string{"-test.coverprofile=/tmp/cover.out", "-test.shuffle=on", "-test.timeout=30m0s", "-test.paniconexit0", "-test.count=1"},
		},
		{
			name: "dangling flag without value",
			args: []string{"-test.v=true", "-test.run"},
			want: []string{"-test.v=true", "-test.count=1"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, scenarioArgs(tc.args))
		})
	}
}

func restoreEnv(key, value string, had bool) {
	if !had {
		if err := os.Unsetenv(key); err != nil {
			panic(err)
		}
		return
	}
	if err := os.Setenv(key, value); err != nil {
		panic(err)
	}
}
