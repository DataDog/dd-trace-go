// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package civisibility

import (
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const gotestingImportPath = "github.com/DataDog/dd-trace-go/v2/internal/civisibility/integrations/gotesting"

// TestOtelcLinknames checks that every //go:linkname in the files that otelc
// copies into testing and testify/suite names a gotesting function with the
// same signature. A mismatch still links and corrupts the call at run time.
func TestOtelcLinknames(t *testing.T) {
	targets := gotestingFuncs(t)

	for _, tc := range []struct {
		file string
		// pkgTypes are the names the file uses without a qualifier, because it
		// is compiled inside that package.
		pkgTypes map[string]string
	}{
		{file: "otelc_testing.go", pkgTypes: map[string]string{"M": "testing.M", "T": "testing.T", "B": "testing.B", "TB": "testing.TB"}},
		{file: "otelc_testify.go"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, tc.file, nil, parser.ParseComments)
			if err != nil {
				t.Fatal(err)
			}
			links := 0
			for _, decl := range f.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body != nil {
					continue
				}
				remote := linknameTarget(fn)
				name, ok := strings.CutPrefix(remote, gotestingImportPath+".")
				if !ok {
					t.Errorf("%s: //go:linkname target %q is not in gotesting", fn.Name.Name, remote)
					continue
				}
				links++
				target, ok := targets[name]
				if !ok {
					t.Errorf("%s: gotesting has no function %s", fn.Name.Name, name)
					continue
				}
				if got, want := signature(fn.Type, tc.pkgTypes), signature(target.Type, nil); got != want {
					t.Errorf("%s: signature %s, gotesting.%s has %s", fn.Name.Name, got, name, want)
				}
			}
			if links == 0 {
				t.Fatal("found no //go:linkname declarations")
			}
		})
	}
}

func gotestingFuncs(t *testing.T) map[string]*ast.FuncDecl {
	t.Helper()
	dir := filepath.Join("..", "internal", "civisibility", "integrations", "gotesting")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	funcs := map[string]*ast.FuncDecl{}
	fset := token.NewFileSet()
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && linknameTarget(fn) == fn.Name.Name {
				funcs[fn.Name.Name] = fn
			}
		}
	}
	return funcs
}

// linknameTarget returns the remote name of the //go:linkname directive above
// fn, or the local name for the one-argument form.
func linknameTarget(fn *ast.FuncDecl) string {
	if fn.Doc == nil {
		return ""
	}
	for _, c := range fn.Doc.List {
		fields := strings.Fields(c.Text)
		if len(fields) < 2 || fields[0] != "//go:linkname" || fields[1] != fn.Name.Name {
			continue
		}
		if len(fields) == 2 {
			return fields[1]
		}
		return fields[2]
	}
	return ""
}

// signature prints the parameter and result types of ft, without names.
func signature(ft *ast.FuncType, pkgTypes map[string]string) string {
	list := func(fl *ast.FieldList) string {
		if fl == nil {
			return "()"
		}
		var types []string
		for _, field := range fl.List {
			n := max(len(field.Names), 1)
			for range n {
				types = append(types, typeString(field.Type, pkgTypes))
			}
		}
		return "(" + strings.Join(types, ", ") + ")"
	}
	return list(ft.Params) + " " + list(ft.Results)
}

func typeString(expr ast.Expr, pkgTypes map[string]string) string {
	expr = qualify(expr, pkgTypes)
	var sb strings.Builder
	_ = printer.Fprint(&sb, token.NewFileSet(), expr)
	s := sb.String()
	return strings.ReplaceAll(s, "interface{}", "any")
}

// qualify returns a copy of expr where the names in pkgTypes are replaced by
// their qualified form.
func qualify(expr ast.Expr, pkgTypes map[string]string) ast.Expr {
	switch e := expr.(type) {
	case *ast.Ident:
		if q, ok := pkgTypes[e.Name]; ok {
			return ast.NewIdent(q)
		}
		return e
	case *ast.StarExpr:
		return &ast.StarExpr{X: qualify(e.X, pkgTypes)}
	case *ast.FuncType:
		cp := func(fl *ast.FieldList) *ast.FieldList {
			if fl == nil {
				return nil
			}
			out := &ast.FieldList{}
			for _, f := range fl.List {
				out.List = append(out.List, &ast.Field{Type: qualify(f.Type, pkgTypes)})
			}
			return out
		}
		return &ast.FuncType{Params: cp(e.Params), Results: cp(e.Results)}
	default:
		return expr
	}
}
