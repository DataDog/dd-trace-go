// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

const microBenchPath = ".gitlab/benchmarks/micro/gitlab-ci.yml"

var (
	// Changes to these paths select every registered benchmark. Test files are
	// not included: they do not change which benchmarks run or how they run.
	benchFullSuitePaths = []string{
		".gitlab/benchmarks/**",
		"scripts/ciselect/*.go",
		".github/workflows/apps/go-retry.sh",
	}

	// File names that select the full suite in any directory.
	benchFullSuiteNames = []string{"go.mod", "go.sum", "go.work", "go.work.sum"}

	// Non-Go files in these paths select no benchmarks.
	benchWorkflowPaths = []string{
		".github/**",
		".gitlab/**",
		".gitlab-ci.yml",
		"*.datadog.yml",
		".golangci.yml",
		".pre-commit-config.yaml",
	}

	// Files in these paths select no benchmarks. No build, test, or benchmark
	// job reads them.
	benchMetadataPaths = []string{
		"CODEOWNERS",
		"LICENSE",
		"LICENSE-*",
		"NOTICE",
		"latests.txt",
		".gitignore",
		".checkmake",
		".backpassrc.json",
		".agents/**",
		".claude/**",
		".llm-validation/**",
		"v2/.canary",
	}
)

const (
	benchModeNone     = "none"
	benchModeSelected = "selected"
	benchModeFull     = "full"
)

// benchmarkID identifies a top-level benchmark by package and function.
type benchmarkID struct {
	Package  string `json:"package"`
	Dir      string `json:"dir"`
	Function string `json:"function"`
}

func (id benchmarkID) String() string { return id.Dir + "." + id.Function }

// registration is one BENCHMARKS entry
type registration struct {
	Entry     string        `json:"entry"`
	Group     string        `json:"group"`
	Dir       string        `json:"dir,omitempty"`
	Function  string        `json:"function"`
	Locations []benchmarkID `json:"locations"`
	// Error is "unresolved", "ambiguous", or empty.
	Error string `json:"error,omitempty"`
}

// parseRegistrations returns the BENCHMARKS entries of each job in src.
func parseRegistrations(src []byte) ([]registration, error) {
	var jobs map[string]any
	if err := yaml.Unmarshal(src, &jobs); err != nil {
		return nil, fmt.Errorf("parse %s: %w", microBenchPath, err)
	}
	var out []registration
	for _, job := range slices.Sorted(maps.Keys(jobs)) {
		body, _ := jobs[job].(map[string]any)
		vars, _ := body["variables"].(map[string]any)
		list, _ := vars["BENCHMARKS"].(string)
		for entry := range strings.SplitSeq(list, "|") {
			entry = strings.TrimSpace(entry)
			if entry == "" {
				continue
			}
			r := registration{Entry: entry, Group: job, Function: entry}
			if i := strings.LastIndex(entry, "."); i >= 0 {
				r.Dir, r.Function = entry[:i], entry[i+1:]
			}
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s: found no BENCHMARKS variables", microBenchPath)
	}
	return out, nil
}

// benchGraph is the package data of one revision.
type benchGraph struct {
	// PkgDirs maps package directories to import paths.
	PkgDirs map[string]string
	// Embedded maps embedded files to the embedding package.
	Embedded map[string]string
	// Declared maps function names to declared benchmarks.
	Declared      map[string][]benchmarkID
	Registrations []registration
	// Deps maps each registered benchmark package to its test dependencies.
	Deps map[string]map[string]bool
	// Errors holds package load errors.
	Errors []string
}

type goListPackage struct {
	ImportPath      string
	Dir             string
	ForTest         string
	Standard        bool
	TestGoFiles     []string
	XTestGoFiles    []string
	EmbedFiles      []string
	TestEmbedFiles  []string
	XTestEmbedFiles []string
	Deps            []string
	Error           *struct{ Err string }
	DepsErrors      []*struct{ Err string }
}

// loadBenchGraph builds the graph of the checkout at root for the current
// GOOS, GOARCH, and build tags.
func loadBenchGraph(root string) (*benchGraph, error) {
	src, err := os.ReadFile(filepath.Join(root, microBenchPath))
	if err != nil {
		return nil, err
	}
	regs, err := parseRegistrations(src)
	if err != nil {
		return nil, err
	}
	g := &benchGraph{
		PkgDirs:  map[string]string{},
		Embedded: map[string]string{},
		Declared: map[string][]benchmarkID{},
		Deps:     map[string]map[string]bool{},
	}

	// List every package in every workspace module.
	mods, err := workspaceModules(root)
	if err != nil {
		return nil, err
	}
	args := []string{"list", "-e", "-json=ImportPath,Dir,TestGoFiles,XTestGoFiles,EmbedFiles,TestEmbedFiles,XTestEmbedFiles,Error"}
	for _, m := range mods {
		args = append(args, m+"/...")
	}
	pkgs, err := goList(root, args...)
	if err != nil {
		return nil, err
	}
	for _, p := range pkgs {
		g.addErrors(p)
		dir, err := relSlash(root, p.Dir)
		if err != nil {
			return nil, err
		}
		g.PkgDirs[dir] = p.ImportPath
		for _, files := range [][]string{p.EmbedFiles, p.TestEmbedFiles, p.XTestEmbedFiles} {
			for _, f := range files {
				g.Embedded[path.Join(dir, f)] = p.ImportPath
			}
		}
		for _, f := range append(slices.Clone(p.TestGoFiles), p.XTestGoFiles...) {
			names, err := parseBenchmarkFile(filepath.Join(p.Dir, f))
			if err != nil {
				return nil, err
			}
			for _, name := range names {
				g.Declared[name] = append(g.Declared[name], benchmarkID{Package: p.ImportPath, Dir: dir, Function: name})
			}
		}
	}

	g.Registrations = resolveRegistrations(regs, g.Declared)

	// List the test dependencies of the registered benchmark packages.
	benchPkgs := map[string]bool{}
	for _, r := range g.Registrations {
		for _, id := range r.Locations {
			benchPkgs[id.Package] = true
		}
	}
	if len(benchPkgs) == 0 {
		return g, nil
	}
	args = append([]string{"list", "-e", "-deps", "-test", "-json=ImportPath,ForTest,Standard,Deps,Error,DepsErrors"},
		slices.Sorted(maps.Keys(benchPkgs))...)
	pkgs, err = goList(root, args...)
	if err != nil {
		return nil, err
	}
	for _, p := range pkgs {
		g.addErrors(p)
		owner := p.ForTest
		if owner == "" {
			owner = p.ImportPath
		}
		if !benchPkgs[owner] {
			continue
		}
		if g.Deps[owner] == nil {
			g.Deps[owner] = map[string]bool{}
		}
		for _, d := range p.Deps {
			g.Deps[owner][stripTestSuffix(d)] = true
		}
	}
	return g, nil
}

func (g *benchGraph) addErrors(p goListPackage) {
	if p.Error != nil {
		g.Errors = append(g.Errors, p.ImportPath+": "+p.Error.Err)
	}
	for _, e := range p.DepsErrors {
		g.Errors = append(g.Errors, p.ImportPath+": "+e.Err)
	}
}

// resolveRegistrations matches each registration with the declared
// benchmarks. An ambiguous entry (a benchmark name appearing in
// multiple packages) keeps all matches.
func resolveRegistrations(regs []registration, declared map[string][]benchmarkID) []registration {
	out := slices.Clone(regs)
	for i := range out {
		r := &out[i]
		for _, id := range declared[r.Function] {
			if r.Dir == "" || r.Dir == id.Dir {
				r.Locations = append(r.Locations, id)
			}
		}
		switch {
		case len(r.Locations) == 0:
			r.Error = "unresolved"
		case len(r.Locations) > 1:
			r.Error = "ambiguous"
		}
	}
	return out
}

// stripTestSuffix turns "p [p.test]" into "p".
func stripTestSuffix(importPath string) string {
	before, _, _ := strings.Cut(importPath, " [")
	return before
}

func workspaceModules(root string) ([]string, error) {
	out, err := goOutput(root, "list", "-m", "-f", "{{.Path}}")
	if err != nil {
		return nil, err
	}
	mods := strings.Fields(string(out))
	if len(mods) == 0 {
		return nil, fmt.Errorf("go list -m found no modules in %s", root)
	}
	return mods, nil
}

func goList(root string, args ...string) ([]goListPackage, error) {
	out, err := goOutput(root, args...)
	if err != nil {
		return nil, err
	}
	var pkgs []goListPackage
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p goListPackage
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("decode go list output: %w", err)
		}
		if !p.Standard {
			pkgs = append(pkgs, p)
		}
	}
	return pkgs, nil
}

func relSlash(root, dir string) (string, error) {
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
}

func goOutput(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func gitOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

// parseBenchmarkFile returns the benchmark functions in filename.
func parseBenchmarkFile(filename string) ([]string, error) {
	src, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}
	if !bytes.Contains(src, []byte("func Benchmark")) {
		return nil, nil
	}
	return parseBenchmarks(filename, src)
}

// parseBenchmarks returns the functions in src that `go test -bench` runs.
func parseBenchmarks(filename string, src []byte) ([]string, error) {
	f, err := parser.ParseFile(token.NewFileSet(), filename, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Type.TypeParams != nil || !isBenchmarkName(fn.Name.Name) {
			continue
		}
		params := fn.Type.Params.List
		if len(params) != 1 || len(params[0].Names) > 1 {
			continue
		}
		star, ok := params[0].Type.(*ast.StarExpr)
		if !ok {
			continue
		}
		if sel, ok := star.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "B" {
			out = append(out, fn.Name.Name)
		}
	}
	return out, nil
}

func isBenchmarkName(name string) bool {
	rest, ok := strings.CutPrefix(name, "Benchmark")
	if !ok {
		return false
	}
	if rest == "" {
		return true
	}
	r, _ := utf8.DecodeRuneInString(rest)
	return !unicode.IsLower(r)
}

// fileChange is one `git diff --name-status` entry. Old is the source of a
// rename or copy.
type fileChange struct {
	Status string
	Path   string
	Old    string
}

func parseNameStatus(out string) ([]fileChange, error) {
	if out == "" {
		return nil, nil
	}
	fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	var changes []fileChange
	for i := 0; i < len(fields); {
		status := fields[i]
		switch {
		case status == "":
			return nil, fmt.Errorf("empty status at field %d", i)
		case status[0] == 'R' || status[0] == 'C':
			if i+2 >= len(fields) {
				return nil, fmt.Errorf("status %s has fewer than two paths", status)
			}
			changes = append(changes, fileChange{Status: status[:1], Old: fields[i+1], Path: fields[i+2]})
			i += 3
		default:
			if i+1 >= len(fields) {
				return nil, fmt.Errorf("status %s has no path", status)
			}
			changes = append(changes, fileChange{Status: status, Path: fields[i+1]})
			i += 2
		}
	}
	return changes, nil
}

type changedPath struct {
	Path   string `json:"path"`
	Status string `json:"status,omitempty"`
	// Class is "doc", "workflow", "metadata", "package", or "full".
	Class   string `json:"class"`
	Package string `json:"package,omitempty"`
	Reason  string `json:"reason"`
}

type selectedBenchmark struct {
	benchmarkID
	Group   string   `json:"group"`
	Reasons []string `json:"reasons"`
}

// benchSelection is the JSON output of the selector.
type benchSelection struct {
	Mode      string   `json:"mode"`
	Reasons   []string `json:"reasons"`
	Target    string   `json:"target,omitempty"`
	MergeBase string   `json:"merge_base,omitempty"`
	Head      string   `json:"head,omitempty"`
	BaseGraph bool     `json:"base_graph"`
	GOOS      string   `json:"goos"`
	GOARCH    string   `json:"goarch"`
	GoVersion string   `json:"go_version"`

	Changed  []changedPath       `json:"changed"`
	Selected []selectedBenchmark `json:"selected"`
	// Registered is the number of resolved registered benchmarks.
	Registered int `json:"registered"`

	RegistrationErrors []registration `json:"registration_errors"`
	Added              []benchmarkID  `json:"added"`
	Removed            []benchmarkID  `json:"removed"`
	Moved              []string       `json:"moved"`

	// Impact maps each package to the registered benchmarks that depend on it.
	Impact     map[string][]string `json:"impact"`
	Validation []string            `json:"validation,omitempty"`
}

// registeredBenchmarks returns the resolved registered benchmarks of g, sorted.
func registeredBenchmarks(g *benchGraph) []selectedBenchmark {
	seen := map[benchmarkID]bool{}
	var out []selectedBenchmark
	for _, r := range g.Registrations {
		for _, id := range r.Locations {
			if !seen[id] {
				seen[id] = true
				out = append(out, selectedBenchmark{benchmarkID: id, Group: r.Group})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

// selectBenchmarks returns the registered benchmarks that changes require.
func selectBenchmarks(head, base *benchGraph, changes []fileChange) *benchSelection {
	sel := &benchSelection{BaseGraph: base != nil}
	graphs := []*benchGraph{head}
	if base != nil {
		graphs = append(graphs, base)
	}

	var full []string
	for _, g := range graphs {
		if len(g.Errors) > 0 {
			full = append(full, "the package graph is incomplete: "+g.Errors[0])
		}
	}
	if len(changes) == 0 {
		full = append(full, "the change set is empty or unknown")
	}

	changedPkgs := map[string]bool{}
	noBenchInput := true
	for _, c := range changes {
		paths := []string{c.Path}
		if c.Old != "" {
			paths = []string{c.Old, c.Path}
		}
		for _, p := range paths {
			cp := classifyBenchPath(p, graphs)
			cp.Status = c.Status
			sel.Changed = append(sel.Changed, cp)
			switch cp.Class {
			case "full":
				noBenchInput = false
				full = append(full, p+": "+cp.Reason)
			case "package":
				noBenchInput = false
				changedPkgs[cp.Package] = true
			}
		}
	}

	candidates := registeredBenchmarks(head)
	sel.Registered = len(candidates)
	for _, r := range head.Registrations {
		if r.Error != "" {
			sel.RegistrationErrors = append(sel.RegistrationErrors, r)
		}
	}
	sel.Added, sel.Removed, sel.Moved = diffRegistrations(head, base)
	sel.Impact = impactMap(head)

	switch {
	case len(full) > 0:
		selectFullSuite(sel, head, full[0])
		sel.Reasons = full
	case noBenchInput:
		sel.Mode = benchModeNone
		sel.Reasons = []string{"no changed path is a benchmark input"}
	default:
		sel.Mode = benchModeSelected
		sel.Reasons = []string{fmt.Sprintf("%d changed packages", len(changedPkgs))}
		for _, b := range candidates {
			if b.Reasons = benchReasons(b.benchmarkID, graphs, changedPkgs); len(b.Reasons) > 0 {
				sel.Selected = append(sel.Selected, b)
			}
		}
	}
	return sel
}

// classifyBenchPath returns the class of one changed path.
func classifyBenchPath(p string, graphs []*benchGraph) changedPath {
	cp := changedPath{Path: p}
	if slices.Contains(benchFullSuiteNames, path.Base(p)) {
		cp.Class, cp.Reason = "full", "module, workspace, or toolchain file"
		return cp
	}
	if !strings.HasSuffix(p, "_test.go") {
		for _, raw := range benchFullSuitePaths {
			if pat, err := parsePattern(raw); err == nil && pat.match(p) {
				cp.Class, cp.Reason = "full", "benchmark configuration, script, or selector"
				return cp
			}
		}
	}
	for _, raw := range benchMetadataPaths {
		if pat, err := parsePattern(raw); err == nil && pat.match(p) {
			cp.Class, cp.Reason = "metadata", "repository metadata"
			return cp
		}
	}
	for _, g := range graphs {
		if pkg, ok := g.Embedded[p]; ok {
			cp.Class, cp.Package, cp.Reason = "package", pkg, "embedded file"
			return cp
		}
	}
	if isBenchDoc(p) {
		cp.Class, cp.Reason = "doc", "documentation"
		return cp
	}
	if path.Ext(p) != ".go" {
		for _, raw := range benchWorkflowPaths {
			if pat, err := parsePattern(raw); err == nil && pat.match(p) {
				cp.Class, cp.Reason = "workflow", "CI workflow or tool configuration"
				return cp
			}
		}
	}
	if pkg, reason, ok := owningPackage(p, graphs); ok {
		cp.Class, cp.Package, cp.Reason = "package", pkg, reason
		return cp
	}
	cp.Class, cp.Reason = "full", "no package owns this path"
	return cp
}

// isBenchDoc reports whether p is a Markdown file or a doc.go file outside testdata.
func isBenchDoc(p string) bool {
	if slices.Contains(strings.Split(p, "/"), "testdata") {
		return false
	}
	return strings.EqualFold(path.Ext(p), ".md") || path.Base(p) == "doc.go"
}

// owningPackage returns the package whose directory or testdata directory holds p.
func owningPackage(p string, graphs []*benchGraph) (pkg, reason string, ok bool) {
	dir := path.Dir(p)
	for _, g := range graphs {
		if pkg, ok := g.PkgDirs[dir]; ok {
			return pkg, "file in package directory", true
		}
	}
	parts := strings.Split(dir, "/")
	if i := slices.Index(parts, "testdata"); i > 0 {
		owner := strings.Join(parts[:i], "/")
		for _, g := range graphs {
			if pkg, ok := g.PkgDirs[owner]; ok {
				return pkg, "test fixture", true
			}
		}
	}
	return "", "", false
}

// benchReasons returns why id must run, or nil.
func benchReasons(id benchmarkID, graphs []*benchGraph, changedPkgs map[string]bool) []string {
	var reasons []string
	if changedPkgs[id.Package] {
		reasons = append(reasons, "changed package")
	}
	for _, pkg := range slices.Sorted(maps.Keys(changedPkgs)) {
		if pkg == id.Package {
			continue
		}
		for _, g := range graphs {
			if g.Deps[id.Package][pkg] {
				reasons = append(reasons, "dependency "+pkg)
				break
			}
		}
	}
	return reasons
}

// impactMap maps each dd-trace-go package to the registered benchmarks that
// live in it or depend on it.
func impactMap(g *benchGraph) map[string][]string {
	out := map[string][]string{}
	for _, b := range registeredBenchmarks(g) {
		pkgs := []string{b.Package}
		for dep := range g.Deps[b.Package] {
			if strings.HasPrefix(dep, "github.com/DataDog/dd-trace-go/") {
				pkgs = append(pkgs, dep)
			}
		}
		for _, p := range pkgs {
			if !slices.Contains(out[p], b.String()) {
				out[p] = append(out[p], b.String())
			}
		}
	}
	for p := range out {
		sort.Strings(out[p])
	}
	return out
}

// diffRegistrations returns the registered benchmarks that head adds,
// removes, and moves, compared with base.
func diffRegistrations(head, base *benchGraph) (added, removed []benchmarkID, moved []string) {
	if base == nil {
		return nil, nil, nil
	}
	inHead := map[benchmarkID]bool{}
	for _, b := range registeredBenchmarks(head) {
		inHead[b.benchmarkID] = true
	}
	inBase := map[benchmarkID]bool{}
	for _, b := range registeredBenchmarks(base) {
		inBase[b.benchmarkID] = true
		if !inHead[b.benchmarkID] {
			removed = append(removed, b.benchmarkID)
		}
	}
	for _, b := range registeredBenchmarks(head) {
		if !inBase[b.benchmarkID] {
			added = append(added, b.benchmarkID)
		}
	}
	for _, a := range added {
		for _, r := range removed {
			if a.Function == r.Function {
				moved = append(moved, r.String()+" -> "+a.String())
			}
		}
	}
	return added, removed, moved
}

// benchOptions configures runBenchmarks.
type benchOptions struct {
	// Target is the ref to diff against. Empty means read paths from Changes.
	Target  string
	Changes io.Reader
	// FullReason, when set, selects every registered benchmark.
	FullReason string
	// OutDir, when set, receives the files that writeSelectionFiles writes.
	OutDir   string
	Validate bool
	JSON     bool
}

// runBenchmarks writes the benchmark selection report.
func runBenchmarks(root string, opts benchOptions, stdout io.Writer) error {
	head, err := loadBenchGraph(root)
	if err != nil {
		return err
	}

	var (
		base            *benchGraph
		fileList        []fileChange
		mergeBase, hsha string
		diffErr         error
	)
	switch {
	case opts.FullReason != "":
		// A full run ignores the diff, so skip the merge-base graph.
	case opts.Target != "":
		fileList, base, mergeBase, hsha, diffErr = diffAgainst(root, opts.Target)
	default:
		paths, err := readPaths(opts.Changes)
		if err != nil {
			return err
		}
		for _, p := range paths {
			fileList = append(fileList, fileChange{Path: p})
		}
	}

	sel := selectBenchmarks(head, base, fileList)
	switch {
	case opts.FullReason != "":
		selectFullSuite(sel, head, "full run requested: "+opts.FullReason)
	case diffErr != nil:
		selectFullSuite(sel, head, diffErr.Error())
	}
	sel.Target, sel.MergeBase, sel.Head = opts.Target, mergeBase, hsha

	env, err := goOutput(root, "env", "GOOS", "GOARCH", "GOVERSION")
	if err != nil {
		return err
	}
	if f := strings.Fields(string(env)); len(f) == 3 {
		sel.GOOS, sel.GOARCH, sel.GoVersion = f[0], f[1], f[2]
	}

	if opts.Validate {
		sel.Validation = validateBenchmarks(root, head)
	}
	// Write no selection files when an entry does not resolve. The group jobs
	// then run their full BENCHMARKS lists, and the gate reports the entry
	// that has no result.
	regErr := registrationError(sel)
	if opts.OutDir != "" && regErr == nil {
		if err := writeSelectionFiles(opts.OutDir, sel, head); err != nil {
			return err
		}
	}

	if opts.JSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(sel); err != nil {
			return err
		}
	} else {
		writeBenchExplain(stdout, sel)
	}
	return regErr
}

// registrationError returns an error that names each BENCHMARKS entry that
// does not resolve to exactly one benchmark, or nil.
func registrationError(sel *benchSelection) error {
	if len(sel.RegistrationErrors) == 0 {
		return nil
	}
	entries := make([]string, 0, len(sel.RegistrationErrors))
	for _, r := range sel.RegistrationErrors {
		entries = append(entries, r.Entry+" ("+r.Error+")")
	}
	return fmt.Errorf("%d BENCHMARKS entries do not resolve: %s", len(entries), strings.Join(entries, ", "))
}

// selectFullSuite switches sel to the full suite.
func selectFullSuite(sel *benchSelection, g *benchGraph, reason string) {
	sel.Mode, sel.Reasons, sel.Selected = benchModeFull, []string{reason}, nil
	for _, b := range registeredBenchmarks(g) {
		b.Reasons = []string{"safety fallback"}
		sel.Selected = append(sel.Selected, b)
	}
}

// diffAgainst returns the changes since the merge base with target, and the
// merge-base graph.
func diffAgainst(root, target string) (changes []fileChange, base *benchGraph, mergeBase, head string, err error) {
	if head, err = gitOutput(root, "rev-parse", "HEAD"); err != nil {
		return nil, nil, "", "", err
	}
	if mergeBase, err = gitOutput(root, "merge-base", target, "HEAD"); err != nil {
		return nil, nil, "", head, fmt.Errorf("find the merge base with %s: %w", target, err)
	}
	out, err := gitOutput(root, "diff", "--name-status", "-M", "-z", mergeBase, head)
	if err != nil {
		return nil, nil, mergeBase, head, err
	}
	if changes, err = parseNameStatus(out); err != nil {
		return nil, nil, mergeBase, head, err
	}

	tmp, err := os.MkdirTemp("", "ciselect-base-")
	if err != nil {
		return changes, nil, mergeBase, head, err
	}
	defer os.RemoveAll(tmp)
	wt := filepath.Join(tmp, "base")
	if _, err := gitOutput(root, "worktree", "add", "--detach", wt, mergeBase); err != nil {
		return changes, nil, mergeBase, head, fmt.Errorf("check out the merge base: %w", err)
	}
	defer gitOutput(root, "worktree", "remove", "--force", wt) //nolint:errcheck // best-effort cleanup
	if base, err = loadBenchGraph(wt); err != nil {
		return changes, nil, mergeBase, head, fmt.Errorf("build the merge-base graph: %w", err)
	}
	return changes, base, mergeBase, head, nil
}

// validateBenchmarks compares the registered benchmarks with `go test -list`.
func validateBenchmarks(root string, g *benchGraph) []string {
	want := map[string][]string{}
	for _, b := range registeredBenchmarks(g) {
		want[b.Package] = append(want[b.Package], b.Function)
	}
	var problems []string
	for _, pkg := range slices.Sorted(maps.Keys(want)) {
		out, err := goOutput(root, "test", "-run=^$", "-list", "^Benchmark", pkg)
		if err != nil {
			problems = append(problems, pkg+": "+err.Error())
			continue
		}
		listed := strings.Fields(string(out))
		if !slices.ContainsFunc(listed, isBenchmarkName) {
			problems = append(problems, pkg+": go test -list lists no benchmarks. TestMain can exit before it lists them.")
			continue
		}
		for _, fn := range want[pkg] {
			if !slices.Contains(listed, fn) {
				problems = append(problems, fmt.Sprintf("%s: go test -list does not list %s", pkg, fn))
			}
		}
	}
	return problems
}

func writeBenchExplain(w io.Writer, sel *benchSelection) {
	fmt.Fprintf(w, "Benchmark selection: %s\n", sel.Mode)
	for _, r := range sel.Reasons {
		fmt.Fprintf(w, "  - %s\n", r)
	}
	if sel.MergeBase != "" {
		fmt.Fprintf(w, "Compared %s (merge base with %s) to %s.\n", sel.MergeBase, sel.Target, sel.Head)
	}
	fmt.Fprintf(w, "Platform: %s/%s, %s. Merge-base graph: %t.\n", sel.GOOS, sel.GOARCH, sel.GoVersion, sel.BaseGraph)

	fmt.Fprintln(w, "\nChanged paths:")
	for _, c := range sel.Changed {
		fmt.Fprintf(w, "  %-60s %-8s %s %s\n", c.Path, c.Class, c.Package, c.Reason)
	}

	fmt.Fprintf(w, "\nSelected %d of %d registered benchmarks:\n", len(sel.Selected), sel.Registered)
	if sel.Mode != benchModeFull {
		for _, s := range sel.Selected {
			fmt.Fprintf(w, "  %s (%s): %s\n", s, s.Group, strings.Join(s.Reasons, ", "))
		}
	}
	for _, id := range sel.Added {
		fmt.Fprintf(w, "  added: %s (no baseline)\n", id)
	}
	for _, id := range sel.Removed {
		fmt.Fprintf(w, "  removed: %s\n", id)
	}
	for _, m := range sel.Moved {
		fmt.Fprintf(w, "  moved: %s\n", m)
	}

	fmt.Fprintf(w, "\nRegistration errors: %d\n", len(sel.RegistrationErrors))
	for _, r := range sel.RegistrationErrors {
		locs := make([]string, 0, len(r.Locations))
		for _, l := range r.Locations {
			locs = append(locs, l.Dir)
		}
		fmt.Fprintf(w, "  %s (%s): %s %s\n", r.Entry, r.Group, r.Error, strings.Join(locs, ", "))
	}
	for _, v := range sel.Validation {
		fmt.Fprintf(w, "  validation: %s\n", v)
	}
}

// benchItemsExt is the extension of the per-group item files.
const benchItemsExt = ".items"

// writeSelectionFiles writes selection.json, summary.txt, and one
// "<job>.items" file per group. It is empty when the group has no
// selected benchmark.
func writeSelectionFiles(dir string, sel *benchSelection, g *benchGraph) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(sel, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "selection.json"), data, 0o644); err != nil {
		return err
	}
	summary, err := os.Create(filepath.Join(dir, "summary.txt"))
	if err != nil {
		return err
	}
	writeBenchExplain(summary, sel)
	if err := summary.Close(); err != nil {
		return err
	}

	items := map[string][]string{}
	for _, r := range g.Registrations {
		items[r.Group] = nil
	}
	for _, s := range sel.Selected {
		items[s.Group] = append(items[s.Group], s.String())
	}
	for group, list := range items {
		name := filepath.Join(dir, group+benchItemsExt)
		if err := os.WriteFile(name, []byte(strings.Join(list, "|")), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// benchResultName returns the candidate result file that the runner writes
// for item in group.
func benchResultName(groupID, item string) string {
	return "candidate-" + groupID + "-" + strings.ReplaceAll(item, "/", "_") + "-go-bench.txt"
}

// benchManifest is one "<job>.txt" manifest that a group job writes
type benchManifest struct {
	Pipeline string
	Group    string
	Items    []string
}

func readBenchManifest(name string) (benchManifest, error) {
	f, err := os.Open(name)
	if err != nil {
		return benchManifest{}, err
	}
	defer f.Close()
	var m benchManifest
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
		case strings.HasPrefix(line, "pipeline="):
			m.Pipeline = strings.TrimPrefix(line, "pipeline=")
		case strings.HasPrefix(line, "group="):
			m.Group = strings.TrimPrefix(line, "group=")
		default:
			m.Items = append(m.Items, line)
		}
	}
	return m, sc.Err()
}

// checkBenchResults checks that manifests holds a manifest from pipeline for
// every group job in microBenchPath, and that results holds a candidate
// result for every manifest item.
func checkBenchResults(root, results, manifests, pipeline string, w io.Writer) error {
	src, err := os.ReadFile(filepath.Join(root, microBenchPath))
	if err != nil {
		return err
	}
	regs, err := parseRegistrations(src)
	if err != nil {
		return err
	}
	groups := map[string]bool{}
	for _, r := range regs {
		groups[r.Group] = true
	}

	found := map[string]bool{}
	err = filepath.WalkDir(results, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			found[d.Name()] = true
		}
		return err
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	expected, missing := 0, 0
	for _, job := range slices.Sorted(maps.Keys(groups)) {
		m, err := readBenchManifest(filepath.Join(manifests, job+".txt"))
		switch {
		case err != nil:
			fmt.Fprintf(w, "%s: no manifest: %v\n", job, err)
			missing++
			continue
		case pipeline != "" && m.Pipeline != pipeline:
			fmt.Fprintf(w, "%s: manifest is from pipeline %q, want %q\n", job, m.Pipeline, pipeline)
			missing++
			continue
		}
		fmt.Fprintf(w, "%s: %d benchmarks\n", job, len(m.Items))
		for _, item := range m.Items {
			expected++
			if name := benchResultName(m.Group, item); !found[name] {
				fmt.Fprintf(w, "  missing result %s\n", name)
				missing++
			}
		}
	}
	fmt.Fprintf(w, "expected=%d missing=%d\n", expected, missing)
	if missing > 0 {
		return fmt.Errorf("%d benchmark results or manifests are missing", missing)
	}
	return nil
}
