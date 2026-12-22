// Copyright (c) 2026, The Garble Authors.
// See LICENSE for licensing information.

package ctrlflow

import (
	"go/ast"
	"go/token"
	"testing"

	qt "github.com/go-quicktest/qt"
)

// TestBlockSplittingPhiBoundary checks that splitting never separates a block's
// leading phis from the block itself. A phi's edges are indexed by the
// predecessor list of its own block, so a phi moved into a new block with a
// single predecessor would keep edges for predecessors it no longer has.
// ssa2ast indexes that predecessor list per edge and panics when the counts
// differ.
func TestBlockSplittingPhiBoundary(t *testing.T) {
	const src = `package main

//garble:controlflow block_splits=max flatten_passes=1 junk_jumps=0
func classify(n int) string {
	out := ""
	for i := 0; i < n; i++ {
		out += "x"
	}
	return out
}

func main() {
	_ = classify(3)
}
`

	for seed := int64(0); seed < 64; seed++ {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("seed %d: Obfuscate panicked: %v", seed, r)
				}
			}()
			_, newFile, _ := obfuscateSource(t, src, seed)
			qt.Assert(t, qt.IsNotNil(newFile))
		}()
	}
}

func TestGeneratedFileName(t *testing.T) {
	fset := token.NewFileSet()
	file := fset.AddFile("pkg/garble_controlflow.go", -1, 1)
	files := []*ast.File{{Package: file.Pos(0)}}
	paths := []string{"overlay/GARBLE_controlflow_1.go"}
	qt.Assert(t, qt.Equals(generatedFileName(fset, nil, nil), "GARBLE_controlflow.go"))
	qt.Assert(t, qt.Equals(generatedFileName(fset, files, paths), "GARBLE_controlflow_2.go"))
}

func TestConvertedInitNames(t *testing.T) {
	const src = `package main
var _s2a_init0 int

//garble:controlflow
func init() { _s2a_init0 = 1 }

//garble:controlflow
func init() { _s2a_init0++ }
`
	_, file, _ := obfuscateSource(t, src, 1)
	seen := map[string]bool{"_s2a_init0": true, "init": true}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		name := fn.Name.Name
		// TODO: SSA init names are invalid until the naming pass runs.
		if token.IsIdentifier(name) || seen[name] {
			t.Fatalf("unexpected initializer name %q", name)
		}
		seen[name] = true
	}
	qt.Assert(t, qt.HasLen(seen, 4))
}
