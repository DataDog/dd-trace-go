// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package actiontest

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

type installOrchestrionAction struct {
	Inputs map[string]struct {
		Required bool `yaml:"required"`
	} `yaml:"inputs"`
	Runs struct {
		Steps []struct {
			Name string            `yaml:"name"`
			ID   string            `yaml:"id"`
			If   string            `yaml:"if"`
			With map[string]string `yaml:"with"`
			Run  string            `yaml:"run"`
		} `yaml:"steps"`
	} `yaml:"runs"`
}

func loadInstallOrchestrionAction(t *testing.T) installOrchestrionAction {
	t.Helper()
	raw, err := os.ReadFile("../../.github/actions/install-orchestrion/action.yml")
	if err != nil {
		t.Fatal(err)
	}
	var action installOrchestrionAction
	if err := yaml.Unmarshal(raw, &action); err != nil {
		t.Fatal(err)
	}
	return action
}

func TestInstallOrchestrionWiring(t *testing.T) {
	action := loadInstallOrchestrionAction(t)
	if !action.Inputs["go-version-key"].Required {
		t.Error("inputs.go-version-key must be required")
	}

	stepsByName := make(map[string]struct {
		If   string
		With map[string]string
	}, len(action.Runs.Steps))
	for _, step := range action.Runs.Steps {
		stepsByName[step.Name] = struct {
			If   string
			With map[string]string
		}{If: step.If, With: step.With}
	}

	restore, ok := stepsByName["Restore orchestrion binary"]
	if !ok {
		t.Fatal("Restore orchestrion binary step not found")
	}
	if !strings.Contains(restore.With["key"], "inputs.go-version-key") {
		t.Errorf("restore key = %q, want inputs.go-version-key", restore.With["key"])
	}

	install, ok := stepsByName["Install orchestrion binary"]
	if !ok {
		t.Fatal("Install orchestrion binary step not found")
	}
	const wantInstallIf = "steps.cache-orchestrion-restore.outputs.cache-hit != 'true'"
	if strings.TrimSpace(install.If) != wantInstallIf {
		t.Errorf("install if = %q, want %q", install.If, wantInstallIf)
	}

	save, ok := stepsByName["Save orchestrion binary"]
	if !ok {
		t.Fatal("Save orchestrion binary step not found")
	}
	const wantSaveIf = "success() && steps.cache-orchestrion-restore.outputs.cache-hit != 'true'" +
		" && (github.event_name == 'schedule' || github.ref == 'refs/heads/main')"
	if got := strings.Join(strings.Fields(save.If), " "); got != wantSaveIf {
		t.Errorf("save if = %q, want %q", got, wantSaveIf)
	}

	metrics, ok := stepsByName["Record cache observations"]
	if !ok {
		t.Fatal("Record cache observations step not found")
	}
	if strings.TrimSpace(metrics.If) != "always()" {
		t.Errorf("metrics if = %q, want always()", metrics.If)
	}
}

func TestInstallOrchestrionMetadata(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	action := loadInstallOrchestrionAction(t)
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
		name        string
		goexe       string
		withCygpath bool
		failGopath  bool
		wantPath    string
	}{
		{
			name:     "posix",
			goexe:    "",
			wantPath: "/tmp/go path/bin/orchestrion",
		},
		{
			name:        "windows-cygpath",
			goexe:       ".exe",
			withCygpath: true,
			wantPath:    "C:/converted/tmp/go path/bin/orchestrion.exe",
		},
		{
			name:       "gopath-error",
			failGopath: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			gopathCase := "  'env GOPATH') echo '/tmp/go path';;\n"
			if tc.failGopath {
				gopathCase = "  'env GOPATH') echo 'go env GOPATH failed' >&2; exit 1;;\n"
			}
			stub := "#!/bin/bash\ncase \"$*\" in\n" +
				gopathCase +
				"  'env GOEXE') echo '" + tc.goexe + "';;\n" +
				"  *) exit 1;;\nesac\n"
			if err := os.WriteFile(filepath.Join(dir, "go"), []byte(stub), 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.withCygpath {
				cygpath := "#!/bin/bash\nif [[ \"$1\" != \"-m\" ]]; then exit 1; fi\necho \"C:/converted${2}\"\n"
				if err := os.WriteFile(filepath.Join(dir, "cygpath"), []byte(cygpath), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			output := filepath.Join(dir, "output")
			scriptPath := filepath.Join(dir, "meta.sh")
			if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "bash", scriptPath)
			cmd.Env = []string{"PATH=" + dir, "GITHUB_OUTPUT=" + output}
			out, err := cmd.CombinedOutput()
			if tc.failGopath {
				if err == nil {
					t.Fatal("failed go env GOPATH succeeded")
				}
				if !strings.Contains(string(out), "go env GOPATH failed") {
					t.Fatalf("unexpected failure output: %s", out)
				}
				if data, readErr := os.ReadFile(output); readErr == nil && len(data) > 0 {
					t.Fatalf("GITHUB_OUTPUT written on failure: %q", data)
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
			want := "bin-path=" + tc.wantPath
			if strings.TrimSpace(string(got)) != want {
				t.Fatalf("outputs = %q, want %q", got, want)
			}
		})
	}
}

func TestInstallOrchestrionExport(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	action := loadInstallOrchestrionAction(t)
	var script string
	for _, step := range action.Runs.Steps {
		if step.Name == "Export orchestrion binary" {
			script = step.Run
		}
	}
	if script == "" {
		t.Fatal("Export orchestrion binary step not found")
	}

	t.Run("present", func(t *testing.T) {
		dir := t.TempDir()
		binPath := filepath.Join(dir, "orchestrion")
		if err := os.WriteFile(binPath, []byte("bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		ghEnv := filepath.Join(dir, "github_env")
		scriptPath := filepath.Join(dir, "export.sh")
		if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), "bash", scriptPath)
		cmd.Env = append(os.Environ(), "BIN_PATH="+binPath, "GITHUB_ENV="+ghEnv)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("export failed: %v\n%s", err, out)
		}
		got, err := os.ReadFile(ghEnv)
		if err != nil {
			t.Fatal(err)
		}
		want := "ORCHESTRION_FIXTURE_BIN=" + binPath
		if strings.TrimSpace(string(got)) != want {
			t.Fatalf("GITHUB_ENV = %q, want %q", got, want)
		}
	})

	t.Run("missing", func(t *testing.T) {
		dir := t.TempDir()
		missing := filepath.Join(dir, "missing-orchestrion")
		ghEnv := filepath.Join(dir, "github_env")
		scriptPath := filepath.Join(dir, "export.sh")
		if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), "bash", scriptPath)
		cmd.Env = append(os.Environ(), "BIN_PATH="+missing, "GITHUB_ENV="+ghEnv)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatal("missing binary export succeeded")
		}
		if !strings.Contains(string(out), "::error::orchestrion binary not found at '"+missing+"'") {
			t.Fatalf("unexpected failure output: %s", out)
		}
		if data, readErr := os.ReadFile(ghEnv); readErr == nil && len(data) > 0 {
			t.Fatalf("GITHUB_ENV written on failure: %q", data)
		}
	})
}

func TestInstallOrchestrionCacheMetrics(t *testing.T) {
	for _, bin := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not found: %v", bin, err)
		}
	}
	action := loadInstallOrchestrionAction(t)
	var script string
	for _, step := range action.Runs.Steps {
		if step.ID == "cache-metrics" {
			script = step.Run
		}
	}
	if script == "" {
		t.Fatal("Record cache observations step not found")
	}

	dir := t.TempDir()
	output := filepath.Join(dir, "output")
	scriptPath := filepath.Join(dir, "metrics.sh")
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	base := `{"provider":"cloudx","workload":"unit-core","runtime":{"name":"go","requested":"stable","version":"1.27.5","key":"1.27"},"restores":[{"name":"tools","enabled":"true","outcome":"success","cache_hit":"true","cache_matched_key":"k-tools"}]}`
	cmd := exec.CommandContext(t.Context(), "bash", scriptPath)
	cmd.Env = append(os.Environ(),
		"GITHUB_OUTPUT="+output,
		"BASE_METRICS="+base,
		"WORKLOAD=unit-core",
		"GO_VERSION=1.27",
		"ORCH_OUTCOME=success",
		"ORCH_HIT=true",
		"ORCH_KEY=Linux-X64-go-1.27-tools-orchestrion-fixture-abc",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("cache-metrics step failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "cache-observation:") {
		t.Fatalf("stdout missing cache-observation line: %s", out)
	}
	written, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	raw, ok := strings.CutPrefix(strings.TrimSpace(string(written)), "cache-metrics=")
	if !ok {
		t.Fatalf("GITHUB_OUTPUT missing cache-metrics=: %q", written)
	}
	var parsed struct {
		Restores []struct {
			Name            string `json:"name"`
			CacheHit        string `json:"cache_hit"`
			CacheMatchedKey string `json:"cache_matched_key"`
		} `json:"restores"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, raw)
	}
	if len(parsed.Restores) != 2 || parsed.Restores[1].Name != "orchestrion_fixture" || parsed.Restores[1].CacheHit != "true" {
		t.Fatalf("restores = %+v, want [tools, orchestrion_fixture(hit)]", parsed.Restores)
	}
}
