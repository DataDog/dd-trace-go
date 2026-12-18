// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package goruntimetest

import "testing"

func TestWindowsExceptionRecoveryBroken(t *testing.T) {
	cases := []struct {
		name      string
		goos      string
		goarch    string
		goVersion string
		want      bool
	}{
		{"go1.25 latest", "windows", "amd64", "go1.25.9", true},
		{"go1.24", "windows", "amd64", "go1.24.0", true},
		{"go1.26.0", "windows", "amd64", "go1.26.0", true},
		{"go1.26 minor only", "windows", "amd64", "go1.26", true},
		{"go1.26 release candidate", "windows", "amd64", "go1.26rc1", true},
		{"go1.26.12", "windows", "amd64", "go1.26.12", true},
		{"go1.26.13", "windows", "amd64", "go1.26.13", false},
		{"go1.26.14", "windows", "amd64", "go1.26.14", false},
		{"go1.27.0", "windows", "amd64", "go1.27.0", true},
		{"go1.27 release candidate", "windows", "amd64", "go1.27rc2", true},
		{"go1.27.5", "windows", "amd64", "go1.27.5", true},
		{"go1.27.6", "windows", "amd64", "go1.27.6", false},
		{"go1.27.7", "windows", "amd64", "go1.27.7", false},
		{"go1.28.0", "windows", "amd64", "go1.28.0", false},
		{"go1.28 release candidate", "windows", "amd64", "go1.28rc1", false},
		{"go2", "windows", "amd64", "go2.0.0", false},
		{"experiment suffix affected", "windows", "amd64", "go1.27.5 X:jsonv2", true},
		{"experiment suffix fixed", "windows", "amd64", "go1.27.6 X:jsonv2", false},
		{"custom suffix affected", "windows", "amd64", "go1.26.12-corp", true},
		{"devel", "windows", "amd64", "devel go1.28-abc1234 Tue Jul 22 15:00:00 2026 +0000", false},
		{"empty", "windows", "amd64", "", false},
		{"unparseable", "windows", "amd64", "weird", false},
		{"windows arm64", "windows", "arm64", "go1.26.0", false},
		{"windows 386", "windows", "386", "go1.26.0", false},
		{"linux amd64", "linux", "amd64", "go1.26.0", false},
		{"darwin arm64", "darwin", "arm64", "go1.26.0", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := windowsExceptionRecoveryBroken(tc.goos, tc.goarch, tc.goVersion)
			if got != tc.want {
				t.Errorf("windowsExceptionRecoveryBroken(%q, %q, %q) = %v, want %v", tc.goos, tc.goarch, tc.goVersion, got, tc.want)
			}
		})
	}
}
