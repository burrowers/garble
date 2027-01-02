// Copyright (c) 2020, The Garble Authors.
// See LICENSE for licensing information.

package literals

import (
	"go/ast"
	"go/parser"
	"go/types"
	"math/rand"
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
	file, fset := CheckSource(t, "namedshadow", "namedshadow.go", src, parser.SkipObjectResolution, info)

	Obfuscate(rand.New(rand.NewSource(1)), file, info, nil, nil, nil, func(r *rand.Rand, base string) string { return base })

	for _, test := range []struct {
		fn, marker string
		decoded    bool
	}{
		{"plain", "plain field marker", true},
		{"other", "other field marker", true},
		{"shadowed", "shadowed field marker", false},
		{"nested", "nested field marker", false},
		{"plainString", "plain string marker", true},
	} {
		got := printedFunc(t, fset, file, test.fn)
		if strings.Contains(got, test.marker) == test.decoded {
			t.Errorf("%s decoded = %v, want %v", test.fn, !test.decoded, test.decoded)
		}
	}
}
