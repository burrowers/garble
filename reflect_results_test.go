package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"testing"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

func buildTestSSAPackage(t *testing.T, src string) *ssa.Package {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg, _, err := ssautil.BuildPackage(&types.Config{}, fset, types.NewPackage(file.Name.Name, file.Name.Name), []*ast.File{file}, 0)
	if err != nil {
		t.Fatal(err)
	}
	return pkg
}

func TestReflectedTupleResult(t *testing.T) {
	pkg := buildTestSSAPackage(t, `package p
func pair(a, b any) (any, any) { return a, b }
func second(a, b any) any { _, y := pair(a, b); return y }
`)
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
	if got[0] || !got[1] {
		t.Fatalf("reflected parameters = %v, want only parameter 1", got)
	}
}

func TestReflectCommaOK(t *testing.T) {
	pkg := buildTestSSAPackage(t, `package p
func lookup(m map[int]any) bool { _, ok := m[0]; return ok }
func receive(c chan any) bool { _, ok := <-c; return ok }
func assertion(x any) bool { _, ok := x.(interface{ F() }); return ok }
func concrete(x any) int { return x.(int) }
`)
	for _, name := range []string{"lookup", "receive", "assertion", "concrete"} {
		fn := pkg.Func(name)
		var ri reflectInspector
		for _, instr := range fn.Blocks[0].Instrs {
			if ret, ok := instr.(*ssa.Return); ok {
				if param := ri.recordArgReflected(fn, ret.Results[0], make(map[ssa.Value]bool)); param != nil {
					t.Errorf("%s unexpectedly reflected %s", name, param.Name())
				}
			}
		}
	}
}

func TestContainerMethodStores(t *testing.T) {
	// Model the method signatures without depending on sync.Pool retaining
	// a value across a garbage collection or a goroutine migration.
	pkg := buildTestSSAPackage(t, `package sync
type Pool struct{}
func (*Pool) Put(any) {}
type Map struct{}
func (*Map) Load(any) (any, bool) { return nil, false }
func (*Map) CompareAndSwap(key, old, next any) bool { return false }
func put(p *Pool, v any) { p.Put(v) }
func lookup(m *Map, k any) { m.Load(k) }
func swap(m *Map, k, old, next any) { m.CompareAndSwap(k, old, next) }
`)
	var ri reflectInspector
	ri.indexParamSummaries()
	ri.recordParamStores(pkg)
	// TODO: Load and the comparison operands do not write into the map.
	want := []reflectContainerStore{
		{Func: "sync.lookup", Param: 1, Container: 0},
		{Func: "sync.put", Param: 1, Container: 0},
		{Func: "sync.swap", Param: 1, Container: 0},
		{Func: "sync.swap", Param: 2, Container: 0},
		{Func: "sync.swap", Param: 3, Container: 0},
	}
	if got := ri.result.ReflectContainerStores; !slices.Equal(got, want) {
		t.Fatalf("container stores = %+v, want %+v", got, want)
	}
}
