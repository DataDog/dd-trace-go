// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

// Command ciselect decides which CI work a change set requires.
//
// It reads .github/ci-components.yml, matches each changed path against the
// component table, and reports the union of the gates those components need.
// A path that matches nothing enables every gate: the table is an allowlist of
// provably-skippable paths, so an unrecognised path is always treated as
// potentially affecting everything.
//
// Usage:
//
//	ciselect -changed-files <file> -github-output   # KEY=true|false lines
//	ciselect -changed-files <file> -json            # full verdict
//	ciselect -changed-files <file> -explain         # human-readable, for job summaries
//	ciselect -changed-files <file> -contrib-modules # module dirs, or ALL
//	ciselect -changed-files <file> -otelc-suites    # otelc lane suites, or ALL/NONE
//	ciselect -list-otelc-modules                    # full otelc module list, then exit
//	ciselect -list-otelc-suites                     # full otelc suite list, then exit
//	ciselect -benchmarks -base-ref origin/main      # benchmark selection, report only
//	ciselect -benchmarks -changed-files <file>      # benchmark selection, head graph only
//	ciselect -bench-check-results <dir> -bench-manifests <dir>  # gate check of benchmark results
//
// -benchmarks reports the registered benchmarks in
// .gitlab/benchmarks/micro/gitlab-ci.yml that the change set requires.
//
// -list-otelc-modules and -list-otelc-suites print the full otelc module or
// suite list and exit before reading -changed-files.
//
// With no -changed-files, the list is read from stdin. An empty list means
// "unknown", which enables every gate.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "ciselect:", err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("ciselect", flag.ContinueOnError)
	changedFiles := fs.String("changed-files", "", "file holding one changed path per line; defaults to stdin")
	asGitHub := fs.Bool("github-output", false, "emit GITHUB_OUTPUT key=value lines")
	asJSON := fs.Bool("json", false, "emit the full verdict as JSON")
	asExplain := fs.Bool("explain", false, "emit a human-readable summary")
	asContrib := fs.Bool("contrib-modules", false, "emit contrib module directories to test, or ALL")
	asOtelcSuites := fs.Bool("otelc-suites", false, "emit the otelc lane's integration suites, or ALL/NONE")
	asOrchestrionSuites := fs.Bool("orchestrion-suites", false, "emit the orchestrion lane's integration suites, or ALL/NONE")
	asListOtelcModules := fs.Bool("list-otelc-modules", false, "emit the full otelc module list, one per line, and exit")
	asListOtelcSuites := fs.Bool("list-otelc-suites", false, "emit the full otelc suite list, one per line, and exit")
	asBenchmarks := fs.Bool("benchmarks", false, "report the registered benchmarks that the change set requires, and exit")
	baseRef := fs.String("base-ref", "", "with -benchmarks, compare HEAD with its merge base against this ref")
	benchValidate := fs.Bool("bench-validate", false, "with -benchmarks, compare the registrations with go test -list")
	benchFull := fs.String("bench-full", "", "with -benchmarks, select every registered benchmark for this reason")
	benchOut := fs.String("bench-out", "", "with -benchmarks, write the selection files to this directory")
	benchCheck := fs.String("bench-check-results", "", "check the benchmark results in this directory, and exit")
	benchManifests := fs.String("bench-manifests", "", "with -bench-check-results, the directory of the group manifests")
	benchPipeline := fs.String("bench-pipeline", "", "with -bench-check-results, the pipeline that the results must come from")
	if err := fs.Parse(args); err != nil {
		return err
	}

	root, err := repoRoot(".")
	if err != nil {
		return err
	}

	// -list-otelc-modules and -list-otelc-suites are discovery flags: they do
	// not read a change set and return before the classifier runs.
	if *asListOtelcModules {
		mods, err := discoverOtelcModules(root)
		if err != nil {
			return err
		}
		for _, m := range mods {
			fmt.Fprintln(stdout, m)
		}
		return nil
	}
	if *asListOtelcSuites {
		suites, err := loadOtelcSuitesOnly(root)
		if err != nil {
			return err
		}
		for _, s := range slices.Sorted(maps.Keys(suites)) {
			fmt.Fprintln(stdout, s)
		}
		return nil
	}

	if *benchCheck != "" {
		return checkBenchResults(root, *benchCheck, *benchManifests, *benchPipeline, stdout)
	}
	if *asBenchmarks {
		src := stdin
		if *changedFiles != "" && *baseRef == "" {
			f, err := os.Open(*changedFiles)
			if err != nil {
				return err
			}
			defer f.Close()
			src = f
		}
		return runBenchmarks(root, benchOptions{
			Target:     *baseRef,
			Changes:    src,
			FullReason: *benchFull,
			OutDir:     *benchOut,
			Validate:   *benchValidate,
			JSON:       *asJSON,
		}, stdout)
	}

	t, err := loadTable(root)
	if err != nil {
		return err
	}
	graph, err := loadWorkflowGraph(root)
	if err != nil {
		return err
	}

	src := stdin
	if *changedFiles != "" {
		f, err := os.Open(*changedFiles)
		if err != nil {
			return err
		}
		defer f.Close()
		src = f
	}
	changed, err := readPaths(src)
	if err != nil {
		return err
	}

	res, err := t.classify(changed, graph)
	if err != nil {
		return err
	}
	// Every mode needs the suite verdicts: they propagate the lanes' gates,
	// so -github-output, -json and -explain must all see them.
	if err := t.selectSuites(root, res); err != nil {
		return err
	}

	switch {
	case *asContrib:
		mods, err := selectContribModules(root, res)
		if err != nil {
			return err
		}
		if len(mods) == 0 {
			mods = []string{selectNone}
		}
		for _, m := range mods {
			fmt.Fprintln(stdout, m)
		}
	case *asOtelcSuites:
		writeSuites(stdout, res.Suites[laneOtelc])
	case *asOrchestrionSuites:
		writeSuites(stdout, res.Suites[laneOrchestrion])
	case *asJSON:
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	case *asExplain:
		writeExplain(stdout, t, res)
	case *asGitHub:
		for _, gate := range t.allGates() {
			fmt.Fprintf(stdout, "%s=%t\n", gate, res.Gates[gate])
		}
		fmt.Fprintf(stdout, "run-all=%t\n", res.RunAll)
		// Convenience for the static-checks tool cache, which is needed if any
		// single static job runs.
		fmt.Fprintf(stdout, "static-any=%t\n", res.anyGateWithPrefix("static-"))
	default:
		for _, gate := range t.allGates() {
			if res.Gates[gate] {
				fmt.Fprintln(stdout, gate)
			}
		}
	}
	return nil
}

func readPaths(r io.Reader) ([]string, error) {
	var out []string
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line != "" {
			out = append(out, line)
		}
	}
	return out, sc.Err()
}

func writeExplain(w io.Writer, t *table, res *result) {
	if res.RunAll {
		fmt.Fprintln(w, "Running the full suite.")
		for _, r := range res.Reasons {
			fmt.Fprintf(w, "  - %s\n", r)
		}
	} else {
		var on, off []string
		for _, g := range t.allGates() {
			if res.Gates[g] {
				on = append(on, g)
			} else {
				off = append(off, g)
			}
		}
		fmt.Fprintf(w, "Running: %s\n", strings.Join(on, ", "))
		fmt.Fprintf(w, "Skipping: %s\n", strings.Join(off, ", "))
	}
	if res.Suites != nil {
		fmt.Fprintf(w, "\notelc suites: %s\n", suiteSelection(res.Suites[laneOtelc]))
		fmt.Fprintf(w, "orchestrion suites: %s\n", suiteSelection(res.Suites[laneOrchestrion]))
	}

	paths := make([]string, 0, len(res.Explain))
	for p := range res.Explain {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	fmt.Fprintln(w, "\nChanged paths:")
	for _, p := range paths {
		fmt.Fprintf(w, "  %-60s %s\n", p, res.Explain[p])
	}
}
