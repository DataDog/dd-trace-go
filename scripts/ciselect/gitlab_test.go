// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package main

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// knownMissingBenchmarks are names listed in a BENCHMARKS variable for which no
// function exists, so the runner's `go test -bench ^Name$` matches nothing and
// the benchmark silently does not run.
//
// This is a pre-existing gap, not something this change introduced. Removing an
// entry here is the fix; see the tracked follow-up.
var knownMissingBenchmarks = map[string]bool{
	"BenchmarkAgentTraceWriter": true,
}

var benchmarksVar = regexp.MustCompile(`BENCHMARKS: "([^"]*)"`)

// The gate reads uploaded results. It must wait for every microbenchmarks-N
// job in the local pipeline file, including jobs added after this test.
func TestPerformanceGateWaitsForEveryBenchmarkGroup(t *testing.T) {
	_, _, root := testTable(t)
	var pipeline map[string]any
	if err := yaml.Unmarshal([]byte(readText(t, root, microBenchPath)), &pipeline); err != nil {
		t.Fatal(err)
	}
	gate, ok := pipeline["pr-performance-gates"].(map[string]any)
	if !ok {
		t.Fatal("missing pr-performance-gates job")
	}
	needs := gitlabNeeds(gate["needs"])
	groups := 0
	for name, value := range pipeline {
		if !strings.HasPrefix(name, "microbenchmarks-") {
			continue
		}
		if _, ok := value.(map[string]any); !ok {
			t.Errorf("%s is not a job mapping", name)
			continue
		}
		groups++
		if !contains(needs, name) {
			t.Errorf("pr-performance-gates must need %s so it waits for that group's uploads", name)
		}
	}
	if groups == 0 {
		t.Fatal("no microbenchmark groups found")
	}
	for _, name := range needs {
		if strings.HasPrefix(name, "microbenchmarks-") && pipeline[name] == nil {
			t.Errorf("gate needs unknown benchmark group %s", name)
		}
	}
}

func gitlabNeeds(value any) []string {
	out := needsList(value)
	if entries, ok := value.([]any); ok {
		for _, entry := range entries {
			if mapping, ok := entry.(map[string]any); ok {
				if job, ok := mapping["job"].(string); ok {
					out = append(out, job)
				}
			}
		}
	}
	return out
}

func TestGitlabNeeds(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		want         []string
	}{
		{"empty", "[]", nil},
		{"strings", "[microbenchmarks-1, microbenchmarks-2]", []string{"microbenchmarks-1", "microbenchmarks-2"}},
		{"mapping", "[{job: microbenchmarks-3, artifacts: false}]", []string{"microbenchmarks-3"}},
		{"mixed", "[microbenchmarks-1, {job: microbenchmarks-3}]", []string{"microbenchmarks-1", "microbenchmarks-3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var value any
			if err := yaml.Unmarshal([]byte(tc.source), &value); err != nil {
				t.Fatal(err)
			}
			if got := gitlabNeeds(value); !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}
