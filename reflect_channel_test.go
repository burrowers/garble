package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"golang.org/x/tools/go/ssa/ssautil"
)

func TestLocalChannelSend(t *testing.T) {
	t.Skip("TODO: keep names private when a channel stays local")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", `package p
func local() {
	c := make(chan any, 1)
	c <- struct{ Private int }{1}
	<-c
}
func foreign(c chan any) {
	c <- struct{ Shared int }{2}
}
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg, _, err := ssautil.BuildPackage(&types.Config{}, fset, types.NewPackage("p", "p"), []*ast.File{file}, 0)
	if err != nil {
		t.Fatal(err)
	}
	oldSeed := flagSeed
	t.Cleanup(func() { flagSeed = oldSeed })
	flagSeed = seedFlag{bytes: []byte("channel-send")}
	ri := reflectInspector{pkg: pkg.Pkg, result: pkgCache{
		ReflectedObjects: map[string]bool{}, ReflectObjectNames: map[string]string{},
	}}
	ri.checkFunction(pkg.Func("local"))
	if len(ri.result.ReflectObjectNames) != 0 {
		t.Errorf("local send recorded %v", ri.result.ReflectObjectNames)
	}
	ri.checkFunction(pkg.Func("foreign"))
	for _, name := range ri.result.ReflectObjectNames {
		if name == "Shared" {
			return
		}
	}
	t.Error("send on caller's channel lost the field name")
}
