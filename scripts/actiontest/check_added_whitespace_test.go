// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package actiontest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitRun runs git in dir and fails the test on error.
func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func writeRepoFile(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestCheckAddedWhitespaceScript pins scripts/check_added_whitespace.sh: it
// fails only on whitespace problems that a change adds to non-Go text files.
func TestCheckAddedWhitespaceScript(t *testing.T) {
	for _, tool := range []string{"bash", "git", "awk"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available", tool)
		}
	}
	script, err := filepath.Abs("../check_added_whitespace.sh")
	if err != nil {
		t.Fatal(err)
	}

	type file struct{ name, content string }
	tests := []struct {
		name string
		// base files are committed before the change; change files are
		// written (or overwritten) in the working tree on top of them.
		base, change []file
		wantFail     bool
		wantOut      []string
	}{
		{name: "clean addition", change: []file{{"scripts/a.sh", "echo hi\n"}}},
		{
			name:     "trailing space in new shell script",
			change:   []file{{"scripts/a.sh", "echo hi \n"}},
			wantFail: true,
			wantOut:  []string{"scripts/a.sh:1"},
		},
		{
			name:     "trailing tab in new yaml",
			change:   []file{{".github/a.yml", "a: 1\t\n"}},
			wantFail: true,
			wantOut:  []string{".github/a.yml:1"},
		},
		{
			name:     "blank line at end of new file",
			change:   []file{{"scripts/a.sh", "echo hi\n\n"}},
			wantFail: true,
			wantOut:  []string{"scripts/a.sh:2"},
		},
		{
			name:     "missing final newline in new yaml",
			change:   []file{{".github/a.yaml", "a: 1"}},
			wantFail: true,
			wantOut:  []string{"Missing final newline", ".github/a.yaml"},
		},
		{
			name:     "missing final newline in new json",
			change:   []file{{"scripts/a.json", "{}"}},
			wantFail: true,
			wantOut:  []string{"Missing final newline", "scripts/a.json"},
		},
		{
			name:     "trailing space in a Makefile",
			change:   []file{{"Makefile", "all:\n\techo hi \n"}},
			wantFail: true,
			wantOut:  []string{"Makefile:2"},
		},
		{
			name:   "markdown is skipped",
			change: []file{{"docs/a.md", "two spaces for a line break  \nlast line"}},
		},
		{
			name:   "Go files are skipped",
			change: []file{{"a.go", "package a \n"}},
		},
		{
			name:   "testdata is skipped",
			change: []file{{"scripts/testdata/a.yml", "a: 1  \n"}},
		},
		{
			name:   "supported_configurations.json is skipped",
			change: []file{{"internal/env/supported_configurations.json", "{}"}},
		},
		{
			name:   "existing file without final newline, other line edited",
			base:   []file{{"scripts/a.yml", "a: 1\nb: 2"}},
			change: []file{{"scripts/a.yml", "a: 3\nb: 2"}},
		},
		{
			name:   "existing file without final newline gains one",
			base:   []file{{"scripts/a.yml", "a: 1"}},
			change: []file{{"scripts/a.yml", "a: 1\n"}},
		},
		{
			name:     "existing file gains trailing whitespace on an edited line",
			base:     []file{{"scripts/a.yml", "a: 1\nb: 2\n"}},
			change:   []file{{"scripts/a.yml", "a: 1\nb: 3 \n"}},
			wantFail: true,
			wantOut:  []string{"scripts/a.yml:2"},
		},
		{
			name:   "existing trailing whitespace on an untouched line",
			base:   []file{{"scripts/a.yml", "a: 1 \nb: 2\n"}},
			change: []file{{"scripts/a.yml", "a: 1 \nb: 3\n"}},
		},
		{
			name:     "existing file loses its final newline",
			base:     []file{{"scripts/a.yml", "a: 1\n"}},
			change:   []file{{"scripts/a.yml", "a: 2"}},
			wantFail: true,
			wantOut:  []string{"Missing final newline", "scripts/a.yml"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			gitRun(t, dir, "init", "-q")
			writeRepoFile(t, dir, "README", "base\n")
			for _, f := range tt.base {
				writeRepoFile(t, dir, f.name, f.content)
			}
			gitRun(t, dir, "add", "-A")
			gitRun(t, dir, "commit", "-q", "-m", "base")
			for _, f := range tt.change {
				writeRepoFile(t, dir, f.name, f.content)
			}
			gitRun(t, dir, "add", "-A")
			gitRun(t, dir, "commit", "-q", "--allow-empty", "-m", "change")

			cmd := exec.Command("bash", script, "HEAD~1")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
			out, err := cmd.CombinedOutput()
			if tt.wantFail && err == nil {
				t.Fatalf("script passed, want failure:\n%s", out)
			}
			if !tt.wantFail && err != nil {
				t.Fatalf("script failed, want pass: %v\n%s", err, out)
			}
			for _, want := range tt.wantOut {
				if !strings.Contains(string(out), want) {
					t.Errorf("output does not contain %q:\n%s", want, out)
				}
			}
		})
	}
}
