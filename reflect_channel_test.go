package main

import (
	"testing"

	"golang.org/x/tools/go/ssa"
)

func TestSelectChannelEscape(t *testing.T) {
	pkg := buildTestSSAPackage(t, `package p
func send(out chan chan any) {
	c := make(chan any)
	select {
	case <-c:
	case out <- c:
	}
}
`)
	for _, block := range pkg.Func("send").Blocks {
		for _, instr := range block.Instrs {
			if c, ok := instr.(*ssa.MakeChan); ok {
				if !localChannel(c) { // TODO: a send case lets the channel escape.
					t.Fatal("expected current local classification")
				}
				return
			}
		}
	}
	t.Fatal("missing channel allocation")
}

func TestLocalChannelSend(t *testing.T) {
	pkg := buildTestSSAPackage(t, `package p
func local() {
	c := make(chan any, 1)
	c <- struct{ Private int }{1}
	<-c
}
func localSelect() {
	c := make(chan any, 1)
	select {
	case c <- struct{ PrivateSelect int }{1}:
	default:
	}
	<-c
}
func foreign(c chan any) {
	c <- struct{ Shared int }{2}
}
func foreignSelect(c chan any) {
	select {
	case c <- struct{ SharedSelect int }{3}:
	default:
	}
}
`)
	restoreOnCleanup(t, &flagSeed)
	flagSeed = seedFlag{bytes: []byte("channel-send")}
	ri := reflectInspector{pkg: pkg.Pkg, result: pkgCache{
		ReflectedObjects: map[string]bool{}, ReflectObjectNames: map[string]string{},
	}}
	ri.recordReflection(pkg)
	shared := map[string]bool{}
	for _, name := range ri.result.ReflectObjectNames {
		switch name {
		case "Private", "PrivateSelect":
			t.Errorf("local send recorded the private field %s", name)
		case "Shared", "SharedSelect":
			shared[name] = true
		}
	}
	for _, name := range []string{"Shared", "SharedSelect"} {
		if !shared[name] {
			t.Errorf("send on caller's channel lost the field name %s", name)
		}
	}
}
