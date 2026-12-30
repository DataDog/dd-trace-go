// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//generator:ignore-build-constraint
//go:build windows

package crashtracker

import (
	"os/exec"
	"sync"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

var windowsCommandCreationTimes sync.Map

func init() {
	configureCrashtrackerCommand = func(_ *testing.T, cmd *exec.Cmd) {
		cmd.Cancel = func() error {
			if created, ok := windowsCommandCreationTimes.Load(cmd); ok {
				killWindowsProcessTree(uint32(cmd.Process.Pid), created.(int64))
			}
			return cmd.Process.Kill()
		}
	}
	containCrashtrackerCommand = func(t *testing.T, cmd *exec.Cmd) {
		t.Helper()
		t.Cleanup(func() { windowsCommandCreationTimes.Delete(cmd) })
		proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(cmd.Process.Pid))
		if err != nil {
			return
		}
		defer windows.CloseHandle(proc)
		var creation, exit, kernel, user windows.Filetime
		if err := windows.GetProcessTimes(proc, &creation, &exit, &kernel, &user); err == nil {
			windowsCommandCreationTimes.Store(cmd, creation.Nanoseconds())
		}
		job, err := windows.CreateJobObject(nil, nil)
		if err != nil {
			return
		}
		limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
		limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
		if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
			_ = windows.CloseHandle(job)
			return
		}
		if err := windows.AssignProcessToJobObject(job, proc); err != nil {
			_ = windows.CloseHandle(job)
			return
		}
		t.Cleanup(func() {
			_ = windows.TerminateJobObject(job, 1)
			_ = windows.CloseHandle(job)
		})
	}
}

func killWindowsProcessTree(rootPID uint32, rootCreated int64) {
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
