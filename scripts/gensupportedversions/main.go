// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

// Command gensupportedversions writes supported_versions.json, the list of library
// versions each contrib integration supports. The one-pipeline
// generate-supported-versions job runs it through .gitlab/generate_supported_versions.sh,
// validates the file, and uploads it.
//
// Each contrib/**/manifest.yaml gives an integration and the modules it traces. For each
// module, the contrib's go.mod gives the minimum version: Go's minimum version selection
// means an application can't build the contrib against anything older, and the contrib
// tests run against that version. A new major version is a new module path, so ranges
// have no upper bound.
//
// The tested Go runtimes are the current stable and oldstable Go releases, which are the
// versions the GitHub Actions test matrix resolves.
//
// With -smoke, the file also lists the versions the go get -u smoke tests passed with, as
// a second version group. The flag names the smoke-versions artifact of the smoke-tests.yml
// workflow. A missing or unreadable artifact leaves out the smoke-test versions.
//
// Usage:
//
//	gensupportedversions [-root dir] [-out file] [-smoke file]
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/build"
	"io/fs"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"
)

const (
	// contribModulePrefix is the module path of every published contrib module. Modules
	// under contrib/ with another path are test fixtures that are never published.
	contribModulePrefix = "github.com/DataDog/dd-trace-go/contrib/"
	goRuntimeName       = "go"
)

// entry is one element of supported_versions.json. The format is shared by all tracers
// and checked by the one-pipeline validate-supported-versions job.
type entry struct {
	LibraryName      string         `json:"libraryName"`
	IntegrationName  string         `json:"integrationName"`
	AutoInstrumented bool           `json:"autoInstrumented"`
	Versions         []versionGroup `json:"versions"`
}

type versionGroup struct {
	TestedRuntimes map[string][]string `json:"testedRuntimes"`
	SupportedRange string              `json:"supportedRange"`
	Tested         []string            `json:"tested"`
}

type manifest struct {
	Name     string `yaml:"name"`
	Packages []struct {
		Name string `yaml:"name"`
	} `yaml:"packages"`
}

func main() {
	root := flag.String("root", ".", "repository root")
	out := flag.String("out", "supported_versions.json", "output file")
	smokeFile := flag.String("smoke", "", "smoke-versions artifact (zip) of the smoke-tests.yml workflow")
	flag.Parse()

	var smoke map[string]smokeRun
	if *smokeFile != "" {
		var err error
		if smoke, err = readSmokeZip(*smokeFile); err != nil {
			log.Printf("leaving out the smoke-test versions: reading %s: %s", *smokeFile, err.Error())
		} else {
			log.Printf("read the smoke-test versions of %d contribs", len(smoke))
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	goVersions, err := fetchGoVersions(ctx)
	if err != nil {
		log.Fatalf("resolving the tested Go versions: %s", err.Error())
	}

	entries, err := generate(*root, goVersions, smoke, isStdlib)
	if err != nil {
		log.Fatalf("generating supported versions: %s", err.Error())
	}

	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		log.Fatalf("encoding supported versions: %s", err.Error())
	}
	if err := os.WriteFile(*out, append(data, '\n'), 0o644); err != nil {
		log.Fatalf("writing %s: %s", *out, err.Error())
	}
	log.Printf("wrote %d entries to %s (Go %s)", len(entries), *out, strings.Join(goVersions, ", "))
}

// generate builds the supported_versions.json entries for the contrib integrations under
// root. goVersions are the tested Go runtimes, smoke holds the smoke-test runs by contrib
// directory (may be nil), and isStdlib reports whether an import path belongs to the
// standard library.
func generate(root string, goVersions []string, smoke map[string]smokeRun, isStdlib func(string) bool) ([]entry, error) {
	contribDir := filepath.Join(root, "contrib")
	var manifestDirs []string
	err := filepath.WalkDir(contribDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		dir := filepath.Dir(path)
		switch d.Name() {
		case "manifest.yaml":
			manifestDirs = append(manifestDirs, dir)
		case "go.mod":
			return checkHasManifest(contribDir, dir)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	var entries []entry
	for _, dir := range manifestDirs {
		rel, err := filepath.Rel(root, dir)
		if err != nil {
			return nil, err
		}
		es, err := manifestEntries(dir, goVersions, smoke[filepath.ToSlash(rel)], isStdlib)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", dir, err)
		}
		entries = append(entries, es...)
	}
	slices.SortFunc(entries, func(a, b entry) int {
		if c := strings.Compare(a.LibraryName, b.LibraryName); c != 0 {
			return c
		}
		return strings.Compare(a.IntegrationName, b.IntegrationName)
	})
	return entries, nil
}

// checkHasManifest returns an error when dir holds a published contrib module without a
// manifest.yaml, so a new integration can't be left out of the file.
func checkHasManifest(contribDir, dir string) error {
	rel, err := filepath.Rel(contribDir, dir)
	if err != nil {
		return err
	}
	if isHelperDir(rel) {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return err
	}
	if !strings.HasPrefix(modfile.ModulePath(data), contribModulePrefix) {
		return nil
	}
	if _, err := os.Stat(filepath.Join(dir, "manifest.yaml")); err != nil {
		return fmt.Errorf("contrib module %s has no manifest.yaml: %w", dir, err)
	}
	return nil
}

// isHelperDir reports whether dir, relative to contrib/, holds a helper module (otelc
// hooks, test fixtures) rather than an integration.
func isHelperDir(dir string) bool {
	for part := range strings.SplitSeq(filepath.ToSlash(dir), "/") {
		if part == "internal" || part == "testdata" || part == "otelc" ||
			strings.HasPrefix(part, "_") || strings.HasPrefix(part, ".") {
			return true
		}
	}
	return false
}

func manifestEntries(dir string, goVersions []string, smoke smokeRun, isStdlib func(string) bool) ([]entry, error) {
	data, err := os.ReadFile(filepath.Join(dir, "manifest.yaml"))
	if err != nil {
		return nil, err
	}
	var m manifest
	if err := yaml.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parsing manifest.yaml: %w", err)
	}
	if m.Name == "" {
		return nil, errors.New("manifest.yaml has no name")
	}
	auto := fileExists(filepath.Join(dir, "orchestrion.yml")) ||
		fileExists(filepath.Join(dir, "otelc", "otelc.yaml"))
	runtimes := map[string][]string{goRuntimeName: goVersions}

	if len(m.Packages) == 0 {
		// Integrations of a standard library package have no module to read a version
		// from. The others without packages (Azure APIM callout, HAProxy SPOA, Gateway
		// API request mirror) trace traffic from a proxy, not a Go library.
		if !isStdlib(m.Name) {
			return nil, nil
		}
		return []entry{{
			LibraryName:      m.Name,
			IntegrationName:  m.Name,
			AutoInstrumented: auto,
			Versions: []versionGroup{{
				TestedRuntimes: runtimes,
				SupportedRange: "*",
				Tested:         []string{},
			}},
		}}, nil
	}

	modData, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return nil, err
	}
	// Parse, not ParseLax: ParseLax drops replace directives.
	mod, err := modfile.Parse("go.mod", modData, nil)
	if err != nil {
		return nil, fmt.Errorf("parsing go.mod: %w", err)
	}
	entries := make([]entry, 0, len(m.Packages))
	for _, p := range m.Packages {
		version, ok := requiredVersion(mod, p.Name)
		if !ok {
			return nil, fmt.Errorf("go.mod doesn't require %s, which manifest.yaml lists", p.Name)
		}
		// +incompatible is build metadata: it doesn't change the version order, and npm
		// semver ranges reject it.
		supportedRange := ">=" + strings.TrimSuffix(version, "+incompatible")
		pinned, isPinned := pinnedVersion(mod, p.Name)
		if isPinned {
			// The contrib only works with this version, e.g. Shopify/sarama before the
			// IBM/sarama fork changed the module path.
			version = pinned
			supportedRange = strings.TrimSuffix(pinned, "+incompatible")
		}
		groups := []versionGroup{{
			TestedRuntimes: runtimes,
			SupportedRange: supportedRange,
			Tested:         []string{version},
		}}
		// The smoke tests passed with a newer version than go.mod requires.
		if smokeVersion, ok := smoke.modules[p.Name]; ok && !isPinned &&
			semver.Compare(smokeVersion, version) > 0 {
			groups = append(groups, versionGroup{
				TestedRuntimes: map[string][]string{goRuntimeName: {smoke.goVersion}},
				SupportedRange: supportedRange,
				Tested:         []string{smokeVersion},
			})
		}
		entries = append(entries, entry{
			LibraryName:      p.Name,
			IntegrationName:  m.Name,
			AutoInstrumented: auto,
			Versions:         groups,
		})
	}
	return entries, nil
}

// pinnedVersion returns the version path is pinned to by a replace directive that keeps the
// same module path and applies to every version, such as
// "replace github.com/Shopify/sarama => github.com/Shopify/sarama v1.38.1".
func pinnedVersion(mod *modfile.File, path string) (string, bool) {
	for _, r := range mod.Replace {
		if r.Old.Path == path && r.Old.Version == "" && r.New.Path == path && r.New.Version != "" {
			return r.New.Version, true
		}
	}
	return "", false
}

func requiredVersion(mod *modfile.File, path string) (string, bool) {
	for _, r := range mod.Require {
		if r.Mod.Path == path {
			return r.Mod.Version, true
		}
	}
	return "", false
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// isStdlib reports whether path is a standard library package of the Go toolchain
// running the generator.
func isStdlib(path string) bool {
	first, _, _ := strings.Cut(path, "/")
	if strings.Contains(first, ".") {
		return false
	}
	info, err := os.Stat(filepath.Join(build.Default.GOROOT, "src", filepath.FromSlash(path)))
	return err == nil && info.IsDir()
}

// fetchGoVersions returns the newest release of the two newest stable Go minor versions,
// oldest first (for example "1.26.11" and "1.27.4"). They are what the stable and oldstable
// aliases resolve to. It lists the golang.org/toolchain module through the Go module proxy,
// which CI can reach, unlike go.dev.
func fetchGoVersions(ctx context.Context) ([]string, error) {
	cmd := exec.CommandContext(ctx, "go", "list", "-m", "-versions", "-json", "golang.org/toolchain")
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("listing golang.org/toolchain versions: %w", err)
	}
	var mod struct{ Versions []string }
	if err := json.Unmarshal(out, &mod); err != nil {
		return nil, fmt.Errorf("decoding golang.org/toolchain versions: %w", err)
	}
	return latestStable(mod.Versions)
}

// toolchainVersion matches a stable release in the golang.org/toolchain version list,
// such as v0.0.1-go1.27.4.linux-amd64. Release candidates and betas don't match.
var toolchainVersion = regexp.MustCompile(`^v0\.0\.1-go(\d+)\.(\d+)(?:\.(\d+))?\.linux-amd64$`)

// latestStable picks the newest release of the two newest stable Go minor versions from
// the golang.org/toolchain version list.
func latestStable(toolchains []string) ([]string, error) {
	type release struct{ major, minor, patch int }
	newest := map[[2]int]release{}
	for _, t := range toolchains {
		m := toolchainVersion.FindStringSubmatch(t)
		if m == nil {
			continue
		}
		major, _ := strconv.Atoi(m[1])
		minor, _ := strconv.Atoi(m[2])
		patch, _ := strconv.Atoi(m[3])
		key := [2]int{major, minor}
		if r, ok := newest[key]; !ok || patch > r.patch {
			newest[key] = release{major, minor, patch}
		}
	}
	releases := slices.Collect(maps.Values(newest))
	if len(releases) < 2 {
		return nil, fmt.Errorf("found %d stable Go minor versions, want 2", len(releases))
	}
	slices.SortFunc(releases, func(a, b release) int {
		return cmp.Or(cmp.Compare(a.major, b.major), cmp.Compare(a.minor, b.minor))
	})
	var versions []string
	for _, r := range releases[len(releases)-2:] {
		versions = append(versions, fmt.Sprintf("%d.%d.%d", r.major, r.minor, r.patch))
	}
	return versions, nil
}
