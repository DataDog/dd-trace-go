// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package endpointhook

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

type reporter struct{}

func (reporter) ReportedRoute(*chi.Context) string { return "/test" }

func TestWrapGateAndParams(t *testing.T) {
	for _, tc := range []struct {
		name         string
		marker       bool
		disabled     bool
		depth        int
		wildcard     bool
		keys, values []string
		want         map[string]string
	}{
		{name: "no marker", keys: []string{"id"}, values: []string{"42"}},
		{name: "disabled", marker: true, disabled: true, keys: []string{"id"}, values: []string{"42"}},
		{name: "equal depth", marker: true, depth: 1, keys: []string{"id"}, values: []string{"42"}},
		{name: "empty", marker: true},
		{name: "missing value", marker: true, keys: []string{"id"}},
		{name: "extra value", marker: true, keys: []string{"id"}, values: []string{"42", "extra"}},
		{name: "last wins", marker: true, keys: []string{"id", "*", "id"}, values: []string{"1", "tail", "2"}, want: map[string]string{"id": "2"}},
		{name: "wildcard", marker: true, wildcard: true, keys: []string{"*", "*"}, values: []string{"a", "b"}, want: map[string]string{"*": "b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restore := SetWovenForTest(true)
			t.Cleanup(restore)
			var got map[string]string
			calls, handled := 0, 0
			t.Cleanup(SetRouteMatchedForTest(func(_ context.Context, route string, p map[string]string) error {
				calls++
				if route != "/test" {
					t.Errorf("route = %q", route)
				}
				got = p
				return nil
			}))
			h := Wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { handled++ }), tc.wildcard)
			rctx := chi.NewRouteContext()
			rctx.RoutePatterns = []string{"/test"}
			rctx.URLParams.Keys, rctx.URLParams.Values = tc.keys, tc.values
			ctx := context.WithValue(context.Background(), chi.RouteCtxKey, rctx)
			if tc.marker {
				ctx = With(ctx, Marker{Depth: tc.depth, Route: reporter{}})
				if tc.disabled {
					ctx = With(ctx, Marker{Disabled: true})
				}
			}
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil).WithContext(ctx))
			wantCalls := 0
			if tc.want != nil {
				wantCalls = 1
			}
			if calls != wantCalls || handled != 1 || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("calls=%d handled=%d params=%v", calls, handled, got)
			}
		})
	}
}

func TestWrapErrorWithoutOperationRunsHandler(t *testing.T) {
	t.Cleanup(SetWovenForTest(false))
	t.Cleanup(SetRouteMatchedForTest(func(context.Context, string, map[string]string) error {
		return errors.New("block")
	}))
	handled := 0
	h := Wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { handled++ }), false)
	rctx := chi.NewRouteContext()
	rctx.RoutePatterns = []string{"/users/{id}"}
	rctx.URLParams.Keys = []string{"id"}
	rctx.URLParams.Values = []string{"42"}
	ctx := context.WithValue(context.Background(), chi.RouteCtxKey, rctx)
	ctx = With(ctx, Marker{Route: reporter{}})
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil).WithContext(ctx))
	if handled != 1 {
		t.Fatalf("handler calls = %d, want 1", handled)
	}
}

func TestWrapMountAliases(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		calls   int
	}{
		{"/files/{id}", 1},
		{"/files/{id}/", 1},
		{"/files/{id}/*", 0},
		{"/other", 0},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			t.Cleanup(SetWovenForTest(false))
			calls, handled := 0, 0
			t.Cleanup(SetRouteMatchedForTest(func(context.Context, string, map[string]string) error {
				calls++
				return nil
			}))
			original := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { handled++ })
			h := WrapMountAliases(original, "/files/{id}")
			if got := h.(interface{ Unwrap() http.Handler }).Unwrap(); reflect.ValueOf(got).Pointer() != reflect.ValueOf(original).Pointer() {
				t.Fatal("Unwrap did not return the original handler")
			}
			rctx := chi.NewRouteContext()
			rctx.RoutePatterns = []string{tc.pattern}
			rctx.URLParams.Keys, rctx.URLParams.Values = []string{"id"}, []string{"42"}
			ctx := context.WithValue(context.Background(), chi.RouteCtxKey, rctx)
			ctx = With(ctx, Marker{Route: reporter{}})
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil).WithContext(ctx))
			if calls != tc.calls || handled != 1 {
				t.Fatalf("calls=%d handled=%d", calls, handled)
			}
		})
	}
	if WrapMountAliases(nil, "/files") != nil {
		t.Fatal("nil handler changed")
	}
}

func TestWrapNoRouteContext(t *testing.T) {
	t.Cleanup(SetWovenForTest(false))
	calls, handled := 0, 0
	t.Cleanup(SetRouteMatchedForTest(func(context.Context, string, map[string]string) error { calls++; return nil }))
	original := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { handled++ })
	wrapped := Wrap(original, false)
	if got := wrapped.(interface{ Unwrap() http.Handler }).Unwrap(); reflect.ValueOf(got).Pointer() != reflect.ValueOf(original).Pointer() {
		t.Fatal("Unwrap did not return the original handler")
	}
	ctx := With(context.Background(), Marker{Route: reporter{}})
	wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil).WithContext(ctx))
	if calls != 0 || handled != 1 {
		t.Fatalf("calls=%d handled=%d", calls, handled)
	}
}

func TestWrapNilAndWoven(t *testing.T) {
	restore := SetWovenForTest(false)
	defer restore()
	if Woven() {
		t.Fatal("woven before Wrap")
	}
	if Wrap(nil, false) != nil || !Woven() {
		t.Fatal("nil or woven state")
	}
	reset := SetWovenForTest(false)
	if Woven() {
		t.Fatal("test setter did not change woven state")
	}
	reset()
	if !Woven() {
		t.Fatal("test setter did not restore woven state")
	}
}

func TestWrapZeroValueState(t *testing.T) {
	pkgs, err := parser.ParseDir(token.NewFileSet(), ".", func(info os.FileInfo) bool {
		return !strings.HasSuffix(info.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg := pkgs["endpointhook"]
	if pkg == nil {
		t.Fatal("endpointhook package not found")
	}
	var wovenDecl *ast.Object
	functions := map[string]*ast.FuncDecl{}
	globals := map[string]bool{}
	for _, f := range pkg.Files {
		if decl := f.Scope.Lookup("woven"); decl != nil {
			wovenDecl = decl
		}
		for _, decl := range f.Decls {
			if vars, ok := decl.(*ast.GenDecl); ok && vars.Tok == token.VAR {
				for _, spec := range vars.Specs {
					for _, id := range spec.(*ast.ValueSpec).Names {
						globals[id.Name] = true
					}
				}
			}
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
				functions[fn.Name.Name] = fn
			}
		}
	}
	if wovenDecl == nil || wovenDecl.Kind != ast.Var {
		t.Fatal("woven must be a variable")
	}
	spec, ok := wovenDecl.Decl.(*ast.ValueSpec)
	if !ok || len(spec.Values) != 0 {
		t.Fatal("woven must have a zero-value declaration")
	}
	typ, ok := spec.Type.(*ast.SelectorExpr)
	if !ok || typ.Sel.Name != "Bool" {
		t.Fatal("woven must have type atomic.Bool")
	}
	if pkg, ok := typ.X.(*ast.Ident); !ok || pkg.Name != "atomic" {
		t.Fatal("woven must have type atomic.Bool")
	}
	for _, name := range []string{"Wrap", "WrapMountAliases"} {
		fn := functions[name]
		if fn == nil {
			t.Fatalf("%s missing", name)
		}
		stores := 0
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && globals[id.Name] && (name != "Wrap" || id.Name != "woven") {
				t.Errorf("%s: unexpected package state %s", name, id.Name)
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fun := call.Fun.(type) {
			case *ast.SelectorExpr:
				id, ok := fun.X.(*ast.Ident)
				value, valid := callArgIdent(call)
				if name != "Wrap" || !ok || id.Name != "woven" || fun.Sel.Name != "Store" || !valid || value != "true" {
					t.Errorf("%s: unexpected selector call", name)
				} else {
					stores++
				}
			case *ast.Ident:
				if name != "WrapMountAliases" || (fun.Name != "len" && fun.Name != "Wrap") {
					t.Errorf("%s: unexpected call to %s", name, fun.Name)
				}
			default:
				t.Errorf("%s: unexpected call %T", name, call.Fun)
			}
			return true
		})
		if name == "Wrap" && stores != 1 {
			t.Errorf("Wrap must store true once, got %d stores", stores)
		}
	}
}

func callArgIdent(call *ast.CallExpr) (string, bool) {
	if len(call.Args) != 1 {
		return "", false
	}
	id, ok := call.Args[0].(*ast.Ident)
	if !ok {
		return "", false
	}
	return id.Name, true
}
