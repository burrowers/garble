package main

import (
	"go/ast"
	"go/importer"
	"go/token"
	"go/types"
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

func buildTestSSAPackage(tb testing.TB, src string) *ssa.Package {
	tb.Helper()
	fset := token.NewFileSet()
	file := parseTestFile(tb, fset, "p.go", src, 0)
	pkg, _, err := ssautil.BuildPackage(&types.Config{Importer: importer.Default()}, fset, types.NewPackage(file.Name.Name, file.Name.Name), []*ast.File{file}, 0)
	if err != nil {
		tb.Fatal(err)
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
	want := []reflectContainerStore{
		{Func: "sync.put", Param: 1, Container: 0},
		{Func: "sync.swap", Param: 3, Container: 0},
	}
	if got := ri.result.ReflectContainerStores; !slices.Equal(got, want) {
		t.Fatalf("container stores = %+v, want %+v", got, want)
	}
}

func TestContainerOwnValueStore(t *testing.T) {
	setupReflectFlowCache(t)
	pkg := buildTestSSAPackage(t, `package p
type Own struct{ OwnAlpha string }
func fill(s []any) { s[0] = Own{OwnAlpha: "v"} }
func (h *Holder) set() { h.Items[0] = Own{OwnAlpha: "h"} }
type Holder struct{ Items []any }
`)
	ri := &reflectInspector{
		pkg:                  pkg.Pkg,
		lpkg:                 &listedPackage{ImportPath: pkg.Pkg.Path()},
		walkedInstantiations: make(map[types.Type]bool),
		result: pkgCache{
			ReflectedObjects:   make(map[string]bool),
			ReflectObjectNames: make(map[string]string),
		},
	}
	ri.indexParamSummaries()
	ri.recordParamStores(pkg)
	byFunc := make(map[string]reflectContainerStore)
	for _, store := range ri.result.ReflectContainerStores {
		byFunc[store.Func] = store
	}
	if len(byFunc) != 2 {
		t.Fatalf("container stores = %+v, want one per function", ri.result.ReflectContainerStores)
	}
	fill := byFunc["p.fill"]
	set := byFunc["(*p.Holder).set"]
	if fill.Param != -1 || fill.Container != 0 || !strings.Contains(fill.Names, "OwnAlpha") {
		t.Fatalf("slice store = %+v, want own-value summary with recorded names", fill)
	}
	if set.Param != -1 || !set.Recv || !strings.Contains(set.Names, "OwnAlpha") {
		t.Fatalf("method store = %+v, want own-value summary with recorded names", set)
	}
}
