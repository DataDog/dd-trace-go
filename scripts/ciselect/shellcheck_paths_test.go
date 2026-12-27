// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package main

import (
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestShellcheckPathsEnableStaticLint(t *testing.T) {
	tab, graph, root := testTable(t)
	doc, _ := parseWorkflow(t, filepath.Join(root, workflowDir, "static-checks.yml"))
	jobs, _ := doc["jobs"].(map[string]any)
	lint, _ := jobs["lint"].(map[string]any)
	steps, _ := lint["steps"].([]any)
	var with map[string]any
	for _, raw := range steps {
		step, _ := raw.(map[string]any)
		uses, _ := step["uses"].(string)
		if strings.HasPrefix(uses, "reviewdog/action-shellcheck@") {
			with, _ = step["with"].(map[string]any)
			break
		}
	}
	if with == nil {
		t.Fatal("lint job has no shellcheck step with inputs")
	}
	if with["pattern"] != "*.sh" {
		t.Fatalf("shellcheck pattern = %v, want *.sh", with["pattern"])
	}
	paths, _ := with["path"].(string)
	var roots []string
	for line := range strings.SplitSeq(paths, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			roots = append(roots, strings.TrimPrefix(line, "./"))
		}
	}
	if len(roots) == 0 {
		t.Fatal("shellcheck path has no roots")
	}
	probes := map[string]bool{}
	tracked := trackedFiles(t, root)
	for _, r := range roots {
		under := func(p string) bool { return p == r || strings.HasPrefix(p, r+"/") }
		probes[path.Join(r, "shellcheck-probe.sh")] = true
		for _, f := range tracked {
			if !under(f) {
				continue
			}
			if strings.HasSuffix(f, ".sh") {
				probes[f] = true
			}
			for dir := path.Dir(f); under(dir); dir = path.Dir(dir) {
				probes[path.Join(dir, "shellcheck-probe.sh")] = true
				if dir == r {
					break
				}
			}
		}
		for _, c := range tab.Components {
			for _, p := range c.patterns {
				switch {
				case p.subtree != "" && under(p.subtree):
					probes[path.Join(p.subtree, "shellcheck-probe.sh")] = true
				case p.exact != "" && under(p.exact) && strings.HasSuffix(p.exact, ".sh"):
					probes[p.exact] = true
				case p.glob != "":
					name := strings.NewReplacer("*", "shellcheck-probe", "?", "p").Replace(p.glob)
					if !strings.HasSuffix(name, ".sh") {
						continue
					}
					if p.anyDepth {
						probes[path.Join(r, name)] = true
					} else if under(p.dir) {
						probes[path.Join(p.dir, name)] = true
					}
				}
			}
		}
	}
	keys := make([]string, 0, len(probes))
	for p := range probes {
		keys = append(keys, p)
	}
	slices.Sort(keys)
	for _, p := range keys {
		result, err := tab.classify([]string{p}, graph)
		if err != nil {
			t.Fatalf("classify %q: %v", p, err)
		}
		if !result.Gates["static-lint"] {
			component := "no component"
			if c := tab.componentFor(p); c != nil {
				component = c.ID
			}
			t.Errorf("%s: component %s does not enable static-lint; gates: %v", p, component, result.Gates)
		}
	}
}
