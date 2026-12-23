// Copyright (c) 2026, The Garble Authors.
// See LICENSE for licensing information.

package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

func TestExportAPI(t *testing.T) {
	const path = "example.com/lib"
	plan := &sourceExporter{module: path, paths: map[string]string{path: path}}
	check := func(t *testing.T, src string) *types.Package {
		t.Helper()
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "lib.go", "package lib\n"+src, 0)
		if err != nil {
			t.Fatal(err)
		}
		pkg, err := (&types.Config{}).Check(path, fset, []*ast.File{file}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return pkg
	}
	const source = `
type hidden[T ~int | ~string] struct { Next *hidden[T]; Value T; private bool }
func (*hidden[T]) Get(x ...T) T { panic(0) }
type Box[T ~int | ~string] = hidden[T]
type Reader interface { Read() int; seal() }
func New[A, B any](x A, y B) *hidden[int] { return nil }
var Callback func(int)
const Limit = 1 << 100
`
	old := check(t, source)
	renamed := strings.NewReplacer(
		"hidden", plan.name(old.Scope().Lookup("hidden")),
		"seal", plan.name(old.Scope().Lookup("Reader").Type().Underlying().(*types.Interface).ExplicitMethod(1)),
		"private", "other", "(x A,", "(arg X,", "[A, B", "[X, B",
	).Replace(source)
	for _, test := range []struct{ name, from, to, want string }{
		{"renames", "", "", ""},
		{"constraint", "Box[T ~int | ~string]", "Box[T ~int]", "Box"},
		{"field", "Value T", "Value int", "Box"},
		{"field name", "Value T", "Data T", "Box"},
		{"method", "Get(", "Fetch(", "Box"},
		{"receiver", "func (*", "func (", "Box"},
		{"variadic", "...T", "[]T", "Box"},
		{"interface", "Read() int", "Read() bool", "Reader"},
		{"parameter", "y B", "y X", "New"},
		{"argument", "[int]", "[string]", "New"},
		{"kind", "var Callback func(int)", "func Callback(int) {}", "Callback"},
		{"value", "1 << 100", "1 << 100 + 1", "Limit"},
		{"type", "1 << 100", "float64(1 << 100)", "Limit"},
		{"removed", "Limit", "limit", "Limit"},
		{"added", "", "const Extra = 0\n", "Extra"},
	} {
		t.Run(test.name, func(t *testing.T) {
			next := check(t, strings.Replace(renamed, test.from, test.to, 1))
			c := apiComparison{plan: plan, seen: make(map[[2]*types.Named]bool)}
			err := c.compare(old, next)
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), path+"."+test.want)) {
				t.Fatalf("want changed declaration %q, got %v", test.want, err)
			}
		})
	}
}

func TestExportAPIStaged(t *testing.T) {
	const path = "example.com/lib"
	dir := t.TempDir()
	write := func(name, src string) {
		t.Helper()
		f := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module "+path+"\ngo 1.27\n")
	write("internal/data/data.go", "package data; type Item struct { Field int }")
	write("lib.go", "package lib; import \"example.com/lib/internal/data\"; var Entry data.Item")
	target := exportTarget{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Tags: "special"}
	pkgs, err := packages.Load(&packages.Config{Dir: dir, Env: target.env(), Mode: packages.LoadSyntax}, "./...")
	if err != nil {
		t.Fatal(err)
	}
	if err := exportPackageErrors(pkgs); err != nil {
		t.Fatal(err)
	}
	build := exportLoadedBuild{exportBuild: exportBuild{targets: []exportTarget{target}}, packages: pkgs}
	plan := &sourceExporter{module: path, paths: map[string]string{path: path, path + "/internal/data": path + "/internal/renamed"}}
	var item string
	for _, pkg := range pkgs {
		if pkg.Name == "data" {
			item = plan.name(pkg.Types.Scope().Lookup("Item"))
		}
	}
	if err := os.Remove(filepath.Join(dir, "internal/data/data.go")); err != nil {
		t.Fatal(err)
	}
	write("internal/renamed/data.go", "package data; type "+item+" struct { Field int }")
	write("lib.go", "package lib; import \"example.com/lib/internal/renamed\"; var Entry data."+item)
	if err := plan.checkAPI(dir, build); err != nil {
		t.Fatal(err)
	}
	write("internal/renamed/data.go", "package data; type "+item+" struct { Field bool }")
	if err := plan.checkAPI(dir, build); err == nil || !strings.Contains(err.Error(), path+".Entry") {
		t.Fatalf("expected changed Entry, got %v", err)
	}
	write("internal/renamed/data.go", "package data; type "+item+" struct { Field int }")
	write("special.go", "//go:build special\n\npackage lib; const Extra = true")
	if err := plan.checkAPI(dir, build); err == nil || !strings.Contains(err.Error(), path+".Extra") {
		t.Fatalf("expected unexpected Extra, got %v", err)
	}
}
