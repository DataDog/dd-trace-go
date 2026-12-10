// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package crashtracker

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const reapHelperEnv = "_CRASHTRACKER_REAP_HELPER"

// TestReapOrphanPreservesApplicationChild exercises waitidSiginfo's si_pid
// offset without requiring PID namespaces or root privileges.
func TestReapOrphanPreservesApplicationChild(t *testing.T) {
	switch os.Getenv(reapHelperEnv) {
	case "app":
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(17)
	case "orphan":
		os.Exit(0)
	}

	app := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestReapOrphanPreservesApplicationChild$") //nolint:gosec // Test re-executes its own binary.
	app.Env = append(os.Environ(), reapHelperEnv+"=app")
	appIn, err := app.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(); err != nil {
		_ = appIn.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = appIn.Close()
		_ = app.Wait()
	})

	orphan := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestReapOrphanPreservesApplicationChild$") //nolint:gosec // Test re-executes its own binary.
	orphan.Env = append(os.Environ(), reapHelperEnv+"=orphan")
	if err := orphan.Start(); err != nil {
		t.Fatal(err)
	}
	orphanPID := orphan.Process.Pid

	// Wait until the orphan becomes a zombie and is reaped by reapOrphan.
	deadline := time.Now().Add(5 * time.Second)
	reaped := false
	for time.Now().Before(deadline) {
		if reapOrphan(app.Process.Pid) {
			if errors.Is(unix.Kill(orphanPID, 0), unix.ESRCH) {
				reaped = true
				break
			}
		}
		time.Sleep(time.Millisecond)
	}
	if !reaped {
		t.Fatalf("reapOrphan did not reap orphan child PID %d", orphanPID)
	}

	// Let the application child exit and verify reapOrphan leaves it for Wait.
	if err := appIn.Close(); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	appExited := false
	for time.Now().Before(deadline) {
		var info waitidSiginfo
		err := unix.Waitid(unix.P_PID, app.Process.Pid, (*unix.Siginfo)(unsafe.Pointer(&info)), unix.WEXITED|unix.WNOWAIT|unix.WNOHANG, nil)
		if err == nil && int(info.pid) == app.Process.Pid {
			appExited = true
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !appExited {
		t.Fatalf("application child PID %d did not exit", app.Process.Pid)
	}
	if reapOrphan(app.Process.Pid) {
		t.Fatal("reapOrphan reaped the application child")
	}
	waitErr := app.Wait()
	if exit, ok := errors.AsType[*exec.ExitError](waitErr); !ok || exit.ExitCode() != 17 {
		t.Fatalf("app.Wait() = %v, want exit code 17", waitErr)
	}
}
