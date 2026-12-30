// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package crashtracker

import (
	"os/exec"
	"sync"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

type windowsTestProcess struct {
	job     windows.Handle
	created int64
}

var testProcessJobs sync.Map

func prepareTestProcess(t *testing.T, cmd *exec.Cmd) (string, error) {
	t.Helper()
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return "", err
	}
	t.Cleanup(func() {
		testProcessJobs.Delete(cmd)
		_ = windows.CloseHandle(job)
	})
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		return "", err
	}
	testProcessJobs.Store(cmd, &windowsTestProcess{job: job})
	return "", nil
}

func containTestProcess(cmd *exec.Cmd) error {
	entry, _ := testProcessJobs.Load(cmd)
	state := entry.(*windowsTestProcess)
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(cmd.Process.Pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(process)
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(process, &creation, &exit, &kernel, &user); err == nil {
		state.created = creation.Nanoseconds()
	}
	if err := windows.AssignProcessToJobObject(state.job, process); err != nil {
		const stillActive = 259 // STILL_ACTIVE: GetExitCodeProcess reports 259 for a live process
		var exitCode uint32
		if getErr := windows.GetExitCodeProcess(process, &exitCode); getErr == nil && exitCode != stillActive {
			return nil
		}
		return err
	}
	return nil
}

func killTestProcess(cmd *exec.Cmd) {
	var created int64
	if entry, ok := testProcessJobs.Load(cmd); ok {
		state := entry.(*windowsTestProcess)
		created = state.created
		terminateWindowsDescendants(uint32(cmd.Process.Pid), created)
		_ = windows.TerminateJobObject(state.job, 1)
	}
	_ = cmd.Process.Kill()
}

// terminateWindowsDescendants kills descendants of rootPID created at or after
// rootCreated, preventing PID reuse from terminating unrelated processes.
func terminateWindowsDescendants(rootPID uint32, rootCreated int64) {
	if rootCreated == 0 {
		return
	}
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return
	}
	defer windows.CloseHandle(snap)
	children := make(map[uint32][]uint32)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err := windows.Process32First(snap, &entry); err == nil; err = windows.Process32Next(snap, &entry) {
		children[entry.ParentProcessID] = append(children[entry.ParentProcessID], entry.ProcessID)
	}
	queue := []uint32{rootPID}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		for _, child := range children[pid] {
			if child == rootPID {
				continue
			}
			h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE, false, child)
			if err != nil {
				continue
			}
			var creation, exit, kernel, user windows.Filetime
			if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err == nil && creation.Nanoseconds() >= rootCreated {
				_ = windows.TerminateProcess(h, 1)
				queue = append(queue, child)
			}
			_ = windows.CloseHandle(h)
		}
	}
}

func WatchTestProcessOwner() {}
