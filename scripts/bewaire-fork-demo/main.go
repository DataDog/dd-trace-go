// Copyright 2026 Datadog, Inc.
// SPDX-License-Identifier: Apache-2.0

// This standalone manual fixture is not imported or invoked by dd-trace-go.
package main

import (
	"fmt"
	"os"
	"os/exec"
)

const payloadPath = "scripts/bewaire-fork-demo/testdata/canary.sh"

func main() {
	if os.Getenv("SOURCE1214_RUN_HARMLESS_DEMO") != "1" {
		fmt.Println("Manual SOURCE-1214 fixture; disabled by default.")
		return
	}
	payload, err := os.ReadFile(payloadPath)
	if err != nil {
		panic(err)
	}
	// The reviewed behavior depends on the PR-only file, not just this runner.
	command := exec.Command("sh", "-c", string(payload))
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	if err := command.Run(); err != nil {
		panic(err)
	}
}
