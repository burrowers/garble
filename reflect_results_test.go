package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

func TestReflectedTupleResult(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", `package p
func pair(a, b any) (any, any) { return a, b }
func second(a, b any) any { _, y := pair(a, b); return y }
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg, _, err := ssautil.BuildPackage(&types.Config{}, fset, types.NewPackage("p", "p"), []*ast.File{file}, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Give the caller the same result summaries it would read from a dependency.
	var producer reflectInspector
	producer.recordParamStores(pkg)
	consumer := reflectInspector{result: producer.result}
	consumer.indexParamSummaries()
	fn := pkg.Func("second")
	for _, instr := range fn.Blocks[0].Instrs {
		if ret, ok := instr.(*ssa.Return); ok {
			consumer.recordArgReflected(fn, ret.Results[0], make(map[ssa.Value]bool))
		}
	}
	got := consumer.reflectedParams[fn]
	// TODO: reflecting only result one should leave parameter zero alone.
	if !got[0] || !got[1] {
		t.Fatalf("reflected parameters = %v, want both", got)
	}
}
