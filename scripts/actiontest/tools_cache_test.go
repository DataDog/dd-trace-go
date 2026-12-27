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
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func runToolsCacheStep(t *testing.T, workspace, stepName, stepRun string, env []string) []byte {
	t.Helper()
	script := filepath.Join(workspace, "step.sh")
	if err := os.WriteFile(script, []byte(stepRun), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "bash", "--norc", "--noprofile", "-euo", "pipefail", script)
	cmd.Dir = workspace
	cmd.Env = append(append(os.Environ(), "BASH_ENV=", "SHELLOPTS="), env...)
	out, err := cmd.Output()
	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			t.Fatalf("%s: %v\nstdout:\n%s\nstderr:\n%s", stepName, err, out, exitErr.Stderr)
		}
		t.Fatalf("%s: %v\nstdout:\n%s", stepName, err, out)
	}
	return out
}

func TestToolsCacheRepoRoot(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	raw, err := os.ReadFile("../../.github/actions/tools-cache/action.yml")
	if err != nil {
		t.Fatal(err)
	}
	var action struct {
		Runs struct{ Steps []actionStep }
	}
	if err := yaml.Unmarshal(raw, &action); err != nil {
		t.Fatal(err)
	}
	for _, repoRoot := range []string{"", "dd-trace-go"} {
		t.Run("repo-root="+repoRoot, func(t *testing.T) {
			workspace, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			repo := filepath.Join(workspace, repoRoot)
			if err := os.MkdirAll(filepath.Join(repo, "scripts"), 0o755); err != nil {
				t.Fatal(err)
			}
			installer := "#!/usr/bin/env bash\npwd\nprintf '%s\\n' \"$@\"\n"
			if err := os.WriteFile(filepath.Join(repo, "scripts/install_tools.sh"), []byte(installer), 0o755); err != nil {
				t.Fatal(err)
			}
			wantToolsBin := filepath.ToSlash(filepath.Join(workspace, "bin"))
			output := filepath.Join(workspace, "output")
			var installed bool
			for _, step := range action.Runs.Steps {
				if step.Name != "Resolve tools directory" && step.Name != "Install development tools" {
					continue
				}
				out := runToolsCacheStep(t, workspace, step.Name, step.Run, []string{
					"GITHUB_WORKSPACE=" + workspace,
					"GITHUB_OUTPUT=" + output,
					"BIN_DIR=",
					"RUNNER_OS=Linux",
					"REPO_ROOT=" + repoRoot,
					"TOOLS_BIN=" + wantToolsBin,
				})
				if step.Name == "Install development tools" {
					installed = true
					lines := strings.Split(strings.TrimSpace(string(out)), "\n")
					if len(lines) != 5 {
						t.Fatalf("install output = %q, want 5 lines", out)
					}
					wantToolsDir := lines[0] + "/_tools"
					if repoRoot != "" {
						wantToolsDir = lines[0] + "/" + repoRoot + "/_tools"
					}
					want := strings.Join([]string{"--tools-dir", wantToolsDir, "--bin-dir", wantToolsBin}, "\n")
					if got := strings.Join(lines[1:], "\n"); got != want {
						t.Errorf("install args = %q, want %q", got, want)
					}
				}
			}
			if !installed {
				t.Fatal("install step not found")
			}
			resolved, err := os.ReadFile(output)
			wantOutput := "tools-bin=" + wantToolsBin + "\ncache-path=" + wantToolsBin
			if err != nil || strings.TrimSpace(string(resolved)) != wantOutput {
				t.Fatalf("resolved tools directory = %q, want %q, err=%v", resolved, wantOutput, err)
			}
		})
	}

	t.Run("windows-relative-cache-path", func(t *testing.T) {
		var resolveStep actionStep
		for _, step := range action.Runs.Steps {
			if step.Name == "Resolve tools directory" {
				resolveStep = step
				break
			}
		}
		if resolveStep.Run == "" {
			t.Fatal("Resolve tools directory step not found")
		}
		for _, ghWorkspace := range []string{"D:/a/dd-trace-go/dd-trace-go", "C:/a/dd-trace-go/dd-trace-go"} {
			workspace := t.TempDir()
			output := filepath.Join(workspace, "output")
			runToolsCacheStep(t, workspace, resolveStep.Name, resolveStep.Run, []string{
				"GITHUB_WORKSPACE=" + ghWorkspace,
				"GITHUB_OUTPUT=" + output,
				"BIN_DIR=",
				"RUNNER_OS=Windows",
			})
			resolved, err := os.ReadFile(output)
			want := "tools-bin=" + ghWorkspace + "/bin\ncache-path=bin"
			if err != nil || strings.TrimSpace(string(resolved)) != want {
				t.Fatalf("workspace=%s resolved = %q, want %q, err=%v", ghWorkspace, resolved, want, err)
			}
		}
	})
}
