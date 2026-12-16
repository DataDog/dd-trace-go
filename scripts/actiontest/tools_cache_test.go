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

	"go.yaml.in/yaml/v3"
)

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
				script := filepath.Join(workspace, "step.sh")
				if err := os.WriteFile(script, []byte(step.Run), 0o600); err != nil {
					t.Fatal(err)
				}
				cmd := exec.CommandContext(t.Context(), "bash", "-euo", "pipefail", script)
				cmd.Dir = workspace
				cmd.Env = append(os.Environ(), "GITHUB_WORKSPACE="+workspace, "GITHUB_OUTPUT="+output, "BIN_DIR=", "REPO_ROOT="+repoRoot, "TOOLS_BIN="+wantToolsBin)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("%s: %v\n%s", step.Name, err, out)
				}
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
			if err != nil || strings.TrimSpace(string(resolved)) != "tools-bin="+wantToolsBin {
				t.Fatalf("resolved tools directory = %q, want tools-bin=%s, err=%v", resolved, wantToolsBin, err)
			}
		})
	}
}
