// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

// Package goruntimetest provides test helpers that work around bugs in the
// Go runtime.
package goruntimetest

import (
	"go/version"
	"runtime"
	"strings"
	"testing"
)

// SkipIfWindowsExceptionRecoveryBroken skips t on windows/amd64 when the Go
// runtime has bug https://github.com/golang/go/issues/81238. On those
// versions, recovering a panic from a hardware exception, such as a nil
// pointer dereference, can corrupt the Go heap and crash the test binary.
// Go 1.26.13 and Go 1.27.6 fix the bug.
//
// Remove this helper and its callers when the oldest Go version that CI
// tests on Windows includes the fix.
func SkipIfWindowsExceptionRecoveryBroken(t testing.TB) {
	t.Helper()
	if windowsExceptionRecoveryBroken(runtime.GOOS, runtime.GOARCH, runtime.Version()) {
		t.Skipf("skipping on %s/%s with %s: recovering a nil pointer dereference can corrupt the heap, see https://github.com/golang/go/issues/81238", runtime.GOOS, runtime.GOARCH, runtime.Version())
	}
}

// windowsExceptionRecoveryBroken reports whether goos, goarch and goVersion,
// a runtime.Version string, describe a toolchain with golang/go#81238.
// Development and unparseable versions report false.
func windowsExceptionRecoveryBroken(goos, goarch, goVersion string) bool {
	if goos != "windows" || goarch != "amd64" {
		return false
	}
	// runtime.Version can append GOEXPERIMENT settings, as in "go1.26.1 X:foo".
	goVersion, _, _ = strings.Cut(goVersion, " ")
	if !version.IsValid(goVersion) {
		return false
	}
	switch version.Lang(goVersion) {
	case "go1.26":
		return version.Compare(goVersion, "go1.26.13") < 0
	case "go1.27":
		return version.Compare(goVersion, "go1.27.6") < 0
	}
	return version.Compare(goVersion, "go1.26") < 0
}
