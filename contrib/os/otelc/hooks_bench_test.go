// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package otelc

import (
	"os"
	"testing"

	"go.opentelemetry.io/otelc/pkg/hook"
)

type noopHookContext struct {
	hook.HookContext
}

func (*noopHookContext) GetData() any { return nil }

var (
	afterOpenFile     = AfterOpenFile
	afterStartProcess = AfterStartProcess
)

func BenchmarkAfterOpenFile_AppSecOff(b *testing.B) {
	var ctx hook.HookContext = &noopHookContext{}
	var file *os.File
	var err error
	b.ReportAllocs()
	for b.Loop() {
		afterOpenFile(ctx, file, err)
	}
}

func BenchmarkAfterStartProcess_AppSecOff(b *testing.B) {
	var ctx hook.HookContext = &noopHookContext{}
	var proc *os.Process
	var err error
	b.ReportAllocs()
	for b.Loop() {
		afterStartProcess(ctx, proc, err)
	}
}
