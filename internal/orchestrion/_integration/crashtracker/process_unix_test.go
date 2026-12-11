// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//generator:ignore-build-constraint
//go:build !windows

package crashtracker

import (
	"os/exec"
	"strconv"
	"syscall"
	"testing"
)

var setLinuxParentDeathSignal = func(*testing.T, *exec.Cmd) {}

func init() {
	configureCrashtrackerCommand = func(t *testing.T, cmd *exec.Cmd) {
		t.Helper()
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		setLinuxParentDeathSignal(t, cmd)
		cmd.Cancel = func() error {
			pid := cmd.Process.Pid
			// Kill direct children first so a detached application child (e.g. on
			// macOS) is still matched by PPID before its supervisor exits.
			_ = exec.Command("pkill", "-KILL", "-P", strconv.Itoa(pid)).Run() //nolint:gosec // Killing direct children of a timed-out test helper.
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			return cmd.Process.Kill()
		}
	}
}
