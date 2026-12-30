// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

//go:build ignore

// This tool validates the repository CODEOWNERS file. It asserts that every
// tracked file resolves to an owner, and that GitHub and CI Visibility resolve
// that owner identically.
//
// GitHub follows gitignore semantics. This tool resolves GitHub's ownership
// with its own small matcher and compares it with CI Visibility's GitHub
// matcher in internal/civisibility/utils/codeownership. The small matcher
// implements only this subset, so patterns are restricted to it:
//
//	/path/to/dir/   anchored, applies to everything beneath it
//	/path/to/file   anchored, exact match
//	/path/prefix*   anchored filename prefix, including matching directories
//	*suffix         suffix match at any depth
//	prefix*suffix   name match at any depth, with one "*" and no "/"
//
// Patterns outside that subset are rejected, so the comparison stays
// meaningful. The subset dates from CI Visibility's previous matcher, which
// treated other wildcards as literal characters and any pattern token
// containing "@" as an owner. The current matcher handles both, so the subset
// could grow along with this tool's matcher.
package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"

	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/utils/codeownership"
)

// codeownersPath is the repository-relative location of the CODEOWNERS file.
const codeownersPath = "CODEOWNERS"

// ownerPattern matches a GitHub "@user" or "@org/team" handle, or a plausible
// email address. It isn't a byte-perfect GitHub username validator; it only
// needs to catch the malformed junk ("@@", a trailing comma, a stray word
// containing "@") that a bare "contains @" check lets through, since GitHub
// silently can't resolve such a token to a reviewer.
var ownerPattern = regexp.MustCompile(
	`^@[A-Za-z0-9](?:[A-Za-z0-9_-]*[A-Za-z0-9])?(?:/[A-Za-z0-9](?:[A-Za-z0-9_-]*[A-Za-z0-9])?)?$` +
		`|^[A-Za-z0-9._%+-]+@(?:[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?\.)+[A-Za-z]{2,}$`,
)

// kind is the category of a CODEOWNERS pattern within the supported subset.
type kind int

const (
	kindDir    kind = iota // "/path/" applies to everything beneath the directory
	kindFile               // "/path/file" applies to exactly one file
	kindName               // "prefix*suffix" applies to any path with a matching name
	kindPrefix             // "/path/prefix*" applies to names starting with the prefix
)

// rule is a single validated CODEOWNERS entry.
type rule struct {
	line    int
	pattern string
	kind    kind
	// match is the pattern reduced to the string compared against a path:
	// the leading "/" is dropped for anchored patterns, and the trailing "*"
	// is dropped for anchored prefix patterns. For name patterns, match is
	// the part after the "*".
	match string
	// namePrefix is the part before the "*" of a name pattern. It is empty
	// for a "*suffix" pattern.
	namePrefix string
	owners     []string
}

// matchesName reports whether a single path component matches a name pattern.
func (r rule) matchesName(name string) bool {
	return len(name) >= len(r.namePrefix)+len(r.match) &&
		strings.HasPrefix(name, r.namePrefix) &&
		strings.HasSuffix(name, r.match)
}

// matches reports whether the rule applies to the given repository-relative path.
func (r rule) matches(path string) bool {
	switch r.kind {
	case kindDir, kindPrefix:
		return strings.HasPrefix(path, r.match)
	case kindFile:
		return path == r.match
	case kindName:
		// gitignore matches an unanchored pattern against every path
		// component, and matching a directory implies matching its entire
		// subtree. A name pattern can therefore match a directory name
		// partway through the path, not just the final filename: "*special"
		// must own "foo/special/child.go" the same way GitHub does. The "*"
		// does not match "/", so each component is compared separately.
		for name := range strings.SplitSeq(path, "/") {
			if r.matchesName(name) {
				return true
			}
		}
		return false
	}
	return false
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "check_codeowners:", err)
		os.Exit(1)
	}
}

func run() error {
	rules, err := parse(codeownersPath)
	if err != nil {
		return err
	}

	files, err := trackedFiles()
	if err != nil {
		return err
	}

	// This tool's matcher applies an anchored pattern recursively only with a
	// trailing slash, so an anchored pattern naming a directory must carry one.
	// GitHub applies it recursively either way.
	var problems []string
	for _, r := range rules {
		if r.kind != kindFile {
			continue
		}
		if isDirPrefix(files, r.match) {
			problems = append(problems, fmt.Sprintf(
				"%s:%d: %q names a directory but has no trailing slash; write %q, the form this check supports for directories",
				codeownersPath, r.line, r.pattern, r.pattern+"/"))
		}
	}

	civis, err := codeownership.Load(codeownersPath, codeownership.GitHub)
	if err != nil {
		return fmt.Errorf("parsing %s with the CI Visibility matcher: %w", codeownersPath, err)
	}

	var unowned, diverged []string
	for _, f := range files {
		owners, pattern, ok := resolve(rules, f)
		if !ok {
			unowned = append(unowned, f)
			continue
		}
		// CI Visibility matches against absolute repository paths.
		entry, matched := civis.Match("/" + f)
		var civisOwners []string
		civisPattern := "(none)"
		if matched {
			civisOwners = entry.Owners()
			civisPattern = "matched"
		}
		if normalize(owners) != normalize(civisOwners) {
			diverged = append(diverged, fmt.Sprintf(
				"  %s\n      GitHub         (%s): %s\n      CI Visibility  (%s): %s",
				f, pattern, normalize(owners), civisPattern, normalize(civisOwners)))
		}
	}

	if len(unowned) > 0 {
		problems = append(problems, fmt.Sprintf(
			"%d file(s) have no owner in %s:\n%s\nAdd an entry so the right team is asked to review these paths.",
			len(unowned), codeownersPath, bullets(unowned)))
	}
	if len(diverged) > 0 {
		problems = append(problems, fmt.Sprintf(
			"%d file(s) resolve to different owners for GitHub and CI Visibility:\n%s",
			len(diverged), strings.Join(diverged, "\n")))
	}

	if len(problems) > 0 {
		return errors.New("\n" + strings.Join(problems, "\n\n"))
	}

	fmt.Printf("check_codeowners: %d tracked files, all owned; GitHub and CI Visibility agree\n", len(files))
	return nil
}

// parse reads the CODEOWNERS file and validates every entry against the
// supported pattern subset.
func parse(path string) ([]rule, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var (
		rules    []rule
		problems []string
	)
	scanner := bufio.NewScanner(f)
	for line := 1; scanner.Scan(); line++ {
		text := strings.TrimSpace(scanner.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}

		fields := strings.Fields(text)
		pattern, owners := fields[0], fields[1:]

		k, namePrefix, match, err := classify(pattern)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s:%d: %q: %s", path, line, pattern, err))
			continue
		}
		if len(owners) == 0 {
			problems = append(problems, fmt.Sprintf("%s:%d: %q has no owners", path, line, pattern))
			continue
		}
		for _, o := range owners {
			switch {
			case !strings.Contains(o, "@"):
				// GitHub, and CI Visibility, skip an entry with a token that is
				// not an owner, so a stray token would silently drop the entry.
				problems = append(problems, fmt.Sprintf(
					"%s:%d: %q is not an owner; this check does not support trailing comments on entry lines", path, line, o))
			case !ownerPattern.MatchString(o):
				problems = append(problems, fmt.Sprintf(
					`%s:%d: %q is not a valid owner; use "@user", "@org/team", or an email address`, path, line, o))
			}
		}
		rules = append(rules, rule{line: line, pattern: pattern, kind: k, match: match, namePrefix: namePrefix, owners: owners})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(problems) > 0 {
		return nil, errors.New("\n" + strings.Join(problems, "\n"))
	}
	return rules, nil
}

// unsupportedWildcards are gitignore metacharacters, beyond a single "*" in
// a name pattern or a trailing anchored-prefix "*", that this tool's matcher
// does not implement.
const unsupportedWildcards = "*?[]\\"

// classify validates a pattern and reduces it to its comparison form. For a
// name pattern, namePrefix and match are the parts before and after the "*".
// For all other patterns, namePrefix is empty.
func classify(pattern string) (k kind, namePrefix, match string, err error) {
	// The subset excludes "@" in a path, which CI Visibility's previous
	// matcher parsed as an owner.
	if strings.Contains(pattern, "@") {
		return 0, "", "", errors.New(`"@" in a path is outside the pattern subset this check supports; rename the path or use a directory-level rule instead`)
	}
	if strings.HasPrefix(pattern, "!") {
		return 0, "", "", errors.New(`CODEOWNERS does not support patterns starting with "!"`)
	}

	switch {
	case !strings.HasPrefix(pattern, "/") && strings.Contains(pattern, "*"):
		prefix, suffix, _ := strings.Cut(pattern, "*")
		switch {
		case pattern == "*":
			return 0, "", "", errors.New(`the "*" catch-all is not allowed; every path must have an explicit owner`)
		case strings.Contains(pattern, "/"):
			return 0, "", "", errors.New(`an unanchored "*" pattern must be a file name containing no "/", e.g. "*appsec.go" or "appsec_*.go"`)
		case strings.ContainsAny(prefix+suffix, unsupportedWildcards):
			return 0, "", "", errors.New(`only one "*" is supported; "?", "[", "]", and "\" are gitignore wildcards outside the pattern subset this check supports`)
		}
		return kindName, prefix, suffix, nil

	case strings.HasPrefix(pattern, "/"):
		if strings.HasSuffix(pattern, "*") && !strings.HasSuffix(pattern, "/*") {
			prefix := pattern[1 : len(pattern)-1]
			if !strings.ContainsAny(prefix, unsupportedWildcards) {
				return kindPrefix, "", prefix, nil
			}
		}
		if strings.ContainsAny(pattern, unsupportedWildcards) {
			return 0, "", "", errors.New(`anchored paths support only one trailing "*" after a filename prefix; use "/dir/", "/path/prefix*", "*suffix", or "prefix*suffix"`)
		}
		match := pattern[1:]
		if strings.HasSuffix(pattern, "/") {
			if match == "" {
				return 0, "", "", errors.New(`the "/" catch-all is not allowed; every path must have an explicit owner`)
			}
			return kindDir, "", match, nil
		}
		return kindFile, "", match, nil

	default:
		return 0, "", "", errors.New(`pattern must be anchored with a leading "/", or be a file name with one "*" such as "*suffix" or "prefix*suffix"`)
	}
}

// resolve returns the owners of a path. The last matching entry wins, which is
// the precedence rule shared by GitHub and CI Visibility.
func resolve(rules []rule, path string) (owners []string, pattern string, ok bool) {
	for _, r := range rules {
		if r.matches(path) {
			owners, pattern, ok = r.owners, r.pattern, true
		}
	}
	return owners, pattern, ok
}

// isDirPrefix reports whether any tracked file lives beneath the given path.
func isDirPrefix(files []string, path string) bool {
	prefix := path + "/"
	for _, f := range files {
		if strings.HasPrefix(f, prefix) {
			return true
		}
	}
	return false
}

// trackedFiles lists every file tracked by git, relative to the repository root.
func trackedFiles() ([]string, error) {
	out, err := exec.Command("git", "ls-files", "-z").Output()
	if err != nil {
		return nil, fmt.Errorf("listing tracked files: %w", err)
	}
	files := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	if len(files) == 1 && files[0] == "" {
		return nil, errors.New("no tracked files found; run this from the repository root")
	}
	return files, nil
}

// normalize renders an owner list in a stable, comparable form.
func normalize(owners []string) string {
	if len(owners) == 0 {
		return "(none)"
	}
	sorted := append([]string(nil), owners...)
	sort.Strings(sorted)
	return strings.Join(sorted, " ")
}

// bullets formats paths as an indented list, truncated to keep output readable.
func bullets(paths []string) string {
	const max = 50
	var b strings.Builder
	for i, p := range paths {
		if i == max {
			fmt.Fprintf(&b, "  ... and %d more\n", len(paths)-max)
			break
		}
		fmt.Fprintf(&b, "  %s\n", p)
	}
	return strings.TrimRight(b.String(), "\n")
}
