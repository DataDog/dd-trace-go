// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseGoMod(t *testing.T) {
	src := `// leading comment
module "github.com/DataDog/dd-trace-go/otelc/all/v2" // inline comment

go 1.26.0

require github.com/DataDog/dd-trace-go/v2 v2.14.0-dev // single-line

require (
	// comment inside block
	github.com/DataDog/dd-trace-go/contrib/foo/v2 v2.14.0-dev
	"github.com/DataDog/dd-trace-go/contrib/bar/v2" v2.14.0-dev // indirect
	example.com/other v1.2.3
)

require (github.com/DataDog/dd-trace-go/contrib/baz/v2 v2.14.0-dev)
`
	mod, err := parseGoMod(strings.NewReader(src))
	if err != nil {
		t.Fatalf("parseGoMod: %v", err)
	}
	if mod.Module.Path != "github.com/DataDog/dd-trace-go/otelc/all/v2" {
		t.Fatalf("module path = %q", mod.Module.Path)
	}
	want := []Require{
		{Path: "github.com/DataDog/dd-trace-go/v2", Version: "v2.14.0-dev"},
		{Path: "github.com/DataDog/dd-trace-go/contrib/foo/v2", Version: "v2.14.0-dev"},
		{Path: "github.com/DataDog/dd-trace-go/contrib/bar/v2", Version: "v2.14.0-dev"},
		{Path: "example.com/other", Version: "v1.2.3"},
		{Path: "github.com/DataDog/dd-trace-go/contrib/baz/v2", Version: "v2.14.0-dev"},
	}
	if len(mod.Require) != len(want) {
		t.Fatalf("got %d requires, want %d: %+v", len(mod.Require), len(want), mod.Require)
	}
	for i := range want {
		if mod.Require[i].Path != want[i].Path || mod.Require[i].Version != want[i].Version {
			t.Errorf("require[%d] = %+v, want %+v", i, mod.Require[i], want[i])
		}
	}
}

func TestParseGoModMatchesGoModEdit(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"go.mod", filepath.Join("otelc", "all", "go.mod")} {
		p := filepath.Join(repoRoot, rel)
		fast, err := parseGoModFile(p)
		if err != nil {
			t.Fatalf("parseGoModFile(%s): %v", rel, err)
		}
		official, err := readModule(p)
		if err != nil {
			t.Fatalf("readModule(%s): %v", rel, err)
		}
		if fast.Module.Path != official.Module.Path {
			t.Errorf("%s: module path %q != %q", rel, fast.Module.Path, official.Module.Path)
		}
		if len(fast.Require) != len(official.Require) {
			t.Fatalf("%s: require count %d != %d", rel, len(fast.Require), len(official.Require))
		}
		for i := range official.Require {
			if fast.Require[i].Path != official.Require[i].Path || fast.Require[i].Version != official.Require[i].Version {
				t.Errorf("%s: require[%d] = %+v, want %+v", rel, i, fast.Require[i], official.Require[i])
			}
		}
	}
}

func TestIsPublicModule(t *testing.T) {
	const rootMod = "github.com/DataDog/dd-trace-go/v2"
	cases := []struct {
		relDir  string
		modPath string
		want    bool
	}{
		{".", rootMod, true},
		{"otelc/all", "github.com/DataDog/dd-trace-go/otelc/all/v2", true},
		{"orchestrion/all", "github.com/DataDog/dd-trace-go/orchestrion/all/v2", true},
		{"contrib/net/http", "github.com/DataDog/dd-trace-go/contrib/net/http/v2", true},
		{"contrib/net/http/otelc", "github.com/DataDog/dd-trace-go/contrib/net/http/otelc/v2", true},
		{"instrumentation/testutils/containers", "github.com/DataDog/dd-trace-go/instrumentation/testutils/containers/v2", true},
		{"internal/apps", "github.com/DataDog/dd-trace-go/internal/apps/v2", false},
		{"internal/orchestrion/_integration", "github.com/DataDog/dd-trace-go/internal/orchestrion/_integration/v2", false},
		{"instrumentation/internal/namingschematest", "github.com/DataDog/dd-trace-go/instrumentation/internal/namingschematest/v2", false},
		{"contrib/aws/datadog-lambda-go/test/integration_tests/hello", "github.com/DataDog/dd-trace-go/contrib/aws/datadog-lambda-go/test/integration_tests/hello/v2", false},
		{"scripts/autoreleasetagger", "github.com/DataDog/dd-trace-go/v2/scripts/autoreleasetagger", false},
		{"tools/foo", "github.com/DataDog/dd-trace-go/tools/foo/v2", false},
		{"_tools", "github.com/DataDog/dd-trace-go/_tools/v2", false},
		{".github/workflows/apps", "github.com/DataDog/dd-trace-go/.github/workflows/apps/v2", false},
		{"contrib/foo/testdata/bar", "github.com/DataDog/dd-trace-go/contrib/foo/testdata/bar/v2", false},
		{"internal/apps/otelc-external-app", "example.com/otelcexternalapp", false},
	}
	for _, tc := range cases {
		got := isPublicModule(tc.relDir, tc.modPath, rootMod, defaultExcludedModules, defaultUntaggedModules)
		if got != tc.want {
			t.Errorf("isPublicModule(%q, %q) = %v, want %v", tc.relDir, tc.modPath, got, tc.want)
		}
	}

	// Verify excludedModules and untaggedModules filter public-looking paths independently of directory rules.
	if isPublicModule("contrib/excluded", "github.com/DataDog/dd-trace-go/contrib/excluded/v2", rootMod,
		[]string{"github.com/DataDog/dd-trace-go/contrib/excluded/v2"}, nil) {
		t.Error("expected excludedModules entry to be non-public")
	}
	if isPublicModule("contrib/untagged", "github.com/DataDog/dd-trace-go/contrib/untagged/v2", rootMod,
		nil, []string{"github.com/DataDog/dd-trace-go/contrib/untagged/v2"}) {
		t.Error("expected untaggedModules entry to be non-public")
	}
}

func TestParseRemoteTagCommits(t *testing.T) {
	raw := strings.Join([]string{
		"1111111111111111111111111111111111111111\trefs/tags/lightweight/v2.14.0-dev",
		"2222222222222222222222222222222222222222\trefs/tags/annotated/v2.14.0-dev",
		"3333333333333333333333333333333333333333\trefs/tags/annotated/v2.14.0-dev^{}",
		"4444444444444444444444444444444444444444\trefs/tags/peeled-first/v2.14.0-dev^{}",
		"5555555555555555555555555555555555555555\trefs/tags/peeled-first/v2.14.0-dev",
	}, "\n")
	got := parseRemoteTagCommits(raw)
	want := map[string]string{
		"lightweight/v2.14.0-dev":  "1111111111111111111111111111111111111111",
		"annotated/v2.14.0-dev":    "3333333333333333333333333333333333333333",
		"peeled-first/v2.14.0-dev": "4444444444444444444444444444444444444444",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d entries, want %d: %v", len(got), len(want), got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("got[%q] = %q, want %q", k, got[k], v)
		}
	}
}

func TestFindTrackedModules(t *testing.T) {
	const (
		rootMod = "example.com/repo/v2"
		ver     = "v2.14.0-dev"
	)
	entries := map[string]moduleEntry{
		rootMod: {
			dir: ".",
			mod: GoMod{Module: ModPath{Path: rootMod}},
		},
		"example.com/repo/otelc/all/v2": {
			dir: "otelc/all",
			mod: GoMod{
				Module: ModPath{Path: "example.com/repo/otelc/all/v2"},
				Require: []Require{
					{Path: "example.com/repo/contrib/a/v2", Version: ver},
					{Path: "example.com/repo/contrib/released/v2", Version: "v2.13.0"},
				},
			},
		},
		"example.com/repo/contrib/a/v2": {
			dir: "contrib/a",
			mod: GoMod{
				Module: ModPath{Path: "example.com/repo/contrib/a/v2"},
				Require: []Require{
					{Path: rootMod, Version: ver},
					{Path: "example.com/repo/instrumentation/helper/v2", Version: ver},
				},
			},
		},
		"example.com/repo/instrumentation/helper/v2": {
			dir: "instrumentation/helper",
			mod: GoMod{Module: ModPath{Path: "example.com/repo/instrumentation/helper/v2"}},
		},
		"example.com/repo/contrib/released/v2": {
			dir: "contrib/released",
			mod: GoMod{Module: ModPath{Path: "example.com/repo/contrib/released/v2"}},
		},
		"example.com/repo/contrib/standalone/v2": {
			dir: "contrib/standalone",
			mod: GoMod{Module: ModPath{Path: "example.com/repo/contrib/standalone/v2"}},
		},
		"example.com/repo/contrib/internal-only/v2": {
			dir: "contrib/internal-only",
			mod: GoMod{Module: ModPath{Path: "example.com/repo/contrib/internal-only/v2"}},
		},
		"example.com/repo/internal/testapp/v2": {
			dir: "internal/testapp",
			mod: GoMod{
				Module: ModPath{Path: "example.com/repo/internal/testapp/v2"},
				Require: []Require{
					{Path: "example.com/repo/contrib/internal-only/v2", Version: ver},
				},
			},
		},
	}

	tracked, reqBy := findTrackedModules(entries, rootMod, ver, nil, nil)
	gotDirs := make([]string, 0, len(tracked))
	for d := range tracked {
		gotDirs = append(gotDirs, d)
	}
	slices.Sort(gotDirs)
	wantDirs := []string{".", "contrib/a", "instrumentation/helper"}
	if !slices.Equal(gotDirs, wantDirs) {
		t.Fatalf("tracked dirs = %v, want %v", gotDirs, wantDirs)
	}
	if !slices.Equal(reqBy["contrib/a"], []string{"otelc/all"}) {
		t.Errorf("requiredBy[contrib/a] = %v, want [otelc/all]", reqBy["contrib/a"])
	}
	if !slices.Equal(reqBy["instrumentation/helper"], []string{"contrib/a"}) {
		t.Errorf("requiredBy[instrumentation/helper] = %v, want [contrib/a]", reqBy["instrumentation/helper"])
	}
}

type checkTestRepo struct {
	t      *testing.T
	work   string
	remote string
}

func newCheckTestRepo(t *testing.T, baseBranch, versionTag string) *checkTestRepo {
	t.Helper()
	tmp := t.TempDir()
	remote := filepath.Join(tmp, "remote.git")
	work := filepath.Join(tmp, "work")

	r := &checkTestRepo{t: t, work: work, remote: remote}
	r.gitIn(tmp, "init", "--bare", remote)
	r.gitIn(tmp, "init", "-b", baseBranch, work)
	r.git("config", "user.name", "Test")
	r.git("config", "user.email", "test@example.com")
	r.git("config", "commit.gpgsign", "false")
	r.git("config", "tag.gpgsign", "false")
	r.git("remote", "add", "origin", remote)

	r.writeFile("go.mod", "module example.com/repo/v2\n\ngo 1.26.0\n")
	r.writeFile("internal/version/version.go", "package version\n\nvar Tag = \""+versionTag+"\"\n")
	r.writeFile("otelc/all/go.mod", "module example.com/repo/otelc/all/v2\n\ngo 1.26.0\n\nrequire example.com/repo/v2 "+versionTag+"\n")
	r.commit("initial base")
	r.git("push", "-u", "origin", baseBranch)
	r.tagAndPush(versionTag)
	return r
}

func (r *checkTestRepo) git(args ...string) string {
	r.t.Helper()
	return r.gitIn(r.work, args...)
}

func (r *checkTestRepo) gitIn(dir string, args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *checkTestRepo) writeFile(rel, content string) {
	r.t.Helper()
	p := filepath.Join(r.work, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *checkTestRepo) commit(msg string) string {
	r.t.Helper()
	r.git("add", "-A")
	r.git("commit", "-m", msg)
	return r.git("rev-parse", "HEAD")
}

func (r *checkTestRepo) tagAndPush(tag string) {
	r.t.Helper()
	r.git("tag", "-am", tag, tag)
	r.git("push", "origin", "refs/tags/"+tag)
}

func (r *checkTestRepo) runCheck(base string, fork bool) (int, string) {
	r.t.Helper()
	var outBuf, errBuf bytes.Buffer
	code := runCheckRequiredTags(checkOptions{
		root:   r.work,
		base:   base,
		head:   "HEAD",
		remote: "origin",
		fork:   fork,
	}, &outBuf, &errBuf)
	return code, outBuf.String() + errBuf.String()
}

func TestCheckRequiredTags_AllPresent(t *testing.T) {
	r := newCheckTestRepo(t, "main", "v2.14.0-dev")
	code, out := r.runCheck("origin/main", false)
	if code != 0 {
		t.Fatalf("exit = %d, want 0:\n%s", code, out)
	}
	if !strings.Contains(out, "ok: all 1 required v2.14.0-dev module tags exist on origin") {
		t.Errorf("unexpected output:\n%s", out)
	}
}

func TestCheckRequiredTags_NewModuleMissingTag(t *testing.T) {
	r := newCheckTestRepo(t, "main", "v2.14.0-dev")
	r.git("checkout", "-b", "pr-branch")
	r.writeFile("contrib/foo/go.mod", "module example.com/repo/contrib/foo/v2\n\ngo 1.26.0\n\nrequire example.com/repo/v2 v2.14.0-dev\n")
	r.writeFile("otelc/all/go.mod", "module example.com/repo/otelc/all/v2\n\ngo 1.26.0\n\nrequire (\n\texample.com/repo/v2 v2.14.0-dev\n\texample.com/repo/contrib/foo/v2 v2.14.0-dev\n)\n")
	headSHA := r.commit("add contrib/foo")

	code, out := r.runCheck("origin/main", false)
	if code != 1 {
		t.Fatalf("exit = %d, want 1:\n%s", code, out)
	}
	for _, want := range []string{
		"::error::missing tag contrib/foo/v2.14.0-dev on origin (required by otelc/all)",
		"git tag -am 'contrib/foo/v2.14.0-dev' 'contrib/foo/v2.14.0-dev' '" + headSHA + "' &&",
		"git push --no-atomic 'origin' 'refs/tags/contrib/foo/v2.14.0-dev'",
		"After code review is approved",
		"re-run this check and all-jobs-are-green",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}

	// Fork mode withholds tag commands and directs maintainers to run locally from a trusted checkout.
	code, forkOut := r.runCheck("origin/main", true)
	if code != 1 {
		t.Fatalf("fork exit = %d, want 1:\n%s", code, forkOut)
	}
	for _, want := range []string{
		"Do not copy tag commands from pull request CI logs.",
		"git fetch 'origin' '" + headSHA + "' &&",
		"go run ./scripts/autoreleasetagger -check-required-tags -base 'origin/main' -head '" + headSHA + "' -remote 'origin'",
	} {
		if !strings.Contains(forkOut, want) {
			t.Errorf("fork output missing %q:\n%s", want, forkOut)
		}
	}
	if strings.Contains(forkOut, "git tag -am") {
		t.Errorf("fork output must not print copy-paste git tag commands:\n%s", forkOut)
	}

	// Running from main with -head pointing at the PR commit still discovers the PR's new module.
	r.git("checkout", "main")
	var outBuf, errBuf bytes.Buffer
	code = runCheckRequiredTags(checkOptions{
		root:   r.work,
		base:   "origin/main",
		head:   headSHA,
		remote: "origin",
	}, &outBuf, &errBuf)
	if code != 1 || !strings.Contains(outBuf.String(), "missing tag contrib/foo/v2.14.0-dev") {
		t.Fatalf("non-HEAD -head check: exit = %d, out:\n%s\nerr:\n%s", code, outBuf.String(), errBuf.String())
	}
}

func TestCheckRequiredTags_NewModuleTreeMatchAndMismatch(t *testing.T) {
	r := newCheckTestRepo(t, "main", "v2.14.0-dev")
	r.git("checkout", "-b", "pr-branch")
	r.writeFile("contrib/foo/go.mod", "module example.com/repo/contrib/foo/v2\n\ngo 1.26.0\n")
	r.writeFile("contrib/foo/foo.go", "package foo\n")
	r.writeFile("otelc/all/go.mod", "module example.com/repo/otelc/all/v2\n\ngo 1.26.0\n\nrequire (\n\texample.com/repo/v2 v2.14.0-dev\n\texample.com/repo/contrib/foo/v2 v2.14.0-dev\n)\n")
	r.commit("add contrib/foo")
	r.tagAndPush("contrib/foo/v2.14.0-dev")

	// Commit outside contrib/foo (e.g. a rebase or unrelated edit): tree still matches.
	r.writeFile("README.md", "hello\n")
	r.commit("unrelated change")

	code, out := r.runCheck("origin/main", false)
	if code != 0 {
		t.Fatalf("unchanged module tree: exit = %d, want 0:\n%s", code, out)
	}

	// Editing contrib/foo after tagging triggers a tree mismatch without suggesting git tag -f.
	r.writeFile("contrib/foo/foo.go", "package foo\n\nconst V = 2\n")
	r.commit("modify contrib/foo")

	code, out = r.runCheck("origin/main", false)
	if code != 1 {
		t.Fatalf("changed module tree: exit = %d, want 1:\n%s", code, out)
	}
	if !strings.Contains(out, "tree differs") {
		t.Errorf("expected tree mismatch message:\n%s", out)
	}
	if strings.Contains(out, "git tag -f") {
		t.Errorf("must not advise git tag -f:\n%s", out)
	}
}

func TestCheckRequiredTags_InternalOnlyDoesNotRequireTag(t *testing.T) {
	r := newCheckTestRepo(t, "main", "v2.14.0-dev")
	r.git("checkout", "-b", "pr-branch")
	r.writeFile("contrib/internalonly/go.mod", "module example.com/repo/contrib/internalonly/v2\n\ngo 1.26.0\n")
	r.writeFile("internal/testapp/go.mod", "module example.com/repo/internal/testapp/v2\n\ngo 1.26.0\n\nrequire example.com/repo/contrib/internalonly/v2 v2.14.0-dev\n")
	r.commit("add internal-only contrib")

	code, out := r.runCheck("origin/main", false)
	if code != 0 {
		t.Fatalf("exit = %d, want 0:\n%s", code, out)
	}
}

func TestCheckRequiredTags_ExistingUntaggedModuleNewlyRequired(t *testing.T) {
	r := newCheckTestRepo(t, "main", "v2.14.0-dev")
	// Add contrib/existing on base without tagging it (not required by any public module yet).
	r.writeFile("contrib/existing/go.mod", "module example.com/repo/contrib/existing/v2\n\ngo 1.26.0\n")
	r.commit("add untagged contrib on main")
	r.git("push", "origin", "main")

	// PR wires contrib/existing into otelc/all without adding a new go.mod.
	r.git("checkout", "-b", "pr-branch")
	r.writeFile("otelc/all/go.mod", "module example.com/repo/otelc/all/v2\n\ngo 1.26.0\n\nrequire (\n\texample.com/repo/v2 v2.14.0-dev\n\texample.com/repo/contrib/existing/v2 v2.14.0-dev\n)\n")
	r.commit("require existing contrib from otelc/all")

	code, out := r.runCheck("origin/main", false)
	if code != 1 {
		t.Fatalf("exit = %d, want 1:\n%s", code, out)
	}
	if !strings.Contains(out, "missing tag contrib/existing/v2.14.0-dev") {
		t.Errorf("expected missing tag for contrib/existing:\n%s", out)
	}
}

func TestCheckRequiredTags_VersionComesFromReleaseBase(t *testing.T) {
	r := newCheckTestRepo(t, "release-v2.8.x", "v2.8.1-dev")
	r.git("checkout", "-b", "pr-branch")
	r.writeFile("instrumentation/testutils/helper/go.mod", "module example.com/repo/instrumentation/testutils/helper/v2\n\ngo 1.26.0\n")
	r.writeFile("otelc/all/go.mod", "module example.com/repo/otelc/all/v2\n\ngo 1.26.0\n\nrequire (\n\texample.com/repo/v2 v2.8.1-dev\n\texample.com/repo/instrumentation/testutils/helper/v2 v2.8.1-dev\n)\n")
	r.commit("add non-contrib helper on release branch")

	code, out := r.runCheck("origin/release-v2.8.x", false)
	if code != 1 {
		t.Fatalf("exit = %d, want 1:\n%s", code, out)
	}
	if !strings.Contains(out, "missing tag instrumentation/testutils/helper/v2.8.1-dev") {
		t.Errorf("expected v2.8.1-dev tag requirement:\n%s", out)
	}

	r.tagAndPush("instrumentation/testutils/helper/v2.8.1-dev")
	code, out = r.runCheck("origin/release-v2.8.x", false)
	if code != 0 {
		t.Fatalf("after tagging: exit = %d, want 0:\n%s", code, out)
	}
}

func TestCompareSemver(t *testing.T) {
	cases := []struct {
		a, b string
		want int
		ok   bool
	}{
		{"v2.14.0-dev", "v2.13.0-dev", 1, true},
		{"v2.13.0-dev", "v2.14.0-dev", -1, true},
		{"v2.14.0", "v2.14.0-dev", 1, true},
		{"v2.14.0-rc.1", "v2.14.0-dev", 1, true},
		{"v2.14.0-rc.10", "v2.14.0-rc.2", 1, true},
		{"v2.14.0-dev", "v2.14.0-dev", 0, true},
		{"not-a-version", "v2.14.0-dev", 0, false},
	}
	for _, tc := range cases {
		got, ok := compareSemver(tc.a, tc.b)
		if ok != tc.ok || got != tc.want {
			t.Errorf("compareSemver(%q, %q) = (%d, %v), want (%d, %v)", tc.a, tc.b, got, ok, tc.want, tc.ok)
		}
	}
}

func TestCheckRequiredTags_IntentionalVersionBump(t *testing.T) {
	r := newCheckTestRepo(t, "main", "v2.13.0-dev")
	r.writeFile("contrib/legacy/go.mod", "module example.com/repo/contrib/legacy/v2\n\ngo 1.26.0\n")
	r.commit("add untagged contrib/legacy on main")
	r.git("push", "origin", "main")

	r.git("checkout", "-b", "bump-v2.14.0-dev")
	r.writeFile("internal/version/version.go", "package version\n\nvar Tag = \"v2.14.0-dev\"\n")
	// Cross-version transitive chain: public otelc/all -> internal/adapter (v2.14.0-dev) -> contrib/legacy (v2.13.0-dev).
	r.writeFile("internal/adapter/go.mod", "module example.com/repo/internal/adapter/v2\n\ngo 1.26.0\n\nrequire example.com/repo/contrib/legacy/v2 v2.13.0-dev\n")
	r.writeFile("otelc/all/go.mod", "module example.com/repo/otelc/all/v2\n\ngo 1.26.0\n\nrequire (\n\texample.com/repo/v2 v2.14.0-dev\n\texample.com/repo/internal/adapter/v2 v2.14.0-dev\n)\n")
	r.commit("bump to v2.14.0-dev with transitive v2.13.0-dev dep")

	// Before tags exist, check reports both v2.14.0-dev and transitive v2.13.0-dev missing tags,
	// and never prints PR-head git tag commands for the older v2.13.0-dev tag.
	code, out := r.runCheck("origin/main", false)
	if code != 1 {
		t.Fatalf("untagged bump: exit = %d, want 1:\n%s", code, out)
	}
	for _, want := range []string{
		"missing tag v2.14.0-dev",
		"missing tag internal/adapter/v2.14.0-dev",
		"missing tag contrib/legacy/v2.13.0-dev",
		"older version than the pull request head (v2.14.0-dev)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("expected %q, got:\n%s", want, out)
		}
	}
	if strings.Contains(out, "git tag -am 'contrib/legacy/v2.13.0-dev'") {
		t.Errorf("must not print PR-head git tag command for older version tag:\n%s", out)
	}
	if strings.Contains(out, "rebase onto") {
		t.Errorf("intentional version bump must not ask to rebase:\n%s", out)
	}

	// Tagging only v2.14.0-dev tags still fails because contrib/legacy/v2.13.0-dev is missing.
	r.tagAndPush("v2.14.0-dev")
	r.tagAndPush("internal/adapter/v2.14.0-dev")
	code, out = r.runCheck("origin/main", false)
	if code != 1 || !strings.Contains(out, "missing tag contrib/legacy/v2.13.0-dev") {
		t.Fatalf("partial tags: exit = %d, out:\n%s", code, out)
	}

	// Once all tags exist on origin, the bump PR passes.
	r.tagAndPush("contrib/legacy/v2.13.0-dev")
	code, out = r.runCheck("origin/main", false)
	if code != 0 {
		t.Fatalf("tagged bump: exit = %d, want 0:\n%s", code, out)
	}
}

func TestCheckRequiredTags_ExistingModuleTagLacksGoMod(t *testing.T) {
	r := newCheckTestRepo(t, "main", "v2.14.0-dev")
	preModuleSHA := r.git("rev-parse", "HEAD")

	// Add contrib/existing on base, but push a bad tag pointing at preModuleSHA (before contrib/existing existed).
	r.writeFile("contrib/existing/go.mod", "module example.com/repo/contrib/existing/v2\n\ngo 1.26.0\n")
	// Add contrib/renamed with an old module path, tag it, then rename its module path on main.
	r.writeFile("contrib/renamed/go.mod", "module example.com/repo/contrib/oldname/v2\n\ngo 1.26.0\n")
	oldPathSHA := r.commit("add contrib/existing and old contrib/renamed on main")
	r.git("tag", "-am", "contrib/existing/v2.14.0-dev", "contrib/existing/v2.14.0-dev", preModuleSHA)
	r.git("push", "origin", "refs/tags/contrib/existing/v2.14.0-dev")
	r.git("tag", "-am", "contrib/renamed/v2.14.0-dev", "contrib/renamed/v2.14.0-dev", oldPathSHA)
	r.git("push", "origin", "refs/tags/contrib/renamed/v2.14.0-dev")

	r.writeFile("contrib/renamed/go.mod", "module example.com/repo/contrib/renamed/v2\n\ngo 1.26.0\n")
	r.commit("rename contrib/renamed module path")
	r.git("push", "origin", "main")

	// PR requires both contrib/existing and contrib/renamed from otelc/all.
	r.git("checkout", "-b", "pr-branch")
	r.writeFile("otelc/all/go.mod", "module example.com/repo/otelc/all/v2\n\ngo 1.26.0\n\nrequire (\n\texample.com/repo/v2 v2.14.0-dev\n\texample.com/repo/contrib/existing/v2 v2.14.0-dev\n\texample.com/repo/contrib/renamed/v2 v2.14.0-dev\n)\n")
	r.commit("require existing and renamed contrib")

	code, out := r.runCheck("origin/main", false)
	if code != 1 {
		t.Fatalf("bad existing-module tags: exit = %d, want 1:\n%s", code, out)
	}
	for _, want := range []string{
		"does not contain contrib/existing",
		`declares module "example.com/repo/contrib/oldname/v2" instead of "example.com/repo/contrib/renamed/v2"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("expected %q:\n%s", want, out)
		}
	}
}

func TestCheckRequiredTags_OperationalErrors(t *testing.T) {
	r := newCheckTestRepo(t, "main", "v2.14.0-dev")

	var outBuf, errBuf bytes.Buffer
	code := runCheckRequiredTags(checkOptions{root: r.work}, &outBuf, &errBuf)
	if code != 2 {
		t.Fatalf("empty base: exit = %d, want 2", code)
	}
	if outBuf.Len() != 0 {
		t.Errorf("expected operational error on stderr, got stdout:\n%s", outBuf.String())
	}
	if !strings.Contains(errBuf.String(), "-base is required") {
		t.Errorf("unexpected stderr:\n%s", errBuf.String())
	}

	outBuf.Reset()
	errBuf.Reset()
	code = runCheckRequiredTags(checkOptions{
		root:   r.work,
		base:   "origin/does-not-exist",
		head:   "HEAD",
		remote: "origin",
	}, &outBuf, &errBuf)
	if code != 2 {
		t.Fatalf("bad base ref: exit = %d, want 2", code)
	}
	if !strings.Contains(errBuf.String(), "fatal:") {
		t.Errorf("expected git stderr in error output:\n%s", errBuf.String())
	}
}

func TestCheckRequiredTags_VersionMismatchAndOverride(t *testing.T) {
	r := newCheckTestRepo(t, "main", "v2.13.0-dev")
	r.git("checkout", "-b", "pr-branch")
	r.writeFile("contrib/foo/go.mod", "module example.com/repo/contrib/foo/v2\n\ngo 1.26.0\n")
	r.writeFile("otelc/all/go.mod", "module example.com/repo/otelc/all/v2\n\ngo 1.26.0\n\nrequire (\n\texample.com/repo/v2 v2.13.0-dev\n\texample.com/repo/contrib/foo/v2 v2.13.0-dev\n)\n")
	r.commit("add contrib/foo on v2.13.0-dev")

	// Base bumps version.Tag to v2.14.0-dev while PR branch stays on v2.13.0-dev.
	r.git("checkout", "main")
	r.writeFile("internal/version/version.go", "package version\n\nvar Tag = \"v2.14.0-dev\"\n")
	r.commit("bump main to v2.14.0-dev")
	r.git("push", "origin", "main")
	r.git("checkout", "pr-branch")

	code, out := r.runCheck("origin/main", false)
	if code != 1 {
		t.Fatalf("version mismatch: exit = %d, want 1:\n%s", code, out)
	}
	if !strings.Contains(out, "head version.Tag (v2.13.0-dev) does not match base origin/main version.Tag (v2.14.0-dev)") {
		t.Errorf("unexpected mismatch message:\n%s", out)
	}

	// Explicit -version override checks the requested version without failing on mismatch.
	var outBuf, errBuf bytes.Buffer
	code = runCheckRequiredTags(checkOptions{
		root:    r.work,
		base:    "origin/main",
		head:    "HEAD",
		remote:  "origin",
		version: "v2.13.0-dev",
	}, &outBuf, &errBuf)
	if code != 1 || !strings.Contains(outBuf.String(), "missing tag contrib/foo/v2.13.0-dev") {
		t.Fatalf("-version override: exit = %d, out:\n%s\nerr:\n%s", code, outBuf.String(), errBuf.String())
	}
}

func TestCheckRequiredTags_UntaggedModuleAndInvalidTag(t *testing.T) {
	r := newCheckTestRepo(t, "main", "v2.14.0-dev")
	r.git("checkout", "-b", "pr-branch")
	r.writeFile("contrib/untagged/go.mod", "module example.com/repo/contrib/untagged/v2\n\ngo 1.26.0\n")
	r.writeFile("contrib/bad;cmd/go.mod", "module example.com/repo/contrib/badcmd/v2\n\ngo 1.26.0\n")
	r.writeFile("otelc/all/go.mod", "module example.com/repo/otelc/all/v2\n\ngo 1.26.0\n\nrequire (\n\texample.com/repo/v2 v2.14.0-dev\n\texample.com/repo/contrib/untagged/v2 v2.14.0-dev\n\texample.com/repo/contrib/badcmd/v2 v2.14.0-dev\n)\n")
	r.commit("require untagged and invalid-dir modules")

	var outBuf, errBuf bytes.Buffer
	code := runCheckRequiredTags(checkOptions{
		root:            r.work,
		base:            "origin/main",
		head:            "HEAD",
		remote:          "origin",
		untaggedModules: []string{"example.com/repo/contrib/untagged/v2"},
	}, &outBuf, &errBuf)
	if code != 1 {
		t.Fatalf("exit = %d, want 1:\n%s\n%s", code, outBuf.String(), errBuf.String())
	}
	out := outBuf.String()
	if !strings.Contains(out, "requires untagged module example.com/repo/contrib/untagged/v2") {
		t.Errorf("expected untagged module error:\n%s", out)
	}
	if !strings.Contains(out, "invalid module tag name") {
		t.Errorf("expected invalid tag error:\n%s", out)
	}
	if strings.Contains(out, "git tag -am") {
		t.Errorf("must not print git tag commands for untagged or invalid-tag problems:\n%s", out)
	}
}

func TestCheckRequiredTags_NestedSubmoduleAndShallowFetch(t *testing.T) {
	r := newCheckTestRepo(t, "main", "v2.14.0-dev")
	baseSHA := r.git("rev-parse", "HEAD")

	r.git("checkout", "-b", "pr-branch")
	r.writeFile("contrib/foo/go.mod", "module example.com/repo/contrib/foo/v2\n\ngo 1.26.0\n")
	r.writeFile("contrib/foo/foo.go", "package foo\n")
	r.writeFile("contrib/foo/otelc/go.mod", "module example.com/repo/contrib/foo/otelc/v2\n\ngo 1.26.0\n\nrequire example.com/repo/contrib/foo/v2 v2.14.0-dev\n")
	r.writeFile("contrib/foo/otelc/otelc.go", "package otelc\n")
	r.writeFile("otelc/all/go.mod", "module example.com/repo/otelc/all/v2\n\ngo 1.26.0\n\nrequire (\n\texample.com/repo/v2 v2.14.0-dev\n\texample.com/repo/contrib/foo/otelc/v2 v2.14.0-dev\n)\n")
	r.commit("add contrib/foo and nested contrib/foo/otelc")
	r.tagAndPush("contrib/foo/v2.14.0-dev")
	r.tagAndPush("contrib/foo/otelc/v2.14.0-dev")

	// Edit only the nested submodule; contrib/foo's module files are unchanged.
	r.writeFile("contrib/foo/otelc/otelc.go", "package otelc\n\nconst V = 2\n")
	r.commit("edit nested otelc module")
	r.git("push", "origin", "pr-branch")

	// Shallow-clone pr-branch so the tagged parent commit is absent locally, exercising git fetch refs/tags/<tag>.
	shallowDir := filepath.Join(t.TempDir(), "shallow")
	r.gitIn(filepath.Dir(shallowDir), "clone", "--depth=1", "--no-tags", "--branch", "pr-branch", "file://"+r.remote, shallowDir)
	r.gitIn(shallowDir, "fetch", "--no-tags", "--depth=1", "origin", "+refs/heads/main:refs/remotes/origin/main")

	var outBuf, errBuf bytes.Buffer
	code := runCheckRequiredTags(checkOptions{
		root:   shallowDir,
		base:   "origin/main",
		head:   "HEAD",
		remote: "origin",
	}, &outBuf, &errBuf)
	if code != 1 {
		t.Fatalf("shallow check: exit = %d, want 1:\n%s\n%s", code, outBuf.String(), errBuf.String())
	}
	out := outBuf.String()
	// contrib/foo must NOT report a tree mismatch, while contrib/foo/otelc must.
	if strings.Contains(out, "contrib/foo/v2.14.0-dev") {
		t.Errorf("editing nested submodule must not fail parent module:\n%s", out)
	}
	if !strings.Contains(out, "tag contrib/foo/otelc/v2.14.0-dev on origin points at") {
		t.Errorf("expected mismatch for edited nested module:\n%s", out)
	}

	// Tag a newly added module at baseSHA where its directory does not exist.
	r.writeFile("contrib/absent/go.mod", "module example.com/repo/contrib/absent/v2\n\ngo 1.26.0\n")
	r.writeFile("otelc/all/go.mod", "module example.com/repo/otelc/all/v2\n\ngo 1.26.0\n\nrequire (\n\texample.com/repo/v2 v2.14.0-dev\n\texample.com/repo/contrib/absent/v2 v2.14.0-dev\n)\n")
	r.commit("add contrib/absent")
	r.git("tag", "-am", "contrib/absent/v2.14.0-dev", "contrib/absent/v2.14.0-dev", baseSHA)
	r.git("push", "origin", "refs/tags/contrib/absent/v2.14.0-dev")

	code, out = r.runCheck("origin/main", false)
	if code != 1 {
		t.Fatalf("absent dir at tag: exit = %d, want 1:\n%s", code, out)
	}
	if !strings.Contains(out, "does not contain contrib/absent") {
		t.Errorf("expected missing-dir message:\n%s", out)
	}
}
