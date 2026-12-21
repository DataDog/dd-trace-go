// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package crashtracker

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
)

// A helper in a new PID namespace must not get Pdeathsig from the test owner.
// Go sends Pdeathsig to such a child before exec, and gVisor delivers it.
func TestPrepareTestProcessSkipsPdeathsigInNewPIDNamespace(t *testing.T) {
	if os.Getenv(testProcessOwnerEnv) != "" {
		t.Skip("owner env is set, so prepareTestProcess returns before it sets Pdeathsig")
	}
	cmd := exec.Command(os.Args[0])
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Cloneflags: syscall.CLONE_NEWPID}
	if _, err := prepareTestProcess(t, cmd); err != nil {
		t.Fatal(err)
	}
	if got := cmd.SysProcAttr.Pdeathsig; got != 0 {
		t.Fatalf("Pdeathsig = %v for a new PID namespace, want 0", got)
	}
}

// Control case: a helper in the test's own PID namespace keeps Pdeathsig.
func TestPrepareTestProcessSetsPdeathsigOutsidePIDNamespace(t *testing.T) {
	if os.Getenv(testProcessOwnerEnv) != "" {
		t.Skip("owner env is set, so prepareTestProcess returns before it sets Pdeathsig")
	}
	cmd := exec.Command(os.Args[0])
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if _, err := prepareTestProcess(t, cmd); err != nil {
		t.Fatal(err)
	}
	if got := cmd.SysProcAttr.Pdeathsig; got != syscall.SIGKILL {
		t.Fatalf("Pdeathsig = %v outside a new PID namespace, want SIGKILL", got)
	}
}
