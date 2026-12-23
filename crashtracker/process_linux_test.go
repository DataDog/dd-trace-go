// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package crashtracker

import (
	"os/exec"
	"runtime"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func retainTestProcessOwner(t *testing.T, cmd *exec.Cmd) bool {
	t.Helper()
	// Pdeathsig follows the thread that forks the helper, so keep it locked.
	runtime.LockOSThread()
	t.Cleanup(runtime.UnlockOSThread)
	if cmd.SysProcAttr.Cloneflags&syscall.CLONE_NEWPID != 0 {
		// Go sends Pdeathsig at once in a new PID namespace, and gVisor
		// delivers it. The helper sets it itself instead.
		return false
	}
	// Also set by setHelperParentDeathSignal, since nested helpers skip this.
	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
	return true
}

// SetSelfParentDeathSignal sets Pdeathsig to SIGKILL on the calling process.
func SetSelfParentDeathSignal() error {
	return unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(unix.SIGKILL), 0, 0, 0)
}
