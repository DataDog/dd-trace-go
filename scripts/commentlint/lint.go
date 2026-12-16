// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package main

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/samgozman/maxcomments-lint/maxcomments"
	"golang.org/x/tools/go/analysis"
)

const (
	defaultBodyLines     = 5
	defaultRatio         = 8
	defaultRatioMinLines = 10
)

type Config struct {
	Root          string
	Paths         []string
	BodyLines     int
	Ratio         int
	RatioMinLines int
}

type Finding struct {
	File    string
	Line    int
	Column  int
	Message string
}

func (f Finding) String() string {
	return fmt.Sprintf("%s:%d:%d: %s", f.File, f.Line, f.Column, f.Message)
}

func DefaultConfig(root string, paths []string) Config {
	return Config{
		Root:          root,
		Paths:         paths,
		BodyLines:     defaultBodyLines,
		Ratio:         defaultRatio,
		RatioMinLines: defaultRatioMinLines,
	}
}

func Run(cfg Config) ([]Finding, error) {
	absRoot, err := filepath.Abs(cfg.Root)
	if err != nil {
		return nil, fmt.Errorf("resolve root: %w", err)
	}

	files, err := collectGoFiles(absRoot, cfg.Paths)
	if err != nil {
		return nil, err
	}

	analyzer := maxcomments.NewAnalyzer(maxcomments.Settings{
		Func: maxcomments.FuncSettings{
			BodyLines: cfg.BodyLines,
			Ratio:     cfg.Ratio,
		},
		RatioMinLines: cfg.RatioMinLines,
		Ignore:        []string{`(^|/)testdata/`, `(^|/)example_test\.go$`, `(^|/)tools/v2fix/_stage/`},
	})

	fset := token.NewFileSet()
	parsed := make([]*ast.File, 0, len(files))
	for _, absPath := range files {
		file, err := parser.ParseFile(fset, absPath, nil, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", absPath, err)
		}
		rewriteChecklocksAsDirectives(file)
		parsed = append(parsed, file)
	}

	var findings []Finding
	pass := &analysis.Pass{
		Analyzer: analyzer,
		Fset:     fset,
		Files:    parsed,
		Report: func(d analysis.Diagnostic) {
			pos := fset.Position(d.Pos)
			rel, err := filepath.Rel(absRoot, pos.Filename)
			if err != nil {
				rel = pos.Filename
			}
			findings = append(findings, Finding{
				File:    filepath.ToSlash(rel),
				Line:    pos.Line,
				Column:  pos.Column,
				Message: d.Message,
			})
		},
	}

	if _, err := analyzer.Run(pass); err != nil {
		return nil, fmt.Errorf("run maxcomments: %w", err)
	}

	slices.SortFunc(findings, func(a, b Finding) int {
		return cmp.Or(
			cmp.Compare(a.File, b.File),
			cmp.Compare(a.Line, b.Line),
			cmp.Compare(a.Column, b.Column),
			cmp.Compare(a.Message, b.Message),
		)
	})

	return findings, nil
}

func rewriteChecklocksAsDirectives(file *ast.File) {
	for _, group := range file.Comments {
		for _, c := range group.List {
			if isChecklocksDirective(c.Text) {
				c.Text = "//checklocks:directive"
			}
		}
	}
}

func isChecklocksDirective(text string) bool {
	rest, ok := strings.CutPrefix(text, "//")
	if !ok {
		return false
	}
	rest = strings.TrimSpace(rest)
	return strings.HasPrefix(rest, "+checklocks")
}

func collectGoFiles(absRoot string, targets []string) ([]string, error) {
	if len(targets) == 0 {
		targets = []string{"."}
	}

	seen := make(map[string]struct{})
	for _, target := range targets {
		start := target
		if !filepath.IsAbs(start) {
			start = filepath.Join(absRoot, target)
		}
		info, err := os.Stat(start)
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", target, err)
		}
		if !info.IsDir() {
			if strings.HasSuffix(start, ".go") {
				seen[start] = struct{}{}
			}
			continue
		}

		err = filepath.WalkDir(start, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if path != start && shouldSkipDir(d.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(d.Name(), ".go") {
				seen[path] = struct{}{}
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("walk %s: %w", target, err)
		}
	}

	return slices.Sorted(maps.Keys(seen)), nil
}

func shouldSkipDir(name string) bool {
	if name == "vendor" || name == "testdata" || name == "node_modules" {
		return true
	}
	return strings.HasPrefix(name, ".") && name != ".github"
}
