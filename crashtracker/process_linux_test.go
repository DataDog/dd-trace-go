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
	// Linux sends Pdeathsig when the calling thread exits. Keep the lock
	// even when the helper sets Pdeathsig on itself, because the signal
	// still follows the thread that forked it.
	runtime.LockOSThread()
	t.Cleanup(runtime.UnlockOSThread)
	if cmd.SysProcAttr.Cloneflags&syscall.CLONE_NEWPID != 0 {
		// In a new PID namespace, getppid() is 0 in the child. Go's fork
		// code then takes the parent for dead and sends Pdeathsig to the
		// child before exec. Linux drops that signal for a namespace init,
		// but gVisor delivers it. The helper must call SetSelfParentDeathSignal
		// instead. The namespaced helper also cannot see the owner's PID.
		return false
	}
	// Duplicates setHelperParentDeathSignal on purpose: nested helpers skip
	// prepareTestProcess, so this or that one must always run.
	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
	return true
}

// SetSelfParentDeathSignal asks the kernel to send SIGKILL to this process
// when the thread that started it exits. A helper in a new PID namespace
// calls it first, because retainTestProcessOwner cannot set Pdeathsig for it.
// If the parent already died, nothing signals the helper. Its own deadline
// and the owner's process-group cleanup cover that case.
func SetSelfParentDeathSignal() error {
	return unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(unix.SIGKILL), 0, 0, 0)
}
