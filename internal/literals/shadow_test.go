// Copyright (c) 2020, The Garble Authors.
// See LICENSE for licensing information.

package literals

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"math/rand"
	"strconv"
	"strings"
	"testing"
)

// TestNamedStringShadowedSpelling covers the conversion inserted for a constant
// of a package-level named string type. If a declaration inside the enclosing
// function shadows the type's spelling, the conversion would resolve to that
// declaration after obfuscation and the file would no longer compile, so the
// literal has to keep the form it was written in instead. A declaration with a
// different name, a literal before the shadow, and a plain string literal stay
// eligible.
func TestNamedStringShadowedSpelling(t *testing.T) {
	const src = `package namedshadow

type Env string
type S struct{ E Env }

func plain() string {
	v := S{E: "plain field marker"}
	return string(v.E)
}

func other() string {
	Other := 1
	_ = Other
	v := S{E: "other field marker"}
	return string(v.E)
}

func shadowed() string {
	Env := 1
	_ = Env
	v := S{E: "shadowed field marker"}
	return string(v.E)
}

func nested() string {
	Env := 1
	_ = Env
	f := func() string {
		v := S{E: "nested field marker"}
		return string(v.E)
	}
	return f()
}

func plainString() string {
	Env := 1
	_ = Env
	return "plain string marker"
}
`
	info := &types.Info{
		Types: make(map[ast.Expr]types.TypeAndValue),
		Defs:  make(map[*ast.Ident]types.Object),
		Uses:  make(map[*ast.Ident]types.Object),
	}
	file, _ := CheckSource(t, "namedshadow", "namedshadow.go", src, parser.SkipObjectResolution, info)

	markers := make(map[string]string)
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			if value, err := strconv.Unquote(lit.Value); err == nil && strings.Contains(value, " marker") {
				markers[fn.Name.Name] = value
			}
			return true
		})
	}
	if len(markers) != 5 {
		t.Fatalf("collected %d markers, want 5: %v", len(markers), markers)
	}

	Obfuscate(rand.New(rand.NewSource(1)), file, info, nil, nil, nil, func(r *rand.Rand, base string) string { return base })

	decoded := make(map[string]bool)
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		marker := markers[fn.Name.Name]
		present := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			if value, err := strconv.Unquote(lit.Value); err == nil && value == marker {
				present = true
			}
			return true
		})
		decoded[fn.Name.Name] = !present
	}

	want := map[string]bool{
		"plain":       true,
		"other":       true,
		"shadowed":    false,
		"nested":      false,
		"plainString": true,
	}
	for name, wantDecoded := range want {
		if decoded[name] != wantDecoded {
			t.Errorf("%s decoded = %v, want %v", name, decoded[name], wantDecoded)
		}
	}
}
