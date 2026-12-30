// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

//go:build depgraph

// These tests run ciselect -benchmarks the same way the CI job does. Each one
// runs `go list` over every workspace module, which is slow with a cold module
// cache. So they carry the `depgraph` build tag and run nightly.
//
//	go test -tags depgraph -run TestRunBenchmarks ./scripts/ciselect/
package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// runBenchmarksJSON runs `ciselect -benchmarks -json` the same way the CI job
// does, and decodes the selection.
func runBenchmarksJSON(t *testing.T, stdin string, args ...string) benchSelection {
	t.Helper()
	var stdout bytes.Buffer
	if err := run(append([]string{"-benchmarks", "-json"}, args...), strings.NewReader(stdin), &stdout); err != nil {
		t.Fatalf("run(%v) = %v", args, err)
	}
	var sel benchSelection
	if err := json.Unmarshal(stdout.Bytes(), &sel); err != nil {
		t.Fatalf("decode -json output: %v", err)
	}
	return sel
}

func TestRunBenchmarksChangedFiles(t *testing.T) {
	root, _ := microPipeline(t)
	changes := filepath.Join(t.TempDir(), "changes.txt")
	if err := os.WriteFile(changes, []byte("internal/log/log.go\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	sel := runBenchmarksJSON(t, "", "-changed-files", changes, "-bench-out", out)
	if sel.Mode != benchModeSelected {
		t.Fatalf("mode = %q, want selected (reasons %v)", sel.Mode, sel.Reasons)
	}
	if !slices.Contains(selectedNames(&sel), "ddtrace/tracer.BenchmarkStartSpan") {
		t.Errorf("a change to internal/log does not select ddtrace/tracer.BenchmarkStartSpan: %v", selectedNames(&sel))
	}

	regs, err := parseRegistrations([]byte(readText(t, root, microBenchPath)))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range regs {
		if _, err := os.Stat(filepath.Join(out, r.Group+benchItemsExt)); err != nil {
			t.Errorf("no items file for %s: %v", r.Group, err)
		}
	}
}

func TestRunBenchmarksBaseRefFailure(t *testing.T) {
	sel := runBenchmarksJSON(t, "", "-base-ref", "refs/heads/ciselect-test-no-such-ref")
	if sel.Mode != benchModeFull {
		t.Fatalf("mode = %q, want full (reasons %v)", sel.Mode, sel.Reasons)
	}
	if !strings.Contains(sel.Reasons[0], "merge base") {
		t.Errorf("reasons = %v, want the merge-base failure as the reason", sel.Reasons)
	}
	if len(sel.Selected) != sel.Registered {
		t.Errorf("selected %d of %d registered benchmarks, want all", len(sel.Selected), sel.Registered)
	}
}

func TestRunBenchmarksFullReason(t *testing.T) {
	sel := runBenchmarksJSON(t, "", "-base-ref", "refs/heads/ciselect-test-no-such-ref", "-bench-full", "test run")
	if sel.Mode != benchModeFull {
		t.Fatalf("mode = %q, want full (reasons %v)", sel.Mode, sel.Reasons)
	}
	if want := "full run requested: test run"; len(sel.Reasons) == 0 || sel.Reasons[0] != want {
		t.Errorf("reasons = %v, want %q first", sel.Reasons, want)
	}
	if len(sel.Selected) != sel.Registered {
		t.Errorf("selected %d of %d registered benchmarks, want all", len(sel.Selected), sel.Registered)
	}
	if sel.BaseGraph || sel.MergeBase != "" {
		t.Errorf("a full run loaded the merge base %q, want no merge-base graph", sel.MergeBase)
	}
}

// TestRunBenchmarksMergeBase compares HEAD with itself. The diff is empty, so
// the selection is full, but the merge-base worktree and graph must load.
func TestRunBenchmarksMergeBase(t *testing.T) {
	sel := runBenchmarksJSON(t, "", "-base-ref", "HEAD")
	if !sel.BaseGraph {
		t.Errorf("base_graph = false, want the merge-base graph (reasons %v)", sel.Reasons)
	}
	if sel.MergeBase == "" || sel.MergeBase != sel.Head {
		t.Errorf("merge base = %q, head = %q, want the same commit", sel.MergeBase, sel.Head)
	}
	if sel.Mode != benchModeFull {
		t.Errorf("mode = %q, want full for an empty change set", sel.Mode)
	}
}
