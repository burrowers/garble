// Copyright (c) 2026, The Garble Authors.
// See LICENSE for licensing information.

package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"testing"
)

func TestGeneratedHeaderPreservesOriginalBodyPositions(t *testing.T) {
	restoreOnCleanup(t, &fset)
	fset = token.NewFileSet()
	file := parseTestFile(t, fset, "original.go", "package p\nfunc original() { println(1) }\n", 0)
	fn := file.Decls[0].(*ast.FuncDecl)
	fn.Name.NamePos = token.NoPos
	fn.Type.Func = token.NoPos
	fn.Type.Params.Opening = token.NoPos
	fn.Type.Params.Closing = token.NoPos
	src, err := printFile(&listedPackage{ImportPath: "p", CompiledGoFiles: []string{"original.go"}}, file)
	if err != nil {
		t.Fatal(err)
	}
	// The body still points at its original line, even though the function
	// header around it has no position of its own.
	outSet := token.NewFileSet()
	output, err := parser.ParseFile(outSet, "", src, 0)
	if err != nil {
		t.Fatalf("%v\n%s", err, src)
	}
	var call *ast.CallExpr
	for node := range ast.Preorder(output.Decls[0]) {
		if c, ok := node.(*ast.CallExpr); ok {
			call = c
			break
		}
	}
	if call == nil {
		t.Fatalf("missing call in printed source: %s", src)
	}
	if p := outSet.Position(call.Lparen); p.Filename == "" || p.Line != 2 {
		t.Fatalf("original body source position lost: %v\n%s", p, src)
	}
}

func TestGeneratedFunctionPositions(t *testing.T) {
	restoreOnCleanup(t, &fset)
	fset = token.NewFileSet()
	file := parseTestFile(t, fset, "original.go", "package p\nfunc original() { println(1) }\nfunc following() { println(2) }\n", 0)
	generated := parseTestFile(t, token.NewFileSet(), "", "package p\nfunc opaque(x []byte) string {\n y := string(x)\n return y\n}\n", 0)
	// Match the positionless AST emitted by the literal helper generator.
	decl := generated.Decls[0].(*ast.FuncDecl)
	for node := range ast.Preorder(decl) {
		v := reflect.ValueOf(node).Elem()
		for i := 0; i < v.NumField(); i++ {
			if v.Field(i).Type() == reflect.TypeFor[token.Pos]() {
				v.Field(i).SetInt(0)
			}
		}
	}
	file.Decls = []ast.Decl{file.Decls[0], decl, file.Decls[1]}
	src, err := printFile(&listedPackage{ImportPath: "p", CompiledGoFiles: []string{"original.go"}}, file)
	if err != nil {
		t.Fatal(err)
	}
	outSet := token.NewFileSet()
	output, err := parser.ParseFile(outSet, "", src, 0)
	if err != nil {
		t.Fatalf("%v\n%s", err, src)
	}
	helper := output.Decls[1].(*ast.FuncDecl)
	for node := range ast.Preorder(helper.Body) {
		p := outSet.Position(node.Pos())
		if p.Filename != "" || p.Line != 1 {
			t.Fatalf("artificial helper position %v\n%s", p, src)
		}
	}
	// Both original calls keep their own line; the generated helper above
	// carries no hashed filename at all.
	want := []int{2, 3}
	callIndex := 0
	for _, decl := range []ast.Decl{output.Decls[0], output.Decls[2]} {
		for node := range ast.Preorder(decl) {
			c, ok := node.(*ast.CallExpr)
			if !ok {
				continue
			}
			if callIndex >= len(want) {
				t.Fatalf("unexpected extra call in printed source: %s", src)
			}
			if p := outSet.Position(c.Lparen); p.Filename == "" || p.Line != want[callIndex] {
				t.Fatalf("original call position lost: %v\n%s", p, src)
			}
			callIndex++
		}
	}
	if callIndex != len(want) {
		t.Fatalf("original call position lost: %s", src)
	}
}

// A selector dot is positioned on the receiver's final token line, which must
// survive a renamed receiver identifier and a multi-line receiver.
func TestSelectorDotOriginLine(t *testing.T) {
	restoreOnCleanup(t, &fset)
	for _, tc := range []struct {
		name   string
		src    string
		want   int
		rename bool
	}{
		{
			name:   "renamed receiver",
			src:    "package p\n\nfunc f() {\n\tvar p *T\n\t_ = p.\n\t\tN\n}\n",
			want:   5,
			rename: true,
		},
		{
			name: "multi-line receiver",
			src:  "package p\n\nfunc f() {\n\t_ = g(`a\nb`).\n\t\tN\n}\n",
			want: 5,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fset = token.NewFileSet()
			file := parseTestFile(t, fset, "original.go", tc.src, 0)
			var sel *ast.SelectorExpr
			for node := range ast.Preorder(file) {
				if s, ok := node.(*ast.SelectorExpr); ok {
					sel = s
					break
				}
			}
			if sel == nil {
				t.Fatal("missing selector")
			}
			if tc.rename {
				if id, ok := sel.X.(*ast.Ident); ok {
					// Match the longer obfuscated spelling an identifier
					// gets while its token positions stay in the original file.
					id.Name = "abcd"
				}
			}
			if got := fset.Position(selectorDotOrigin(sel)).Line; got != tc.want {
				t.Fatalf("selector dot origin line = %d, want %d", got, tc.want)
			}
		})
	}
}

// A type assertion dot is positioned on the receiver's final token line, not
// on a later opening parenthesis.
func TestTypeAssertDotPosition(t *testing.T) {
	restoreOnCleanup(t, &fset)
	for _, tc := range []struct {
		name   string
		src    string
		want   int
		rename bool
	}{
		{
			name: "split assertion",
			src:  "package p\n\nfunc f() {\n\tvar x any\n\t_ = x. /* c */\n\t\t(int)\n}\n",
			want: 5,
		},
		{
			name:   "renamed receiver",
			src:    "package p\n\nfunc f() {\n\tvar x any\n\t_ = x.\n\t\t(int)\n}\n",
			want:   5,
			rename: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fset = token.NewFileSet()
			file := parseTestFile(t, fset, "original.go", tc.src, 0)
			var ta *ast.TypeAssertExpr
			for node := range ast.Preorder(file) {
				if a, ok := node.(*ast.TypeAssertExpr); ok {
					ta = a
					break
				}
			}
			if ta == nil {
				t.Fatal("missing type assertion")
			}
			if tc.rename {
				if id, ok := ta.X.(*ast.Ident); ok {
					id.Name = "abcd"
				}
			}
			positions := appendExprPositions(nil, ta)
			if len(positions) != 2 {
				t.Fatalf("got %d positions, want 2", len(positions))
			}
			if got := fset.Position(positions[1]).Line; got != tc.want {
				t.Fatalf("type assertion dot line = %d, want %d", got, tc.want)
			}
		})
	}
}
