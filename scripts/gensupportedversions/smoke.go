// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package main

import (
	"archive/zip"
	"bufio"
	"errors"
	"fmt"
	"io"
	"log"
	"path"
	"regexp"
	"strings"

	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
)

const (
	// maxSmokeFiles and maxSmokeFileSize bound what readSmokeZip reads.
	maxSmokeFiles    = 1000
	maxSmokeFileSize = 1 << 20
)

// smokeRun holds the versions one contrib was tested with by the go get -u smoke tests.
type smokeRun struct {
	goVersion string            // for example "1.27.4"
	modules   map[string]string // module path to version
}

// goVersionLine matches the output of go env GOVERSION for a release, such as go1.27.4.
var goVersionLine = regexp.MustCompile(`^go(\d+\.\d+(?:\.\d+)?)$`)

// readSmokeZip reads the smoke-versions artifact of the smoke-tests.yml workflow, with one
// file per contrib written by scripts/ci_test_contrib.sh. It returns the runs by contrib
// directory, relative to the repository root.
//
// go get -u runs code downloaded from the network, so the files are untrusted. A file that
// doesn't parse is skipped with a warning, and a module line that isn't a valid module
// path and version is dropped.
func readSmokeZip(name string) (map[string]smokeRun, error) {
	r, err := zip.OpenReader(name)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	if len(r.File) > maxSmokeFiles {
		return nil, fmt.Errorf("%d files, want at most %d", len(r.File), maxSmokeFiles)
	}
	runs := map[string]smokeRun{}
	for _, f := range r.File {
		if f.FileInfo().IsDir() || path.Ext(f.Name) != ".txt" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			log.Printf("skipping smoke-test file %s: %s", f.Name, err.Error())
			continue
		}
		dir, run, err := parseSmokeFile(io.LimitReader(rc, maxSmokeFileSize))
		rc.Close()
		if err != nil {
			log.Printf("skipping smoke-test file %s: %s", f.Name, err.Error())
			continue
		}
		runs[dir] = run
	}
	return runs, nil
}

// parseSmokeFile parses one file written by record_smoke_versions in
// scripts/ci_test_contrib.sh:
//
//	contrib contrib/redis/go-redis.v9
//	go go1.27.4
//	github.com/redis/go-redis/v9 v9.18.0
func parseSmokeFile(r io.Reader) (string, smokeRun, error) {
	sc := bufio.NewScanner(r)
	next := func(key string) (string, error) {
		if !sc.Scan() {
			return "", fmt.Errorf("missing %s line", key)
		}
		k, v, ok := strings.Cut(sc.Text(), " ")
		if !ok || k != key {
			return "", fmt.Errorf("want a %s line, got %q", key, sc.Text())
		}
		return v, nil
	}

	dir, err := next("contrib")
	if err != nil {
		return "", smokeRun{}, err
	}
	if !strings.HasPrefix(dir, "contrib/") || path.Clean(dir) != dir {
		return "", smokeRun{}, fmt.Errorf("invalid contrib directory %q", dir)
	}
	goVersion, err := next("go")
	if err != nil {
		return "", smokeRun{}, err
	}
	m := goVersionLine.FindStringSubmatch(goVersion)
	if m == nil {
		return "", smokeRun{}, fmt.Errorf("invalid Go version %q", goVersion)
	}

	run := smokeRun{goVersion: m[1], modules: map[string]string{}}
	for sc.Scan() {
		modPath, version, ok := strings.Cut(sc.Text(), " ")
		// Workspace and local replace modules have no version.
		if !ok || version == "" {
			continue
		}
		if module.CheckPath(modPath) != nil || !semver.IsValid(version) {
			continue
		}
		run.modules[modPath] = version
	}
	if err := sc.Err(); err != nil {
		return "", smokeRun{}, err
	}
	if len(run.modules) == 0 {
		return "", smokeRun{}, errors.New("no modules")
	}
	return dir, run, nil
}
