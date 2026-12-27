// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// checkOptions configures the required-module-tags check.
type checkOptions struct {
	root            string
	base            string
	head            string
	remote          string
	version         string
	fork            bool
	excludedModules []string
	untaggedModules []string
	excludedDirs    []string
}

type tagProblemKind int

const (
	problemMissing tagProblemKind = iota
	problemTreeMismatch
	problemMissingDir
	problemModulePathMismatch
	problemUntagged
	problemInvalidTag
	problemVersionMismatch
)

type tagProblem struct {
	dir           string
	modPath       string
	taggedModPath string
	version       string
	tag           string
	kind          tagProblemKind
	tagSHA        string
	headSHA       string
	baseVersion   string
	headVersion   string
	requiredBy    []string
}

type checkResult struct {
	version      string
	headSHA      string
	trackedCount int
	problems     []tagProblem
}

type moduleEntry struct {
	dir string // slash-separated path relative to root, or "." for the root module
	mod GoMod
}

var (
	// majorVersionSuffixRe strips a Go module major-version suffix (/v2, /v3, ...).
	majorVersionSuffixRe = regexp.MustCompile(`/v\d+$`)

	// versionTagValueRe extracts the quoted value of var Tag in version.go.
	versionTagValueRe = regexp.MustCompile(`(?m)^\s*var\s+Tag\s*=\s*"([^"]+)"`)

	// safeTagRe matches module tag names containing only safe characters.
	safeTagRe = regexp.MustCompile(`^[A-Za-z0-9._/+-]+$`)
)

// runCheckRequiredTags checks that every in-repo module reachable from a public
// module at the base branch's version.Tag has its tag on the remote. For any
// module added since base, the tag's directory tree must also match head.
//
// It returns exit code 0 when all checks pass, 1 when a required tag is missing
// or invalid or has a mismatched tree, and 2 on an operational error.
func runCheckRequiredTags(opts checkOptions, outW, errW io.Writer) int {
	res, err := checkRequiredTags(opts)
	if err != nil {
		fmt.Fprintf(errW, "error: %v\n", err)
		return 2
	}
	writeCheckResult(outW, opts, res)
	if len(res.problems) > 0 {
		return 1
	}
	return 0
}

func checkRequiredTags(opts checkOptions) (checkResult, error) {
	if opts.base == "" {
		return checkResult{}, errors.New("-base is required with -check-required-tags")
	}
	if opts.head == "" {
		opts.head = "HEAD"
	}
	if opts.remote == "" {
		opts.remote = "origin"
	}

	headSHA, err := gitOutput(opts.root, "rev-parse", "--verify", opts.head+"^{commit}")
	if err != nil {
		return checkResult{}, fmt.Errorf("resolve head %q: %w", opts.head, err)
	}
	headSHA = strings.TrimSpace(headSHA)

	version := opts.version
	var versions []string
	if version == "" {
		baseVersion, err := readVersionTagAtRef(opts.root, opts.base)
		if err != nil {
			return checkResult{}, err
		}
		headVersion, err := readVersionTagAtRef(opts.root, headSHA)
		if err != nil {
			return checkResult{}, err
		}
		if headVersion != baseVersion {
			if cmp, ok := compareSemver(headVersion, baseVersion); ok && cmp > 0 {
				// Intentional version bump PR (e.g. v2.13.0-dev -> v2.14.0-dev):
				// check both the new version and any remaining base-version requirements.
				version = headVersion
				versions = []string{headVersion, baseVersion}
			} else {
				return checkResult{
					version: baseVersion,
					headSHA: headSHA,
					problems: []tagProblem{{
						kind:        problemVersionMismatch,
						headSHA:     headSHA,
						baseVersion: baseVersion,
						headVersion: headVersion,
					}},
				}, nil
			}
		} else {
			version = baseVersion
			versions = []string{baseVersion}
		}
	} else {
		versions = []string{version}
	}

	entries, rootEntry, err := discoverModulesAtRef(opts.root, headSHA, opts.excludedDirs, opts.excludedModules)
	if err != nil {
		return checkResult{}, err
	}

	allItems := findTrackedModulesForVersions(entries, rootEntry.mod.Module.Path, versions, opts.excludedModules, opts.untaggedModules)
	if len(allItems) == 0 {
		return checkResult{version: version, headSHA: headSHA}, nil
	}

	baseDirs, err := goModDirsAtRef(opts.root, opts.base)
	if err != nil {
		return checkResult{}, err
	}

	var problems []tagProblem
	var checkItems []trackedModuleVersion
	var wantTags []string
	for _, item := range allItems {
		if slices.Contains(opts.untaggedModules, item.modPath) {
			problems = append(problems, tagProblem{
				dir:        item.dir,
				modPath:    item.modPath,
				version:    item.version,
				kind:       problemUntagged,
				headSHA:    headSHA,
				requiredBy: item.requiredBy,
			})
			continue
		}
		if !safeTagRe.MatchString(item.tag) {
			problems = append(problems, tagProblem{
				dir:        item.dir,
				modPath:    item.modPath,
				version:    item.version,
				tag:        item.tag,
				kind:       problemInvalidTag,
				headSHA:    headSHA,
				requiredBy: item.requiredBy,
			})
			continue
		}
		checkItems = append(checkItems, item)
		wantTags = append(wantTags, item.tag)
	}

	var remoteTags map[string]string
	if len(wantTags) > 0 {
		remoteTags, err = listRemoteTagCommits(opts.root, opts.remote, wantTags)
		if err != nil {
			return checkResult{}, err
		}
	}

	type presentTagItem struct {
		item   trackedModuleVersion
		tagSHA string
	}
	var present []presentTagItem
	neededCommits := make(map[string]string) // tagSHA -> one tag ref name
	for _, item := range checkItems {
		tagSHA, ok := remoteTags[item.tag]
		if !ok {
			if !isValidGitTagRef(opts.root, item.tag) {
				problems = append(problems, tagProblem{
					dir:        item.dir,
					modPath:    item.modPath,
					version:    item.version,
					tag:        item.tag,
					kind:       problemInvalidTag,
					headSHA:    headSHA,
					requiredBy: item.requiredBy,
				})
				continue
			}
			problems = append(problems, tagProblem{
				dir:        item.dir,
				version:    item.version,
				tag:        item.tag,
				kind:       problemMissing,
				headSHA:    headSHA,
				requiredBy: item.requiredBy,
			})
			continue
		}
		present = append(present, presentTagItem{item: item, tagSHA: tagSHA})
		if tagSHA != headSHA {
			if _, seen := neededCommits[tagSHA]; !seen {
				neededCommits[tagSHA] = item.tag
			}
		}
	}

	if err := ensureTagCommitsFetched(opts.root, opts.remote, neededCommits); err != nil {
		return checkResult{}, err
	}

	goModSpecs := make([]string, 0, len(present))
	for _, p := range present {
		goModSpecs = append(goModSpecs, moduleGoModSpec(p.tagSHA, p.item.dir))
	}
	goModBlobs, err := readGitBlobsBatchOptional(opts.root, goModSpecs)
	if err != nil {
		return checkResult{}, err
	}

	for _, p := range present {
		spec := moduleGoModSpec(p.tagSHA, p.item.dir)
		blob, exists := goModBlobs[spec]
		if !exists {
			problems = append(problems, tagProblem{
				dir:        p.item.dir,
				version:    p.item.version,
				tag:        p.item.tag,
				kind:       problemMissingDir,
				tagSHA:     p.tagSHA,
				headSHA:    headSHA,
				requiredBy: p.item.requiredBy,
			})
			continue
		}
		taggedMod, parseErr := parseGoMod(bytes.NewReader(blob))
		if parseErr != nil || taggedMod.Module.Path != p.item.modPath {
			problems = append(problems, tagProblem{
				dir:           p.item.dir,
				modPath:       p.item.modPath,
				taggedModPath: taggedMod.Module.Path,
				version:       p.item.version,
				tag:           p.item.tag,
				kind:          problemModulePathMismatch,
				tagSHA:        p.tagSHA,
				headSHA:       headSHA,
				requiredBy:    p.item.requiredBy,
			})
			continue
		}

		// For modules that the PR adds, verify that the tagged module files
		// match the PR head (excluding nested submodules). A rebase that does
		// not touch the module keeps the same files and still passes.
		_, existedOnBase := baseDirs[p.item.dir]
		if !existedOnBase && p.tagSHA != headSHA {
			cmp, err := compareModuleTree(opts.root, p.tagSHA, headSHA, p.item.dir)
			if err != nil {
				return checkResult{}, fmt.Errorf("compare tree for %s: %w", p.item.tag, err)
			}
			if cmp == treeMismatch {
				problems = append(problems, tagProblem{
					dir:        p.item.dir,
					version:    p.item.version,
					tag:        p.item.tag,
					kind:       problemTreeMismatch,
					tagSHA:     p.tagSHA,
					headSHA:    headSHA,
					requiredBy: p.item.requiredBy,
				})
			}
		}
	}

	return checkResult{
		version:      version,
		headSHA:      headSHA,
		trackedCount: len(allItems),
		problems:     problems,
	}, nil
}

// moduleNamespace returns the import-path prefix shared by all modules in the
// repository, derived by stripping any major-version suffix from rootModulePath.
func moduleNamespace(rootModulePath string) string {
	return majorVersionSuffixRe.ReplaceAllString(rootModulePath, "") + "/"
}

// isPublicModule reports whether an external Go module can download this module
// directly. It shares autoreleasetagger's exclusion and untagged module lists
// so the two tools stay aligned.
func isPublicModule(relDir, modPath, rootModulePath string, excludedModules, untaggedModules []string) bool {
	if modPath != rootModulePath && !strings.HasPrefix(modPath, moduleNamespace(rootModulePath)) {
		return false
	}
	if slices.Contains(excludedModules, modPath) || slices.Contains(untaggedModules, modPath) {
		return false
	}
	if relDir == "." {
		return true
	}
	parts := strings.Split(relDir, "/")
	if parts[0] == "scripts" || parts[0] == "tools" {
		return false
	}
	for _, seg := range parts {
		if seg == "internal" || seg == "testdata" || seg == "test" {
			return false
		}
		if strings.HasPrefix(seg, "_") || strings.HasPrefix(seg, ".") {
			return false
		}
	}
	return true
}

type trackedModuleVersion struct {
	dir        string
	version    string
	tag        string
	modPath    string
	requiredBy []string
}

// findTrackedModulesForVersions walks requirement edges across all target
// versions together starting from all public modules, retaining the required
// version on each reached edge.
func findTrackedModulesForVersions(
	entries map[string]moduleEntry,
	rootModulePath string,
	versions []string,
	excludedModules, untaggedModules []string,
) []trackedModuleVersion {
	versionSet := make(map[string]struct{}, len(versions))
	for _, v := range versions {
		versionSet[v] = struct{}{}
	}

	queue := make([]moduleEntry, 0, len(entries))
	visited := make(map[string]bool, len(entries))
	for _, e := range entries {
		if isPublicModule(e.dir, e.mod.Module.Path, rootModulePath, excludedModules, untaggedModules) {
			queue = append(queue, e)
			visited[e.dir] = true
		}
	}

	type trackedKey struct {
		dir     string
		version string
	}
	reached := make(map[trackedKey]moduleEntry)
	reqSets := make(map[trackedKey]map[string]struct{})

	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]

		for _, req := range curr.mod.Require {
			if _, ok := versionSet[req.Version]; !ok {
				continue
			}
			target, ok := entries[req.Path]
			if !ok {
				continue
			}
			key := trackedKey{dir: target.dir, version: req.Version}
			reached[key] = target
			if reqSets[key] == nil {
				reqSets[key] = make(map[string]struct{})
			}
			reqSets[key][curr.dir] = struct{}{}
			if !visited[target.dir] {
				visited[target.dir] = true
				queue = append(queue, target)
			}
		}
	}

	keys := make([]trackedKey, 0, len(reached))
	for k := range reached {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b trackedKey) int {
		if c := strings.Compare(a.version, b.version); c != 0 {
			return c
		}
		return strings.Compare(a.dir, b.dir)
	})

	items := make([]trackedModuleVersion, 0, len(keys))
	for _, k := range keys {
		list := make([]string, 0, len(reqSets[k]))
		for r := range reqSets[k] {
			list = append(list, r)
		}
		slices.Sort(list)
		items = append(items, trackedModuleVersion{
			dir:        k.dir,
			version:    k.version,
			tag:        moduleTagName(k.dir, k.version),
			modPath:    reached[k].mod.Module.Path,
			requiredBy: list,
		})
	}
	return items
}

// findTrackedModules walks requirement edges at version starting from all
// public modules. It returns the set of reached in-repo module directories and
// the sorted list of modules that require each one.
func findTrackedModules(
	entries map[string]moduleEntry,
	rootModulePath, version string,
	excludedModules, untaggedModules []string,
) (map[string]moduleEntry, map[string][]string) {
	items := findTrackedModulesForVersions(entries, rootModulePath, []string{version}, excludedModules, untaggedModules)
	tracked := make(map[string]moduleEntry, len(items))
	requiredBy := make(map[string][]string, len(items))
	for _, it := range items {
		tracked[it.dir] = entries[it.modPath]
		requiredBy[it.dir] = it.requiredBy
	}
	return tracked, requiredBy
}

func moduleTagName(relDir, version string) string {
	if relDir == "." {
		return version
	}
	return relDir + "/" + version
}

// discoverModulesAtRef reads all non-excluded go.mod files from the git tree at
// ref using a single ls-tree and a single cat-file --batch call, so module
// discovery always matches the resolved head commit regardless of working-tree
// state.
func discoverModulesAtRef(root, ref string, excludedDirs, excludedModules []string) (map[string]moduleEntry, moduleEntry, error) {
	out, err := gitOutput(root, "ls-tree", "-r", "--name-only", "-z", ref)
	if err != nil {
		return nil, moduleEntry{}, fmt.Errorf("list files at %s: %w", ref, err)
	}

	var modFiles []string
	for relPath := range strings.SplitSeq(out, "\x00") {
		if relPath == "" || path.Base(relPath) != "go.mod" {
			continue
		}
		relDir := path.Dir(relPath)
		if isDirExcluded(root, relDir, excludedDirs) {
			continue
		}
		modFiles = append(modFiles, relPath)
	}

	blobs, err := readGitBlobsBatch(root, ref, modFiles)
	if err != nil {
		return nil, moduleEntry{}, err
	}

	entries := make(map[string]moduleEntry, len(modFiles))
	var rootEntry moduleEntry
	var foundRoot bool
	for _, relPath := range modFiles {
		mod, err := parseGoMod(bytes.NewReader(blobs[relPath]))
		if err != nil {
			return nil, moduleEntry{}, fmt.Errorf("parse %s:%s: %w", ref, relPath, err)
		}
		if slices.Contains(excludedModules, mod.Module.Path) {
			continue
		}
		relDir := path.Dir(relPath)
		mod.dir = filepath.Join(root, filepath.FromSlash(relDir))
		entry := moduleEntry{dir: relDir, mod: mod}
		entries[mod.Module.Path] = entry
		if relDir == "." {
			rootEntry = entry
			foundRoot = true
		}
	}
	if !foundRoot {
		return nil, moduleEntry{}, fmt.Errorf("root go.mod not found at %s", ref)
	}
	return entries, rootEntry, nil
}

func isDirExcluded(root, relDir string, excludedDirs []string) bool {
	if len(excludedDirs) == 0 {
		return false
	}
	cur := root
	if relDir != "." {
		cur = filepath.Join(root, filepath.FromSlash(relDir))
	}
	for {
		if containsPath(excludedDirs, cur) {
			return true
		}
		if cur == root {
			return false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}

func readGitBlobsBatch(root, ref string, relPaths []string) (map[string][]byte, error) {
	if len(relPaths) == 0 {
		return map[string][]byte{}, nil
	}
	var stdin bytes.Buffer
	for _, p := range relPaths {
		stdin.WriteString(ref)
		stdin.WriteByte(':')
		stdin.WriteString(p)
		stdin.WriteByte('\n')
	}
	cmd := exec.Command("git", "cat-file", "--batch")
	cmd.Dir = root
	cmd.Stdin = &stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("read go.mod blobs at %s: %w: %s", ref, err, msg)
		}
		return nil, fmt.Errorf("read go.mod blobs at %s: %w", ref, err)
	}

	r := bufio.NewReader(&stdout)
	blobs := make(map[string][]byte, len(relPaths))
	for _, p := range relPaths {
		header, err := r.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("read cat-file header for %s:%s: %w", ref, p, err)
		}
		header = strings.TrimSuffix(header, "\n")
		fields := strings.Fields(header)
		if len(fields) < 3 || fields[1] == "missing" {
			return nil, fmt.Errorf("unexpected cat-file header for %s:%s: %q", ref, p, header)
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil {
			return nil, fmt.Errorf("parse blob size for %s:%s: %w", ref, p, err)
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(r, data); err != nil {
			return nil, fmt.Errorf("read blob body for %s:%s: %w", ref, p, err)
		}
		if _, err := r.ReadByte(); err != nil {
			return nil, fmt.Errorf("read blob delimiter for %s:%s: %w", ref, p, err)
		}
		blobs[p] = data
	}
	return blobs, nil
}

// compareSemver compares two semantic versions (e.g. v2.13.0-dev vs v2.14.0-dev).
// It returns (-1, true), (0, true), or (1, true) when both versions are valid,
// and (0, false) otherwise.
func compareSemver(a, b string) (int, bool) {
	pa, ok := parseSemver(a)
	if !ok {
		return 0, false
	}
	pb, ok := parseSemver(b)
	if !ok {
		return 0, false
	}
	if pa.major != pb.major {
		return cmpInt(pa.major, pb.major), true
	}
	if pa.minor != pb.minor {
		return cmpInt(pa.minor, pb.minor), true
	}
	if pa.patch != pb.patch {
		return cmpInt(pa.patch, pb.patch), true
	}
	if pa.pre == pb.pre {
		return 0, true
	}
	if pa.pre == "" {
		return 1, true
	}
	if pb.pre == "" {
		return -1, true
	}
	aParts := strings.Split(pa.pre, ".")
	bParts := strings.Split(pb.pre, ".")
	for i := 0; i < len(aParts) && i < len(bParts); i++ {
		if aParts[i] == bParts[i] {
			continue
		}
		ai, aNum := strconv.Atoi(aParts[i])
		bi, bNum := strconv.Atoi(bParts[i])
		switch {
		case aNum == nil && bNum == nil:
			return cmpInt(ai, bi), true
		case aNum == nil:
			return -1, true
		case bNum == nil:
			return 1, true
		default:
			return strings.Compare(aParts[i], bParts[i]), true
		}
	}
	return cmpInt(len(aParts), len(bParts)), true
}

type semverParts struct {
	major int
	minor int
	patch int
	pre   string
}

func parseSemver(s string) (semverParts, bool) {
	s = strings.TrimPrefix(s, "v")
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}
	var pre string
	if core, rest, ok := strings.Cut(s, "-"); ok {
		s = core
		pre = rest
	}
	nums := strings.Split(s, ".")
	if len(nums) != 3 {
		return semverParts{}, false
	}
	maj, err1 := strconv.Atoi(nums[0])
	min, err2 := strconv.Atoi(nums[1])
	pat, err3 := strconv.Atoi(nums[2])
	if err1 != nil || err2 != nil || err3 != nil || maj < 0 || min < 0 || pat < 0 {
		return semverParts{}, false
	}
	return semverParts{major: maj, minor: min, patch: pat, pre: pre}, true
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

// parseGoModFile extracts the module path and require directives from a go.mod
// file without spawning an external process.
func parseGoModFile(filePath string) (GoMod, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return GoMod{}, err
	}
	defer f.Close()

	mod, err := parseGoMod(f)
	if err != nil {
		return GoMod{}, err
	}
	mod.dir = filepath.Dir(filePath)
	return mod, nil
}

func parseGoMod(r io.Reader) (GoMod, error) {
	var mod GoMod
	inRequireBlock := false

	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := stripGoModComment(scanner.Text())
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		if inRequireBlock {
			if line == ")" {
				inRequireBlock = false
				continue
			}
			req, ok, err := parseRequireSpec(line)
			if err != nil {
				return GoMod{}, err
			}
			if ok {
				mod.Require = append(mod.Require, req)
			}
			continue
		}

		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "module":
			if len(fields) < 2 {
				return GoMod{}, fmt.Errorf("malformed module directive: %q", line)
			}
			p, err := unquoteGoModToken(fields[1])
			if err != nil {
				return GoMod{}, err
			}
			mod.Module.Path = p
		case "require":
			rest := strings.TrimSpace(strings.TrimPrefix(line, "require"))
			if rest == "(" {
				inRequireBlock = true
				continue
			}
			if strings.HasPrefix(rest, "(") && strings.HasSuffix(rest, ")") {
				inner := strings.TrimSpace(rest[1 : len(rest)-1])
				if inner != "" {
					req, ok, err := parseRequireSpec(inner)
					if err != nil {
						return GoMod{}, err
					}
					if ok {
						mod.Require = append(mod.Require, req)
					}
				}
				continue
			}
			req, ok, err := parseRequireSpec(rest)
			if err != nil {
				return GoMod{}, err
			}
			if ok {
				mod.Require = append(mod.Require, req)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return GoMod{}, err
	}
	if mod.Module.Path == "" {
		return GoMod{}, errors.New("missing module directive")
	}
	return mod, nil
}

func stripGoModComment(line string) string {
	inQuote := byte(0)
	for i := 0; i < len(line); i++ {
		c := line[i]
		if inQuote != 0 {
			if c == '\\' && inQuote == '"' && i+1 < len(line) {
				i++
				continue
			}
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		if c == '"' || c == '`' {
			inQuote = c
			continue
		}
		if c == '/' && i+1 < len(line) && line[i+1] == '/' {
			return line[:i]
		}
	}
	return line
}

func parseRequireSpec(spec string) (Require, bool, error) {
	fields := strings.Fields(spec)
	if len(fields) < 2 {
		return Require{}, false, nil
	}
	p, err := unquoteGoModToken(fields[0])
	if err != nil {
		return Require{}, false, err
	}
	v, err := unquoteGoModToken(fields[1])
	if err != nil {
		return Require{}, false, err
	}
	return Require{Path: p, Version: v}, true, nil
}

func unquoteGoModToken(tok string) (string, error) {
	if len(tok) >= 2 && (tok[0] == '"' || tok[0] == '`') {
		return strconv.Unquote(tok)
	}
	return tok, nil
}

func readVersionTagAtRef(root, ref string) (string, error) {
	spec := ref + ":" + filepath.ToSlash(versionFileRelPath)
	out, err := gitOutput(root, "show", spec)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", spec, err)
	}
	m := versionTagValueRe.FindStringSubmatch(out)
	if m == nil {
		return "", fmt.Errorf("var Tag not found in %s", spec)
	}
	return m[1], nil
}

func goModDirsAtRef(root, ref string) (map[string]struct{}, error) {
	out, err := gitOutput(root, "ls-tree", "-r", "--name-only", ref)
	if err != nil {
		return nil, fmt.Errorf("list files at %s: %w", ref, err)
	}
	dirs := make(map[string]struct{})
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if path.Base(line) != "go.mod" {
			continue
		}
		dirs[path.Dir(line)] = struct{}{}
	}
	return dirs, nil
}

func isValidGitTagRef(root, tag string) bool {
	if !safeTagRe.MatchString(tag) {
		return false
	}
	_, err := gitOutput(root, "check-ref-format", "refs/tags/"+tag)
	return err == nil
}

func listRemoteTagCommits(root, remote string, wantTags []string) (map[string]string, error) {
	args := make([]string, 0, 3+2*len(wantTags))
	args = append(args, "ls-remote", "--tags", remote)
	for _, tag := range wantTags {
		args = append(args, "refs/tags/"+tag, "refs/tags/"+tag+"^{}")
	}
	out, err := gitOutput(root, args...)
	if err != nil {
		return nil, fmt.Errorf("list remote tags on %s: %w", remote, err)
	}
	return parseRemoteTagCommits(out), nil
}

func parseRemoteTagCommits(out string) map[string]string {
	tags := make(map[string]string)
	peeled := make(map[string]bool)
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		sha, ref, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		name, ok := strings.CutPrefix(ref, "refs/tags/")
		if !ok {
			continue
		}
		if base, isPeeled := strings.CutSuffix(name, "^{}"); isPeeled {
			tags[base] = sha
			peeled[base] = true
			continue
		}
		if !peeled[name] {
			tags[name] = sha
		}
	}
	return tags
}

type treeCompareResult int

const (
	treeMatch treeCompareResult = iota
	treeMismatch
)

func isShallowRepo(root string) bool {
	out, err := gitOutput(root, "rev-parse", "--is-shallow-repository")
	return err == nil && strings.TrimSpace(out) == "true"
}

func readGitBlobsBatchOptional(root string, specs []string) (map[string][]byte, error) {
	if len(specs) == 0 {
		return map[string][]byte{}, nil
	}
	var stdin bytes.Buffer
	for _, s := range specs {
		stdin.WriteString(s)
		stdin.WriteByte('\n')
	}
	cmd := exec.Command("git", "cat-file", "--batch")
	cmd.Dir = root
	cmd.Stdin = &stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("read git blobs: %w: %s", err, msg)
		}
		return nil, fmt.Errorf("read git blobs: %w", err)
	}

	r := bufio.NewReader(&stdout)
	blobs := make(map[string][]byte, len(specs))
	for _, s := range specs {
		header, err := r.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("read cat-file header for %s: %w", s, err)
		}
		header = strings.TrimSuffix(header, "\n")
		if strings.HasSuffix(header, " missing") {
			continue
		}
		fields := strings.Fields(header)
		if len(fields) < 3 {
			return nil, fmt.Errorf("unexpected cat-file header for %s: %q", s, header)
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil {
			return nil, fmt.Errorf("parse blob size for %s: %w", s, err)
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(r, data); err != nil {
			return nil, fmt.Errorf("read blob body for %s: %w", s, err)
		}
		if _, err := r.ReadByte(); err != nil {
			return nil, fmt.Errorf("read blob delimiter for %s: %w", s, err)
		}
		blobs[s] = data
	}
	return blobs, nil
}

func moduleGoModSpec(commit, dir string) string {
	if dir == "." {
		return commit + ":go.mod"
	}
	return commit + ":" + dir + "/go.mod"
}

func gitObjectsExistBatch(root string, specs []string) (map[string]bool, error) {
	if len(specs) == 0 {
		return map[string]bool{}, nil
	}
	var stdin bytes.Buffer
	for _, s := range specs {
		stdin.WriteString(s)
		stdin.WriteByte('\n')
	}
	cmd := exec.Command("git", "cat-file", "--batch-check")
	cmd.Dir = root
	cmd.Stdin = &stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("check git objects: %w: %s", err, msg)
		}
		return nil, fmt.Errorf("check git objects: %w", err)
	}
	exists := make(map[string]bool, len(specs))
	lines := strings.Split(strings.TrimSuffix(stdout.String(), "\n"), "\n")
	for i, s := range specs {
		if i >= len(lines) {
			break
		}
		exists[s] = !strings.HasSuffix(lines[i], " missing")
	}
	return exists, nil
}

func ensureTagCommitsFetched(root, remote string, needed map[string]string) error {
	if len(needed) == 0 {
		return nil
	}
	specs := make([]string, 0, len(needed))
	shas := make([]string, 0, len(needed))
	for sha := range needed {
		shas = append(shas, sha)
	}
	slices.Sort(shas)
	for _, sha := range shas {
		specs = append(specs, sha+"^{commit}")
	}
	present, err := gitObjectsExistBatch(root, specs)
	if err != nil {
		return err
	}
	var missingSHAs []string
	var refs []string
	for _, sha := range shas {
		if !present[sha+"^{commit}"] {
			missingSHAs = append(missingSHAs, sha)
			refs = append(refs, "refs/tags/"+needed[sha])
		}
	}
	if len(refs) == 0 {
		return nil
	}
	fetchArgs := []string{"fetch", "--no-tags"}
	if isShallowRepo(root) {
		fetchArgs = append(fetchArgs, "--depth=1")
	}
	fetchArgs = append(fetchArgs, remote)
	fetchArgs = append(fetchArgs, refs...)
	if _, err := gitOutput(root, fetchArgs...); err != nil {
		return fmt.Errorf("fetch tagged refs %v: %w", refs, err)
	}
	verifySpecs := make([]string, 0, len(missingSHAs))
	for _, sha := range missingSHAs {
		verifySpecs = append(verifySpecs, sha+"^{commit}")
	}
	verified, err := gitObjectsExistBatch(root, verifySpecs)
	if err != nil {
		return err
	}
	for _, sha := range missingSHAs {
		if !verified[sha+"^{commit}"] {
			return fmt.Errorf("tagged commit %s not found after fetching refs/tags/%s", sha, needed[sha])
		}
	}
	return nil
}

func compareModuleTree(root, tagSHA, headSHA, dir string) (treeCompareResult, error) {
	tagManifest, err := moduleFileManifest(root, tagSHA, dir)
	if err != nil {
		return treeMismatch, err
	}
	headManifest, err := moduleFileManifest(root, headSHA, dir)
	if err != nil {
		return treeMismatch, err
	}
	if slices.Equal(tagManifest, headManifest) {
		return treeMatch, nil
	}
	return treeMismatch, nil
}

// moduleFileManifest returns the sorted git ls-tree entries belonging to the Go
// module at dir in commit, excluding files inside nested submodules (any
// subdirectory containing its own go.mod).
func moduleFileManifest(root, commit, dir string) ([]string, error) {
	out, err := gitOutput(root, "ls-tree", "-r", "-z", treeSpec(commit, dir))
	if err != nil {
		return nil, err
	}
	type treeEntry struct {
		raw  string
		path string
	}
	var all []treeEntry
	var nestedPrefixes []string
	for rec := range strings.SplitSeq(out, "\x00") {
		if rec == "" {
			continue
		}
		_, filePath, ok := strings.Cut(rec, "\t")
		if !ok {
			continue
		}
		all = append(all, treeEntry{raw: rec, path: filePath})
		if filePath != "go.mod" && path.Base(filePath) == "go.mod" {
			nestedPrefixes = append(nestedPrefixes, path.Dir(filePath)+"/")
		}
	}
	manifest := make([]string, 0, len(all))
	for _, e := range all {
		excluded := false
		for _, pfx := range nestedPrefixes {
			if strings.HasPrefix(e.path, pfx) {
				excluded = true
				break
			}
		}
		if !excluded {
			manifest = append(manifest, e.raw)
		}
	}
	slices.Sort(manifest)
	return manifest, nil
}

func treeSpec(commit, dir string) string {
	if dir == "." {
		return commit + "^{tree}"
	}
	return commit + ":" + dir
}

func gitOutput(dir string, args ...string) (string, error) {
	out, err := runCommandWithOutput(dir, "git", args...)
	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			if stderr := strings.TrimSpace(string(exitErr.Stderr)); stderr != "" {
				return "", fmt.Errorf("%w: %s", err, stderr)
			}
		}
		return "", err
	}
	return out, nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func writeCheckResult(w io.Writer, opts checkOptions, res checkResult) {
	if len(res.problems) == 0 {
		fmt.Fprintf(w, "ok: all %d required %s module tags exist on %s\n", res.trackedCount, res.version, opts.remote)
		return
	}

	var missingHead, missingOlder, mismatched, missingDir []tagProblem
	for _, p := range res.problems {
		reqList := strings.Join(p.requiredBy, ", ")
		switch p.kind {
		case problemVersionMismatch:
			fmt.Fprintf(w, "::error::head version.Tag (%s) does not match base %s version.Tag (%s); rebase onto %s\n",
				p.headVersion, opts.base, p.baseVersion, opts.base)
		case problemUntagged:
			fmt.Fprintf(w, "::error::public module (%s) requires untagged module %s (%s); remove the dependency or stop excluding it from tagging\n",
				reqList, p.modPath, p.dir)
		case problemInvalidTag:
			fmt.Fprintf(w, "::error::invalid module tag name %q for %s (required by %s); rename the module directory\n",
				p.tag, p.dir, reqList)
		case problemMissing:
			if p.version == res.version {
				missingHead = append(missingHead, p)
			} else {
				missingOlder = append(missingOlder, p)
			}
			fmt.Fprintf(w, "::error::missing tag %s on %s (required by %s)\n", p.tag, opts.remote, reqList)
		case problemTreeMismatch:
			mismatched = append(mismatched, p)
			fmt.Fprintf(w, "::error::tag %s on %s points at %s, whose %s tree differs from %s (required by %s)\n",
				p.tag, opts.remote, shortSHA(p.tagSHA), p.dir, shortSHA(p.headSHA), reqList)
		case problemMissingDir:
			missingDir = append(missingDir, p)
			fmt.Fprintf(w, "::error::tag %s on %s points at %s, which does not contain %s (required by %s)\n",
				p.tag, opts.remote, shortSHA(p.tagSHA), p.dir, reqList)
		case problemModulePathMismatch:
			missingDir = append(missingDir, p)
			fmt.Fprintf(w, "::error::tag %s on %s points at %s, whose %s/go.mod declares module %q instead of %q (required by %s)\n",
				p.tag, opts.remote, shortSHA(p.tagSHA), p.dir, p.taggedModPath, p.modPath, reqList)
		}
	}

	if len(missingHead) > 0 {
		fmt.Fprintln(w)
		if opts.fork {
			fmt.Fprintln(w, "This pull request comes from a fork. Do not copy tag commands from pull request CI logs.")
			fmt.Fprintln(w, "After reviewing and approving the pull request, run the checker from a trusted local checkout of the base branch to generate the tag commands, then re-run this check and all-jobs-are-green:")
			fmt.Fprintf(w, "  git fetch %s %s &&\n", shellQuote(opts.remote), shellQuote(res.headSHA))
			fmt.Fprintf(w, "  go run ./scripts/autoreleasetagger -check-required-tags -base %s -head %s -remote %s\n",
				shellQuote(opts.base), shellQuote(res.headSHA), shellQuote(opts.remote))
		} else {
			fmt.Fprintln(w, "After code review is approved, run these commands, then re-run this check and all-jobs-are-green:")
			for _, p := range missingHead {
				fmt.Fprintf(w, "  git tag -am %s %s %s &&\n", shellQuote(p.tag), shellQuote(p.tag), shellQuote(res.headSHA))
				fmt.Fprintf(w, "  git push --no-atomic %s %s\n", shellQuote(opts.remote), shellQuote("refs/tags/"+p.tag))
			}
		}
	}

	if len(missingOlder) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintf(w, "One or more missing tags are for an older version than the pull request head (%s).\n", res.version)
		fmt.Fprintf(w, "Update those require directives to %s, or tag the intended commit on the base branch instead of %s.\n", res.version, shortSHA(res.headSHA))
	}

	if len(mismatched) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "One or more tags already exist on the remote with a different module tree.")
		fmt.Fprintln(w, "Do not move a tag that Go's module proxy or checksum database may have cached.")
		fmt.Fprintln(w, "Revert the changes to the module directory so it matches the tag, or cut a new version.")
	}

	if len(missingDir) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "One or more tags already exist on the remote at a commit that does not contain the module directory.")
		fmt.Fprintln(w, "Do not move a tag that Go's module proxy or checksum database may have cached.")
	}
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
