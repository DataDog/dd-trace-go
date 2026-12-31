// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package app

import (
	"os"
	"testing"

	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/integrations/gotesting"
	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/integrations/gotesting/fixtures/itrbackfill/internal/fuzzfixture"
	"github.com/DataDog/dd-trace-go/v2/internal/testenv"
)

func TestMain(m *testing.M) {
	if os.Getenv("DD_FUZZ_EXAMPLE_MODE") == "" {
		// A plain run must not start a CI Visibility session, so the CI
		// settings of the job must not turn on the fuzz instrumentation. Not
		// ClearCI: it keeps the settings in an instrumented binary.
		for _, key := range testenv.CIKeys {
			if err := os.Unsetenv(key); err != nil {
				panic("fuzzexample: unset " + key + ": " + err.Error())
			}
		}
		os.Exit(m.Run())
	}
	run := func() int { return gotesting.RunM(m) }
	if fuzzfixture.IsFuzzWorker() {
		os.Exit(run())
	}
	switch os.Getenv("DD_FUZZ_EXAMPLE_SCENARIO") {
	case "corpus-child":
		exitCode := run()
		reportCorpusMemory()
		os.Exit(exitCode)
	case "fatal-child", "lifecycle-child":
		os.Exit(run())
	}
	os.Exit(fuzzfixture.Run(os.Getenv("DD_FUZZ_EXAMPLE_SCENARIO"), os.Getenv("DD_FUZZ_EXAMPLE_MODE"), run, FuzzManagedSeeds, &nativeParityRuns, managedCombinedSeedRuns[:]))
}
