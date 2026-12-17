// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

// Package analyzer provides a go/analysis pass that flags direct calls to
// tracer.SpanFromContext. With WithSpanPool(true), finished *tracer.Span
// values return to the pool and can be reused for another trace. Integrations
// that only need the span context must call instr.SpanContextFromContext(ctx)
// instead.
package analyzer

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
)

const (
	// DefaultTracerPkgPath is the import path of the Datadog tracer package.
	DefaultTracerPkgPath = "github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"

	ignoreDirective = "spanfromcontext:ignore"
	nolintDirective = "nolint:spanfromcontext"
)

// Analyzer flags direct calls to tracer.SpanFromContext in non-test Go files.
var Analyzer = New(
	DefaultTracerPkgPath,
	DefaultTracerPkgPath,
	"github.com/DataDog/dd-trace-go/v2/instrumentation",
)

// New creates a spanfromcontext analyzer targeting tracerPkgPath and skipping
// packages whose import path is listed in skipPkgs.
func New(tracerPkgPath string, skipPkgs ...string) *analysis.Analyzer {
	skip := make(map[string]struct{}, len(skipPkgs))
	for _, p := range skipPkgs {
		skip[p] = struct{}{}
	}
	return &analysis.Analyzer{
		Name:     "spanfromcontext",
		Doc:      "flag direct calls to tracer.SpanFromContext that are unsafe under WithSpanPool(true)",
		Requires: []*analysis.Analyzer{inspect.Analyzer},
		Run: func(pass *analysis.Pass) (any, error) {
			if _, ok := skip[pass.Pkg.Path()]; ok {
				return nil, nil
			}
			return run(pass, tracerPkgPath)
		},
	}
}

func run(pass *analysis.Pass, tracerPkgPath string) (any, error) {
	insp := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)

	// Index comments by file so directive lookup is fast and exact.
	fileComments := make(map[*token.File][]*ast.CommentGroup, len(pass.Files))
	testFiles := make(map[*token.File]bool, len(pass.Files))
	for _, f := range pass.Files {
		tf := pass.Fset.File(f.Pos())
		if tf == nil {
			continue
		}
		if strings.HasSuffix(tf.Name(), "_test.go") {
			testFiles[tf] = true
			continue
		}
		fileComments[tf] = f.Comments
	}

	nodeFilter := []ast.Node{(*ast.CallExpr)(nil)}
	insp.Preorder(nodeFilter, func(n ast.Node) {
		call := n.(*ast.CallExpr)
		tf := pass.Fset.File(call.Pos())
		if tf == nil || testFiles[tf] {
			return
		}
		if !isSpanFromContextCall(pass, call, tracerPkgPath) {
			return
		}
		callLine := tf.Line(call.Pos())
		if hasIgnoreComment(pass.Fset, fileComments[tf], callLine) {
			return
		}
		pass.Reportf(
			call.Pos(),
			"direct call to tracer.SpanFromContext; use instr.SpanContextFromContext(ctx) for span context reads, or add //%s <reason> if you must mutate or finish the active *tracer.Span",
			ignoreDirective,
		)
	})
	return nil, nil
}

func isSpanFromContextCall(pass *analysis.Pass, call *ast.CallExpr, tracerPkgPath string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "SpanFromContext" {
		return false
	}
	obj, ok := pass.TypesInfo.Uses[sel.Sel]
	if !ok {
		return false
	}
	fn, ok := obj.(*types.Func)
	if !ok || fn.Pkg() == nil {
		return false
	}
	return fn.Pkg().Path() == tracerPkgPath
}

func hasIgnoreComment(fset *token.FileSet, groups []*ast.CommentGroup, callLine int) bool {
	for _, g := range groups {
		for _, c := range g.List {
			line := fset.Position(c.Pos()).Line
			if line != callLine && line != callLine-1 {
				continue
			}
			if strings.Contains(c.Text, ignoreDirective) || strings.Contains(c.Text, nolintDirective) {
				return true
			}
		}
	}
	return false
}
