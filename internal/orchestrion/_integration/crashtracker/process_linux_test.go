// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//generator:ignore-build-constraint
//go:build linux

package crashtracker

import (
	"os/exec"
	"runtime"
	"syscall"
	"testing"
)

func init() {
	setLinuxParentDeathSignal = func(t *testing.T, cmd *exec.Cmd) {
		t.Helper()
		// Linux delivers Pdeathsig when the spawning OS thread exits.
		runtime.LockOSThread()
		t.Cleanup(runtime.UnlockOSThread)
		cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
	}
}
