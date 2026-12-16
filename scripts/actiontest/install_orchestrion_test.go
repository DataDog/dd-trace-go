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

func TestInstallOrchestrionMetadata(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	raw, err := os.ReadFile("../../.github/actions/install-orchestrion/action.yml")
	if err != nil {
		t.Fatal(err)
	}
	var action struct {
		Runs struct {
			Steps []struct {
				ID  string `yaml:"id"`
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"runs"`
	}
	if err := yaml.Unmarshal(raw, &action); err != nil {
		t.Fatal(err)
	}
	var script string
	for _, step := range action.Runs.Steps {
		if step.ID == "meta" {
			script = step.Run
		}
	}
	if script == "" {
		t.Fatal("install-orchestrion has no metadata step")
	}
	for _, tc := range []struct {
		version string
		minor   string
	}{
		{"go1.27.5", "1.27"},
		{"go1.26.0", "1.26"},
		{"go1.27rc1", "1.27rc1"},
		{"go1.27beta2", "1.27beta2"},
		{"go1.27", "1.27"},
		{"devel go1.27-abcdef", ""},
		{"1.27.5", ""},
	} {
		t.Run(tc.version, func(t *testing.T) {
			dir := t.TempDir()
			stub := "#!/bin/bash\ncase \"$*\" in\n" +
				"  'env GOVERSION') echo '" + tc.version + "';;\n" +
				"  'env GOPATH') echo '/tmp/go path';;\n" +
				"  'env GOEXE') echo '.exe';;\n" +
				"  *) exit 1;;\nesac\n"
			if err := os.WriteFile(filepath.Join(dir, "go"), []byte(stub), 0o755); err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(dir, "output")
			scriptPath := filepath.Join(dir, "meta.sh")
			if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "bash", scriptPath)
			cmd.Env = []string{"PATH=" + dir, "GITHUB_OUTPUT=" + output}
			out, err := cmd.CombinedOutput()
			if tc.minor == "" {
				if err == nil {
					t.Fatal("invalid GOVERSION succeeded")
				}
				return
			}
			if err != nil {
				t.Fatalf("metadata failed: %v\n%s", err, out)
			}
			got, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			want := "go-minor=" + tc.minor + "\nbin-path=/tmp/go path/bin/orchestrion.exe\n"
			if strings.TrimSpace(string(got)) != strings.TrimSpace(want) {
				t.Fatalf("outputs = %q, want %q", got, want)
			}
		})
	}
}
