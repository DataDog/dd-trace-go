// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !windows

package crashtracker

import (
	"os"
	"path/filepath"
	"testing"
)

func TestShouldTeeStderr(t *testing.T) {
	for _, tt := range []struct {
		terminalMode     bool
		stderrIsTerminal bool
		want             bool
	}{
		{terminalMode: false, stderrIsTerminal: false, want: true},
		{terminalMode: true, stderrIsTerminal: false, want: false},
		{terminalMode: false, stderrIsTerminal: true, want: false},
		{terminalMode: true, stderrIsTerminal: true, want: false},
	} {
		if got := shouldTeeStderr(tt.terminalMode, tt.stderrIsTerminal); got != tt.want {
			t.Errorf("shouldTeeStderr(terminalMode=%v, stderrIsTerminal=%v) = %v, want %v", tt.terminalMode, tt.stderrIsTerminal, got, tt.want)
		}
	}
}

func TestOpenStderrSinkUsesOSStderr(t *testing.T) {
	path := filepath.Join(t.TempDir(), "custom-stderr")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	orig := os.Stderr
	os.Stderr = f
	t.Cleanup(func() { os.Stderr = orig })

	sink := openStderrSink(false)
	if sink == nil {
		t.Fatal("openStderrSink(false) = nil, want duplicated custom os.Stderr")
	}
	defer sink.Close()
	if _, err := sink.WriteString("hello-custom-stderr"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello-custom-stderr" {
		t.Fatalf("custom stderr file = %q, want %q", got, "hello-custom-stderr")
	}
}
