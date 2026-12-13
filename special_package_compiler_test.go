// Copyright (c) 2026, The Garble Authors.
// See LICENSE for licensing information.

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"mvdan.cc/garble/internal/patcher"
)

func TestMappedReflectHeaderWriteBarrier(t *testing.T) {
	dir := t.TempDir()
	goenv := func(key string) string {
		t.Helper()
		out, err := exec.Command("go", "env", key).CombinedOutput()
		if err != nil {
			t.Fatalf("go env %s: %v\n%s", key, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	compiler, err := patcher.PatchCompiler(os.Getenv(patcher.GoSrcEnv), goenv("GOROOT"), goenv("GOVERSION"), filepath.Join(cache, "garble"), dir)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, data string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	compile := func(mapping, symbols string, args ...string) string {
		t.Helper()
		cmd := exec.Command(compiler, args...)
		cmd.Env = append(os.Environ(),
			patcher.PkgPathMapEnv+"="+write("pkgpath-map.txt", mapping),
			patcher.SymbolMapEnv+"="+write("symbol-map.txt", symbols),
			patcher.LiteralInitsEnv+"=")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("compile: %v\n%s", err, out)
		}
		return string(out)
	}
	header := write("header.go", "package reflect\ntype SliceHeader struct { Data uintptr; Len, Cap int }\ntype StringHeader struct { Data uintptr; Len int }\n")
	// An obfuscated reflect package hashes the two header type names, along with
	// the fields around Data, which cmd/compile matches by its source spelling.
	obfuscatedHeader := write("obfuscated.go", "package h7Ks\n"+
		"type ZVUsai struct { Data uintptr; WLGpeXtpsTH int; Za60UVzA int }\n"+
		"type Qoti_11N8 struct { Data uintptr; ZdDkiJ_zAd int }\n")
	const obfuscatedSymbols = "h7Ks.ZVUsai=reflect.SliceHeader,h7Ks.Qoti_11N8=reflect.StringHeader"
	for _, tc := range []struct {
		name, path, mapping, symbols, header, sliceType, stringType string
		barriers                                                    int
	}{
		{"ordinary", "reflect", "", "", header, "SliceHeader", "StringHeader", 2},
		{"mapped", "hashedreflect", "hashedreflect=reflect", "", header, "SliceHeader", "StringHeader", 2},
		{"obfuscated", "h7Ks", "h7Ks=reflect", obfuscatedSymbols, obfuscatedHeader, "ZVUsai", "Qoti_11N8", 2},
		{"unrelated", "unrelated", "", "", header, "SliceHeader", "StringHeader", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := filepath.Join(dir, tc.name+".a")
			compile(tc.mapping, tc.symbols, "-p", tc.path, "-pack", "-o", archive, tc.header)
			importcfg := write(tc.name+".importcfg", "packagefile "+tc.path+"="+archive+"\n")
			probe := write(tc.name+".go", "package p\nimport pkg \""+tc.path+"\"\nvar S pkg."+tc.sliceType+"\nvar T pkg."+tc.stringType+"\nfunc Store(p uintptr) { S.Data = p; T.Data = p }\n")
			out := compile(tc.mapping, tc.symbols, "-p", "p", "-importcfg", importcfg, "-d=wb", "-o", filepath.Join(dir, tc.name+".o"), probe)
			if got := strings.Count(out, "write barrier"); got != tc.barriers {
				t.Fatalf("reflect header stores generated %d write barriers, want %d:\n%s", got, tc.barriers, out)
			}
		})
	}
}
