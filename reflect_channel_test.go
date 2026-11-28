package main

import "testing"

func TestLocalChannelSend(t *testing.T) {
	pkg := buildTestSSAPackage(t, `package p
func local() {
	c := make(chan any, 1)
	c <- struct{ Private int }{1}
	<-c
}
func foreign(c chan any) {
	c <- struct{ Shared int }{2}
}
`)
	restoreOnCleanup(t, &flagSeed)
	flagSeed = seedFlag{bytes: []byte("channel-send")}
	ri := reflectInspector{pkg: pkg.Pkg, result: pkgCache{
		ReflectedObjects: map[string]bool{}, ReflectObjectNames: map[string]string{},
	}}
	ri.recordReflection(pkg)
	shared := false
	for _, name := range ri.result.ReflectObjectNames {
		switch name {
		case "Private":
			t.Error("local send recorded the private field")
		case "Shared":
			shared = true
		}
	}
	if !shared {
		t.Error("send on caller's channel lost the field name")
	}
}
