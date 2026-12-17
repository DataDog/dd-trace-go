// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

//go:build ignore

// This script runs the spanfromcontext analyzer across contrib/ workspace
// modules in go.work. A single `go run .../cmd ./...` from the repo root does
// not cross Go workspace module boundaries, so separate contrib modules need
// their own pass.
//
// Usage:
//
//	go run ./scripts/lint_spanfromcontext_workspaces.go [module-dir...]
//
// When module directories are passed as arguments, only those modules are
// checked. Otherwise every contrib/ module listed in go.work is checked.
package main

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/mod/modfile"
)

func main() {
	log.SetFlags(0)
	repoRoot, err := os.Getwd()
	if err != nil {
		log.Fatalf("getwd: %v", err)
	}

	dirs := os.Args[1:]
	if len(dirs) == 0 {
		dirs, err = contribModulesFromGoWork(filepath.Join(repoRoot, "go.work"))
		if err != nil {
			log.Fatalf("read go.work: %v", err)
		}
	}

	tmpDir, err := os.MkdirTemp("", "spanfromcontext-vet-*")
	if err != nil {
		log.Fatalf("mktemp: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	bin := filepath.Join(tmpDir, "spanfromcontext-vet")
	build := exec.Command("go", "build", "-o", bin, "./internal/spanfromcontext/analyzer/cmd")
	build.Dir = repoRoot
	build.Stdout = os.Stdout
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		log.Fatalf("build analyzer: %v", err)
	}

	failed := false
	for _, rel := range dirs {
		modDir := rel
		if !filepath.IsAbs(modDir) {
			modDir = filepath.Join(repoRoot, rel)
		}
		cmd := exec.Command(bin, "./...")
		cmd.Dir = modDir
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "spanfromcontext: findings in %s\n", rel)
			failed = true
		}
	}
	if failed {
		os.Exit(1)
	}
}

func contribModulesFromGoWork(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	wf, err := modfile.ParseWork(path, data, nil)
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, use := range wf.Use {
		p := filepath.Clean(use.Path)
		if strings.HasPrefix(p, "contrib"+string(filepath.Separator)) {
			dirs = append(dirs, p)
		}
	}
	return dirs, nil
}
