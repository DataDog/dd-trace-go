// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Command profiler-autostart checks the rule that starts the profiler in a
// package main, which the integration harness never builds. It imports nothing
// from dd-trace-go, so a profile only reaches an agent when the build injected
// the profiler start and stop.
//
//	# no profile is uploaded: nothing starts the profiler
//	DD_PROFILING_ENABLED=true DD_PROFILING_FLUSH_ON_EXIT=true go run ./profiler-autostart
//
//	# one profile is uploaded when main returns
//	DD_PROFILING_ENABLED=true DD_PROFILING_FLUSH_ON_EXIT=true otelc go run ./profiler-autostart
package main

import (
	"fmt"
	"log"
	"os"
)

// A declaration and a local named like packages the rule imports must not
// break the build.
var profiler = "profiler-autostart"

func main() {
	env := os.Args[0]
	log.SetFlags(0)
	log.Printf("%s: running %s", profiler, env)

	// The injected `defer profiler.Stop()` uploads the profile, so main has to
	// return normally. os.Exit here would skip it.
	fmt.Fprintln(os.Stderr, "profiler-autostart: done")
}
