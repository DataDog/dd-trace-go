// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package actiontest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestShellcheckScript(t *testing.T) {
	startup := filepath.Join(t.TempDir(), "bash-env")
	if err := os.WriteFile(startup, []byte("PATH=/missing\necho unexpected-startup\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BASH_ENV", startup)
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.EqualFold(key, "BASH_ENV") {
			env = append(env, entry)
		}
	}
	script, err := filepath.Abs("../shellcheck.sh")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, invalid, input, p1out, p2out, p2err string
		p1, p2, want                              int
		docker, noScripts, empty, windows         bool
	}{
		{name: "clean"},
		{name: "pass 1 finding", p1: 1, want: 1},
		{name: "pass 2 fix", p2: 1, p2out: "diff output", want: 1},
		{name: "pass 2 status 1 with no diff", p2: 1},
		{name: "pass 2 status 2 with no diff", p2: 2, p2err: "execution error", want: 2},
		{name: "pass 1 status 3", p1: 3, want: 2},
		{name: "absolute path", invalid: "absolute", want: 2},
		{name: "native Windows absolute path", invalid: "native absolute", want: 2, windows: true},
		{name: "drive relative path", invalid: `C:scripts\a file.sh`, want: 2, windows: true},
		{name: "backslash rooted path", invalid: "rooted Windows", want: 2, windows: true},
		{name: "UNC path", invalid: `\\server\share\a file.sh`, want: 2, windows: true},
		{name: "parent path", invalid: "scripts/../scripts/a file.sh", want: 2},
		{name: "Windows parent path", invalid: `scripts\..\scripts\a file.sh`, want: 2, windows: true},
		{name: "Windows file symlink", invalid: `scripts\link.sh`, want: 2, windows: true},
		{name: "Windows directory symlink", invalid: `scripts\linked\a file.sh`, want: 2, windows: true},
		{name: "Windows relative path", input: `scripts\a file.sh`, windows: true},
		{name: "leading dash", invalid: "-file.sh", want: 2},
		{name: "missing file", invalid: "scripts/missing.sh", want: 2},
		{name: "file symlink", invalid: "scripts/link.sh", want: 2},
		{name: "directory symlink", invalid: "scripts/linked/a file.sh", want: 2},
		{name: "missing scripts root", noScripts: true, want: 2},
		{name: "no shell scripts", empty: true, want: 2},
		{name: "docker clean", docker: true},
		{name: "docker finding", docker: true, p1: 1, want: 1},
		{name: "docker error", docker: true, p2: 2, p2err: "docker error", want: 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			pwd := exec.CommandContext(t.Context(), "bash", "-c", "pwd -P")
			pwd.Dir = dir
			pwd.Env = env
			pwdOutput, err := pwd.Output()
			if err != nil {
				t.Fatal(err)
			}
			shellDir := strings.TrimSpace(string(pwdOutput))
			for _, name := range []string{"scripts", ".github", "bin"} {
				if tc.noScripts && name == "scripts" {
					continue
				}
				if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if !tc.empty && !tc.noScripts {
				for _, name := range []string{"scripts/a file.sh", ".github/b.sh"} {
					if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/bash\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				for _, link := range []struct{ old, new string }{
					{"a file.sh", "scripts/link.sh"},
					{".", "scripts/linked"},
				} {
					if err := os.Symlink(link.old, filepath.Join(dir, link.new)); err != nil {
						t.Fatal(err)
					}
				}
			}
			for _, name := range []string{"find", "mktemp", "rm", "cat"} {
				target, err := exec.LookPath(name)
				if err != nil {
					t.Fatal(err)
				}
				target = strings.ReplaceAll(filepath.ToSlash(target), "'", "'\\''")
				wrapper := "#!/bin/bash\nexec '" + target + "' \"$@\"\n"
				if err := os.WriteFile(filepath.Join(dir, "bin", name), []byte(wrapper), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			stub := `#!/bin/bash
printf '%s\n' '---' "$@" >> "$CALLS"
if [[ "$1" == run ]]; then shift 5; fi
if [[ "$1" == -f ]]; then
  printf '%s' "$P2OUT"
  printf '%s' "$P2ERR" >&2
  exit "$P2"
fi
printf '%s' "$P1OUT"
exit "$P1"
`
			program := "shellcheck"
			if tc.docker {
				program = "docker"
			}
			if err := os.WriteFile(filepath.Join(dir, "bin", program), []byte(stub), 0o755); err != nil {
				t.Fatal(err)
			}
			calls := filepath.Join(dir, "calls")
			args := []string{script}
			invalid := tc.invalid
			if invalid == "absolute" {
				invalid = shellDir + "/scripts/a file.sh"
			} else if invalid == "native absolute" {
				invalid = `C:\scripts\a file.sh`
				if filepath.VolumeName(dir) != "" {
					invalid = filepath.Join(dir, "scripts", "a file.sh")
				}
			} else if invalid == "rooted Windows" {
				invalid = `\scripts\a file.sh`
				if volume := filepath.VolumeName(dir); volume != "" {
					invalid = strings.TrimPrefix(filepath.Join(dir, "scripts", "a file.sh"), volume)
				}
			}
			if tc.name == "UNC path" {
				args = []string{"-c", `source "$1" "$UNC_FIXTURE"`, "shellcheck-test", script}
			} else if invalid != "" {
				args = append(args, invalid)
			} else if tc.input != "" {
				args = append(args, tc.input)
			}
			cmd := exec.CommandContext(t.Context(), "bash", args...)
			cmd.Dir = dir
			overrides := []string{
				"PATH=" + filepath.Join(dir, "bin"), "CALLS=" + calls,
				fmt.Sprintf("P1=%d", tc.p1), fmt.Sprintf("P2=%d", tc.p2),
				"P1OUT=" + tc.p1out, "P2OUT=" + tc.p2out, "P2ERR=" + tc.p2err,
			}
			if tc.windows {
				overrides = append(overrides, "OSTYPE=msys")
			}
			if tc.name == "UNC path" {
				overrides = append(overrides, "UNC_FIXTURE="+invalid, "MSYS2_ENV_CONV_EXCL=UNC_FIXTURE")
			}
			for _, entry := range env {
				key, _, _ := strings.Cut(entry, "=")
				overridden := false
				for _, value := range overrides {
					name, _, _ := strings.Cut(value, "=")
					if strings.EqualFold(key, name) {
						overridden = true
						break
					}
				}
				if !overridden {
					cmd.Env = append(cmd.Env, entry)
				}
			}
			cmd.Env = append(cmd.Env, overrides...)
			output, runErr := cmd.CombinedOutput()
			status := 0
			if runErr != nil {
				if e, ok := runErr.(*exec.ExitError); ok {
					status = e.ExitCode()
				} else {
					t.Fatalf("run: %v", runErr)
				}
			}
			if status != tc.want {
				t.Errorf("exit %d, want %d; output: %s", status, tc.want, output)
			}
			if invalid != "" && !strings.Contains(string(output), invalid) {
				t.Errorf("output %q does not name %q", output, invalid)
			}
			if tc.name == "UNC path" && string(output) != "Invalid shell script: "+invalid+"\n" {
				t.Errorf("UNC diagnostic = %q, want exact path %q", output, invalid)
			}
			if tc.p2out != "" && !strings.Contains(string(output), tc.p2out) {
				t.Errorf("output %q lacks diff %q", output, tc.p2out)
			}
			if tc.p2 >= 2 && !strings.Contains(string(output), tc.p2err) {
				t.Errorf("output %q lacks error %q", output, tc.p2err)
			}
			data, readErr := os.ReadFile(calls)
			if invalid != "" || tc.noScripts || tc.empty {
				if !os.IsNotExist(readErr) {
					t.Errorf("runner invoked for invalid input: %s", data)
				}
				return
			}
			if readErr != nil {
				t.Fatal(readErr)
			}
			passes := strings.Split(strings.TrimPrefix(string(data), "---\n"), "---\n")
			wantPasses := 2
			if tc.p1 >= 2 {
				wantPasses = 1
			}
			if len(passes) != wantPasses {
				t.Fatalf("runner calls = %q, want %d passes", data, wantPasses)
			}
			if tc.name != "clean" && tc.name != "docker clean" && tc.input == "" {
				return
			}
			for i, pass := range passes {
				got := strings.Split(strings.TrimSuffix(pass, "\n"), "\n")
				if tc.docker {
					prefix := []string{"run", "--rm", "--volume", shellDir + ":/mnt", "koalaman/shellcheck:stable"}
					if len(got) < len(prefix) || !slices.Equal(got[:len(prefix)], prefix) {
						t.Fatalf("docker args = %q, want prefix %q", got, prefix)
					}
					got = got[len(prefix):]
				}
				flags := []string{"--external-sources", "--severity=warning"}
				if i == 1 {
					flags = []string{"-f", "diff"}
				}
				if len(got) < len(flags) || !slices.Equal(got[:len(flags)], flags) {
					t.Fatalf("pass %d args = %q, want flags %q", i+1, got, flags)
				}
				files := got[len(flags):]
				slices.Sort(files)
				wantFiles := []string{".github/b.sh", "scripts/a file.sh"}
				if tc.input != "" {
					wantFiles = []string{tc.input}
				}
				if !slices.Equal(files, wantFiles) {
					t.Errorf("pass %d files = %q, want %q", i+1, files, wantFiles)
				}
			}
		})
	}
}
