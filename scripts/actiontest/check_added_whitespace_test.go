// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package actiontest

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// cleanGitEnv strips inherited Git and bash environment variables so host
// settings (such as GIT_DIR during a git hook or BASH_ENV) cannot leak into
// temporary test repositories.
func cleanGitEnv(extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(key, "GIT_") || key == "BASH_ENV" || key == "SHELLOPTS" {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
	)
	return append(env, extra...)
}

// gitRun runs git in dir and fails the test on error.
func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = cleanGitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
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

func requireWhitespaceTools(t *testing.T) string {
	t.Helper()
	for _, tool := range []string{"bash", "git", "awk"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available", tool)
		}
	}
	script, err := filepath.Abs("../check_added_whitespace.sh")
	if err != nil {
		t.Fatal(err)
	}
	return script
}

func initTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitRun(t, dir, "init", "-q", "--template=")
	writeRepoFile(t, dir, "README", "base\n")
	return dir
}

// TestCheckAddedWhitespaceScript pins scripts/check_added_whitespace.sh: it
// fails only on whitespace problems that a change adds to non-Go text files.
func TestCheckAddedWhitespaceScript(t *testing.T) {
	script := requireWhitespaceTools(t)

	type file struct{ name, content string }
	tests := []struct {
		name string
		// base files are committed first; change files are written on top of
		// them and committed as the change commit checked against HEAD~1.
		base, change []file
		wantFail     bool
		wantOut      []string
	}{
		{name: "clean addition", change: []file{{"scripts/a.sh", "echo hi\n"}}},
		{
			name:     "trailing space in new shell script",
			change:   []file{{"scripts/a.sh", "echo hi \n"}},
			wantFail: true,
			wantOut:  []string{"Trailing whitespace or blank line at the end of a file", "scripts/a.sh:1"},
		},
		{
			name:     "trailing space in new bash script",
			change:   []file{{"scripts/a.bash", "echo hi \n"}},
			wantFail: true,
			wantOut:  []string{"Trailing whitespace or blank line at the end of a file", "scripts/a.bash:1"},
		},
		{
			name:     "trailing tab in new yaml",
			change:   []file{{".github/a.yml", "a: 1\t\n"}},
			wantFail: true,
			wantOut:  []string{"Trailing whitespace or blank line at the end of a file", ".github/a.yml:1"},
		},
		{
			name:     "blank line at end of new file",
			change:   []file{{"scripts/a.sh", "echo hi\n\n"}},
			wantFail: true,
			wantOut:  []string{"Trailing whitespace or blank line at the end of a file", "scripts/a.sh:2"},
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
			name:     "missing final newline in new cue",
			change:   []file{{".github/workflows/a.cue", "a: 1"}},
			wantFail: true,
			wantOut:  []string{"Missing final newline", ".github/workflows/a.cue"},
		},
		{
			name:     "trailing space in root Makefile",
			change:   []file{{"Makefile", "all:\n\techo hi \n"}},
			wantFail: true,
			wantOut:  []string{"Trailing whitespace or blank line at the end of a file", "Makefile:2"},
		},
		{
			name:     "trailing space in nested Makefile",
			change:   []file{{"sub/Makefile", "all:\n\techo hi \n"}},
			wantFail: true,
			wantOut:  []string{"Trailing whitespace or blank line at the end of a file", "sub/Makefile:2"},
		},
		{
			name:     "combined trailing whitespace and missing final newline",
			change:   []file{{"scripts/a.sh", "echo hi \necho bye"}},
			wantFail: true,
			wantOut:  []string{"Trailing whitespace or blank line at the end of a file", "scripts/a.sh:1", "Missing final newline", "scripts/a.sh"},
		},
		{
			name:   "space before tab indentation is allowed",
			change: []file{{"scripts/a.sh", " \techo hi\n"}, {".github/a.yml", "run: |\n  \techo hi\n"}},
		},
		{
			name:   "literal ======= separator is allowed",
			change: []file{{"scripts/a.sh", "cat <<'EOF'\n=======\nEOF\n"}},
		},
		{
			name:     "literal ======= separator does not hide trailing whitespace",
			change:   []file{{"scripts/a.sh", "cat <<'EOF'\n=======\nEOF\necho hi \n"}},
			wantFail: true,
			wantOut:  []string{"Trailing whitespace or blank line at the end of a file", "scripts/a.sh:4"},
		},
		{
			name:     "content line starting with ++ does not spoof header or hide missing newline",
			change:   []file{{"scripts/a.sh", "++ hello world"}},
			wantFail: true,
			wantOut:  []string{"Missing final newline", "scripts/a.sh"},
		},
		{
			name:     "short ++ line before missing newline still reports real filename",
			change:   []file{{"scripts/a.sh", "++ x\neof"}},
			wantFail: true,
			wantOut:  []string{"Missing final newline", "scripts/a.sh"},
		},
		{
			name:   "existing file without final newline edited with ++ line stays ignored",
			base:   []file{{"scripts/a.sh", "old"}},
			change: []file{{"scripts/a.sh", "++ something\nnew"}},
		},
		{
			name:     "filename with spaces has no trailing tab",
			change:   []file{{"scripts/my file.sh", "echo hi"}},
			wantFail: true,
			wantOut:  []string{"Missing final newline", "scripts/my file.sh\n"},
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
			name:   "gen_endpoints.json is skipped",
			change: []file{{"contrib/google.golang.org/api/gen_endpoints.json", "{}"}},
		},
		{
			name:   "existing file without final newline, other line edited",
			base:   []file{{"scripts/a.yml", "a: 1\nb: 2"}},
			change: []file{{"scripts/a.yml", "a: 3\nb: 2"}},
		},
		{
			name:   "existing file without final newline, last line edited",
			base:   []file{{"scripts/a.yml", "a: 1\nb: 2"}},
			change: []file{{"scripts/a.yml", "a: 1\nb: 3"}},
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
			wantOut:  []string{"Trailing whitespace or blank line at the end of a file", "scripts/a.yml:2"},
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
			t.Parallel()
			dir := initTestRepo(t)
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

			cmd := exec.CommandContext(t.Context(), "bash", script, "HEAD~1")
			cmd.Dir = dir
			cmd.Env = cleanGitEnv()
			out, err := cmd.CombinedOutput()
			if tt.wantFail {
				exitErr, ok := errors.AsType[*exec.ExitError](err)
				if !ok || exitErr.ExitCode() != 1 {
					t.Fatalf("got err=%v, want exit code 1:\n%s", err, out)
				}
			} else if err != nil {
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

func TestCheckAddedWhitespaceScriptEdgeCases(t *testing.T) {
	script := requireWhitespaceTools(t)

	t.Run("newly added symlink is skipped", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks require elevated privileges on Windows")
		}
		t.Parallel()
		dir := initTestRepo(t)
		writeRepoFile(t, dir, "scripts/target.sh", "echo hi\n")
		gitRun(t, dir, "add", "-A")
		gitRun(t, dir, "commit", "-q", "-m", "base")
		if err := os.Symlink("target.sh", filepath.Join(dir, "scripts", "link.sh")); err != nil {
			t.Fatal(err)
		}
		gitRun(t, dir, "add", "-A")
		gitRun(t, dir, "commit", "-q", "-m", "add symlink")

		cmd := exec.CommandContext(t.Context(), "bash", script, "HEAD~1")
		cmd.Dir = dir
		cmd.Env = cleanGitEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("symlink failed check: %v\n%s", err, out)
		}
	})

	t.Run("diff.noprefix=true does not corrupt filenames", func(t *testing.T) {
		t.Parallel()
		dir := initTestRepo(t)
		gitRun(t, dir, "config", "diff.noprefix", "true")
		gitRun(t, dir, "add", "-A")
		gitRun(t, dir, "commit", "-q", "-m", "base")
		writeRepoFile(t, dir, "scripts/a.sh", "echo hi")
		gitRun(t, dir, "add", "-A")
		gitRun(t, dir, "commit", "-q", "-m", "change")

		cmd := exec.CommandContext(t.Context(), "bash", script, "HEAD~1")
		cmd.Dir = dir
		cmd.Env = cleanGitEnv()
		out, err := cmd.CombinedOutput()
		exitErr, ok := errors.AsType[*exec.ExitError](err)
		if !ok || exitErr.ExitCode() != 1 {
			t.Fatalf("got err=%v, want exit code 1:\n%s", err, out)
		}
		if !strings.Contains(string(out), "\nscripts/a.sh\n") {
			t.Errorf("output corrupted filename under diff.noprefix=true:\n%s", out)
		}
	})

	t.Run("uncommitted tracked edits are checked against HEAD", func(t *testing.T) {
		t.Parallel()
		dir := initTestRepo(t)
		writeRepoFile(t, dir, "scripts/a.sh", "echo hi\n")
		gitRun(t, dir, "add", "-A")
		gitRun(t, dir, "commit", "-q", "-m", "base")
		writeRepoFile(t, dir, "scripts/a.sh", "echo hi \n")

		cmd := exec.CommandContext(t.Context(), "bash", script, "HEAD")
		cmd.Dir = dir
		cmd.Env = cleanGitEnv()
		out, err := cmd.CombinedOutput()
		exitErr, ok := errors.AsType[*exec.ExitError](err)
		if !ok || exitErr.ExitCode() != 1 {
			t.Fatalf("got err=%v, want exit code 1:\n%s", err, out)
		}
		if !strings.Contains(string(out), "scripts/a.sh:1") {
			t.Errorf("output missing uncommitted edit:\n%s", out)
		}
	})

	t.Run("CLI flags and invalid revisions", func(t *testing.T) {
		t.Parallel()
		dir := initTestRepo(t)
		gitRun(t, dir, "add", "-A")
		gitRun(t, dir, "commit", "-q", "-m", "base")

		cases := []struct {
			name     string
			args     []string
			wantCode int
			wantOut  string
		}{
			{name: "help flag", args: []string{"--help"}, wantCode: 0, wantOut: "Usage:"},
			{name: "no arguments", args: nil, wantCode: 2, wantOut: "Usage:"},
			{name: "leading dash option", args: []string{"--independent"}, wantCode: 2, wantOut: "invalid git revision"},
			{name: "invalid revision", args: []string{"nonexistent-ref-xyz"}, wantCode: 128},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cmdArgs := append([]string{script}, tc.args...)
				cmd := exec.CommandContext(t.Context(), "bash", cmdArgs...)
				cmd.Dir = dir
				cmd.Env = cleanGitEnv()
				out, err := cmd.CombinedOutput()
				gotCode := 0
				if err != nil {
					if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
						gotCode = exitErr.ExitCode()
					} else {
						t.Fatalf("unexpected error type: %v", err)
					}
				}
				if gotCode != tc.wantCode {
					t.Fatalf("exit code = %d, want %d\n%s", gotCode, tc.wantCode, out)
				}
				if tc.wantOut != "" && !strings.Contains(string(out), tc.wantOut) {
					t.Errorf("output does not contain %q:\n%s", tc.wantOut, out)
				}
			})
		}
	})
}
