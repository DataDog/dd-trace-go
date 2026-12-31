// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

// Package testenv keeps tests independent of the Datadog settings in the
// environment of the process that runs them.
//
// A CI job or a developer shell can export settings such as DD_ENV or
// DD_API_KEY. The tracer reads them, so a test that checks a default value
// fails when they are set. Such a test calls Unset or UnsetCI first. When most
// tests of a package depend on these settings, its TestMain calls ClearCI.
package testenv

import (
	"os"
	"testing"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion"
	"github.com/DataDog/dd-trace-go/v2/internal/otelc"
)

// CIKeys lists the variables that Datadog Test Optimization exports for the
// whole CI job, for example through datadog/test-visibility-github-action.
var CIKeys = []string{
	"DD_API_KEY",
	"DD_CIVISIBILITY_AGENTLESS_ENABLED",
	"DD_CIVISIBILITY_AUTO_INSTRUMENTATION_PROVIDER",
	"DD_CIVISIBILITY_ENABLED",
	"DD_ENV",
	"DD_SITE",
}

// Unset removes keys from the environment until tb ends. Then it restores
// their earlier values. Like tb.Setenv, it cannot be used in parallel tests.
func Unset(tb testing.TB, keys ...string) {
	tb.Helper()
	for _, key := range keys {
		// Setenv registers the cleanup that restores the earlier value.
		tb.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			tb.Fatalf("testenv: unset %s: %v", key, err)
		}
	}
}

// UnsetCI removes the CIKeys from the environment until tb ends.
func UnsetCI(tb testing.TB) {
	tb.Helper()
	Unset(tb, CIKeys...)
}

// ClearCI removes the CIKeys from the environment of the whole test binary.
// Call it from TestMain, before m.Run. It does not restore the values.
//
// In a test binary built with Orchestrion or otelc, ClearCI does nothing.
// There, the instrumented m.Run reads DD_CIVISIBILITY_ENABLED to report the
// tests to Test Optimization. Without that variable, a run that passes reports
// no results.
func ClearCI() {
	if instrumented() {
		return
	}
	for _, key := range CIKeys {
		if err := os.Unsetenv(key); err != nil {
			panic("testenv: unset " + key + ": " + err.Error())
		}
	}
}

// instrumented reports whether Orchestrion or otelc built the test binary.
func instrumented() bool {
	return orchestrion.Enabled() || otelc.Enabled()
}
