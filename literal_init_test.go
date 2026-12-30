// Copyright (c) 2026, The Garble Authors.
// See LICENSE for licensing information.

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/go-quicktest/qt"

	"mvdan.cc/garble/internal/patcher"
)

// Check both the global and its factory; normal Garble binaries have no nm symbols.
// checkLiteralInitReachability reports whether the given globals, by position
// among the initializers that call a factory, are reachable in the linker's
// dependency dump. Generated proxy roots are package-level variables too, but
// their initializer is a composite literal, so they are skipped rather than
// shifting the positions of the source globals.
func checkLiteralInitReachability(t interface{ Fatalf(string, ...any) }, source string, output []byte, indices []int, retained func(int) bool) {
	symbols := make(map[string]bool)
	for line := range strings.SplitSeq(string(output), "\n") {
		if _, target, ok := strings.Cut(line, " -> "); ok {
			if fields := strings.Fields(target); len(fields) > 0 {
				// Package paths can contain dots; only the final component is a name.
				name := fields[0][strings.LastIndexByte(fields[0], '.')+1:]
				symbols[name] = true
			}
		}
	}
	file, err := parser.ParseFile(token.NewFileSet(), source, nil, 0)
	if err != nil {
		t.Fatalf("parse transformed source: %v", err)
	}
	var globals []*ast.ValueSpec
	for _, decl := range file.Decls {
		if decl, ok := decl.(*ast.GenDecl); ok && decl.Tok == token.VAR {
			for _, spec := range decl.Specs {
				spec := spec.(*ast.ValueSpec)
				if len(spec.Values) == 1 {
					if _, generated := ast.Unparen(spec.Values[0]).(*ast.CompositeLit); generated {
						continue
					}
				}
				globals = append(globals, spec)
			}
		}
	}
	for _, i := range indices {
		if i >= len(globals) {
			t.Fatalf("missing global %d in %s", i, source)
		}
		global := globals[i]
		if len(global.Names) != 1 || len(global.Values) != 1 {
			t.Fatalf("unexpected global shape: %v", global)
		}
		call, ok := global.Values[0].(*ast.CallExpr)
		if !ok {
			t.Fatalf("global initializer is not a factory call: %T", global.Values[0])
		}
		factory, ok := call.Fun.(*ast.Ident)
		if !ok {
			t.Fatalf("factory is not a direct call: %T", call.Fun)
		}
		for _, name := range []string{global.Names[0].Name, factory.Name} {
			if want := retained(i); symbols[name] != want {
				t.Fatalf("%s: symbol %s retained = %v, want %v", source, name, symbols[name], want)
			}
		}
	}
}

func TestLiteralInitBuildModeCacheIdentity(t *testing.T) {
	oldCache, oldLiterals := sharedCache, flagLiterals
	defer func() { sharedCache, flagLiterals = oldCache, oldLiterals }()
	sharedCache = &sharedCacheType{BinaryContentID: []byte("test"), ListedPackages: newListedPackages()}
	flagLiterals = true
	weak := addGarbleToHash([]byte("compiler"))
	for _, tc := range []struct {
		flags           []string
		plugins, strong bool
	}{
		{nil, false, false},
		{nil, true, true},
		{[]string{"-buildmode=default"}, false, false},
		{[]string{"-buildmode=exe"}, false, false},
		{[]string{"-buildmode=pie"}, false, false},
		{[]string{"-buildmode=archive"}, false, false},
		{[]string{"-buildmode=c-archive"}, false, true},
		{[]string{"-buildmode", "c-shared"}, false, true},
		{[]string{"-buildmode=shared"}, false, true},
		{[]string{"-buildmode=plugin"}, false, true},
		{[]string{"-linkshared"}, false, true},
		{[]string{"-linkshared=false"}, false, false},
		{[]string{"-buildmode=c-shared", "-buildmode=pie"}, false, false},
	} {
		t.Run(fmt.Sprintf("%v/plugins=%v", tc.flags, tc.plugins), func(t *testing.T) {
			sharedCache.ForwardBuildFlags, sharedCache.UsesPlugins = tc.flags, tc.plugins
			data, err := sharedCache.MarshalMsg(nil)
			qt.Assert(t, qt.IsNil(err))
			var decoded sharedCacheType
			if _, err := decoded.UnmarshalMsg(data); err != nil {
				t.Fatal(err)
			}
			sharedCache = &decoded
			if strong := addGarbleToHash([]byte("compiler")) != weak; strong != tc.strong {
				t.Fatalf("strong initializer cache identity = %v, want %v", strong, tc.strong)
			}
		})
	}
	flagLiterals = false
	sharedCache.UsesPlugins = true
	withPlugin := addGarbleToHash([]byte("compiler"))
	sharedCache.UsesPlugins = false
	if withPlugin != addGarbleToHash([]byte("compiler")) {
		t.Fatal("plugin marker affects builds without literal obfuscation")
	}
}

func TestLiteralInitConstructorCache(t *testing.T) {
	original := pkgCache{
		PureConstructors:    map[string]bool{"(example.com/attribute.Key).String": true, "example.com/attribute.StringValue": true},
		ReflectAPIs:         map[string]map[int]bool{"reflect.TypeOf": {0: true}},
		ReflectCallEdges:    []reflectCallEdge{{Caller: "wrapper", Callee: "reflect.TypeOf", CallerParam: 1, CalleeParam: 0}},
		ReflectParamStores:  []reflectParamStore{{Func: "example.com/store.Put", Param: 0, Field: -1, Global: "example.com/store.Index"}},
		ReflectResultParams: []reflectResultParam{{Func: "example.com/store.Identity", Param: 0, Result: 0}},
		ReflectContainerStores: []reflectContainerStore{
			{Func: "example.com/store.Write", Param: 1, Container: 0, Channel: true},
			{Func: "example.com/store.Write", Param: 1, Container: 0},
			{Func: "example.com/store.WriteOwn", Param: -1, Container: 0, Names: "hidden\nField\n"},
		},
		ReflectCallbacks:    []reflectCallback{{Func: "example.com/store.Invoke", Callback: 1, Path: "0/", Arg: 2, Param: -1, Names: "hidden\nField\n"}},
		ReflectedObjects:    map[string]bool{"hidden": true},
		ReflectObjectNames:  map[string]string{"hidden": "original"},
		MethodNameConstants: map[string]bool{"GenericLookup": true},
	}
	data, err := original.MarshalMsg(nil)
	qt.Assert(t, qt.IsNil(err))
	var loaded pkgCache
	rest, err := loaded.UnmarshalMsg(data)
	if err != nil || len(rest) != 0 {
		t.Fatalf("cache decode: %v, remainder %d", err, len(rest))
	}
	if !reflect.DeepEqual(original.ReflectObjectNames, loaded.ReflectObjectNames) {
		t.Fatalf("cache lost the local reflected names: %#v", loaded.ReflectObjectNames)
	}
	merged := pkgCache{PureConstructors: map[string]bool{}, ReflectAPIs: map[string]map[int]bool{}, ReflectedObjects: map[string]bool{}, MethodNameConstants: map[string]bool{}}
	merged.CopyFrom(loaded)
	original.ReflectObjectNames = nil // archive records must not be copied to importers
	if !reflect.DeepEqual(original, merged) {
		t.Fatalf("cache lost summaries: %#v", merged)
	}
	merged.CopyFrom(pkgCache{
		PureConstructors:       map[string]bool{"another.Constructor": true},
		ReflectAPIs:            map[string]map[int]bool{"reflect.TypeOf": {1: true}},
		MethodNameConstants:    map[string]bool{"AnotherLookup": true},
		ReflectCallEdges:       original.ReflectCallEdges,
		ReflectParamStores:     append(original.ReflectParamStores, reflectParamStore{Func: "example.com/store.Set", Param: 1, Type: "example.com/store.Box", Field: 0}),
		ReflectResultParams:    original.ReflectResultParams,
		ReflectCallbacks:       original.ReflectCallbacks,
		ReflectContainerStores: append(original.ReflectContainerStores, reflectContainerStore{Func: "example.com/store.Set", Param: 2, Container: 0, Recv: true}),
	})
	if !merged.PureConstructors["another.Constructor"] || !merged.ReflectAPIs["reflect.TypeOf"][0] || !merged.ReflectAPIs["reflect.TypeOf"][1] || len(merged.ReflectCallEdges) != 1 {
		t.Fatalf("cache merge lost constructor or reflection summaries: %#v", merged)
	}
	if !merged.MethodNameConstants["GenericLookup"] || !merged.MethodNameConstants["AnotherLookup"] {
		t.Fatalf("cache merge lost generic method-name constants: %#v", merged.MethodNameConstants)
	}
	if len(merged.ReflectParamStores) != 2 || len(merged.ReflectResultParams) != 1 || len(merged.ReflectContainerStores) != 4 || len(merged.ReflectCallbacks) != 1 {
		t.Fatalf("cache merge duplicated or lost parameter summaries: %#v", merged)
	}
}

func TestLiteralInitLargePackage(t *testing.T) {
	if testing.Short() {
		t.Skip("large package compiler integration")
	}
	dir := t.TempDir()
	var source strings.Builder
	source.WriteString("package main\nimport (\"example.com/large/imported\"; \"example.com/large/attribute\")\n")
	for i := range 6000 {
		fmt.Fprintf(&source, "var Global%06d = %q\n", i, fmt.Sprintf("large package constant value %06d", i))
	}
	source.WriteString("var AggregateLive = [2]string{\"live main aggregate string\"}\nvar AggregateDead = [2]string{\"dead main aggregate string\"}\n")
	source.WriteString("var MapLive = map[string]rune{\"live main map key\": 'x'}\nvar MapDead = map[string]rune{\"dead main map key\": 'y'}\n")
	source.WriteString("const K1 attribute.Key = \"enum key number 1\"\nvar ConstructorLive = K1.String(\"enum value number 1\")\nvar ConstructorDead = K1.String(\"unused enum value number 1\")\n")
	source.WriteString("func main() { if ConstructorLive.Value.Text != \"enum value number 1\" || imported.ConstructorLive.Value.Text != \"enum value number 1\" || AggregateLive[0] != \"live main aggregate string\" || imported.AggregateLive.Text != \"live imported aggregate string\" || MapLive[\"live main map key\"] != 'x' || imported.MapLive[\"live imported map key\"] != 'y' { panic(\"aggregate init removed\") }; println(Global000000); println(imported.Live) }\n")
	for name, data := range map[string]string{
		"go.mod":               "module example.com/large\n\ngo 1.27\n",
		"main.go":              source.String(),
		"attribute/key.go":     "package attribute\ntype Key string\ntype Pair struct { Key Key; Value Value }\nfunc (k Key) String(v string) Pair { return Pair{k, StringValue(v)} }\n",
		"attribute/value.go":   "package attribute\ntype Value struct { Text string }\nfunc StringValue(v string) Value { return Value{v} }\n",
		"imported/imported.go": "package imported\nvar Live = \"live imported string global\"\nvar Dead = \"dead imported string global\"\ntype record struct { Text string }\nvar AggregateLive = record{\"live imported aggregate string\"}\nvar AggregateDead = record{\"dead imported aggregate string\"}\nvar MapLive = map[string]rune{\"live imported map key\": 'y'}\nvar MapDead = map[string]rune{\"dead imported map key\": 'z'}\n",
	} {
		if name == "imported/imported.go" {
			data = strings.Replace(data, "package imported\n", "package imported\nimport \"example.com/large/attribute\"\n", 1) + "const K1 attribute.Key = \"enum key number 1\"\nvar ConstructorLive = K1.String(\"enum value number 1\")\nvar ConstructorDead = K1.String(\"unused enum value number 1\")\n"
		}
		writeTestFileIn(t, dir, name, data)
	}
	self, err := os.Executable()
	qt.Assert(t, qt.IsNil(err))
	binary := filepath.Join(dir, "program")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	debugdir := filepath.Join(dir, "debug")
	cmd := exec.Command(self, "-literals", "-seed=AAAAAAAAAAA", "-debugdir="+debugdir, "build", "-ldflags=-dumpdep", "-o", binary, ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "RUN_GARBLE_MAIN=true", "GARBLE_LITERAL_INITS=stale", "GARBLE_LITERAL_INITS_FILE=/missing/inherited-manifest", "GARBLE_GO_SRC=")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("large package build: %v\n%s", err, output)
	}
	if output, err := exec.Command(binary).CombinedOutput(); err != nil || string(output) != "large package constant value 000000\nlive imported string global\n" {
		t.Fatalf("large package execution: %v\n%s", err, output)
	}
	for name, n := range map[string]int{"main.go": 6006, "imported/imported.go": 8} {
		t.Run(name, func(t *testing.T) {
			checkLiteralInitReachability(t, filepath.Join(debugdir, "garbled", "example.com/large", name), output,
				[]int{0, 1, n - 6, n - 5, n - 4, n - 3, n - 2, n - 1}, func(i int) bool { return i%2 == 0 })
		})
	}
}

func TestLiteralInitManifestCompiler(t *testing.T) {
	dir := t.TempDir()
	goroot, err := exec.Command("go", "env", "GOROOT").Output()
	qt.Assert(t, qt.IsNil(err))
	version, err := exec.Command("go", "env", "GOVERSION").Output()
	qt.Assert(t, qt.IsNil(err))
	cache, err := os.UserCacheDir()
	qt.Assert(t, qt.IsNil(err))
	compiler, err := patcher.PatchCompiler("", strings.TrimSpace(string(goroot)), strings.TrimSpace(string(version)), filepath.Join(cache, "garble"), dir)
	qt.Assert(t, qt.IsNil(err))
	source := filepath.Join(dir, "case.go")
	writeTestFile(t, source, []byte("package p\nvar value = factory()\n//go:noinline\nfunc factory() string { return \"value\" }\n"), 0600)
	t.Run("inactive-stock-parity", func(t *testing.T) {
		toolDir, err := exec.Command("go", "env", "GOTOOLDIR").Output()
		qt.Assert(t, qt.IsNil(err))
		object := filepath.Join(dir, "inactive.o")
		args := []string{"-p", "p", "-o", object, source}
		var stock []byte
		for _, tool := range []string{filepath.Join(strings.TrimSpace(string(toolDir)), "compile"), compiler} {
			if runtime.GOOS == "windows" && !strings.HasSuffix(tool, ".exe") {
				tool += ".exe"
			}
			cmd := exec.Command(tool, args...)
			for _, entry := range os.Environ() {
				if !strings.HasPrefix(entry, "GARBLE_LITERAL_INITS_FILE=") && !strings.HasPrefix(entry, "GARBLE_PKGPATH_MAP_FILE=") && !strings.HasPrefix(entry, "GARBLE_SYMBOL_MAP_FILE=") {
					cmd.Env = append(cmd.Env, entry)
				}
			}
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("inactive compilation: %v\n%s", err, output)
			}
			data, err := os.ReadFile(object)
			qt.Assert(t, qt.IsNil(err))
			if stock == nil {
				stock = data
			} else if !bytes.Equal(stock, data) {
				t.Fatal("inactive patched compiler differs from stock compiler")
			}
		}
	})
	certificates := map[string]string{"value": "factory"}
	for i := range 10000 {
		certificates[fmt.Sprintf("unused%06d", i)] = fmt.Sprintf("factory%06d", i)
	}
	data, err := json.Marshal(certificates)
	qt.Assert(t, qt.IsNil(err))
	if len(data) <= 131072 {
		t.Fatal("manifest does not exceed Linux single-string limit")
	}
	t.Logf("manifest bytes: %d", len(data))
	// Match objabi.RelocType.IsDirectCall, never an indirect or weak call.
	eagerFactoryCall := regexp.MustCompile(`(?m)\bt=(?:R_CALL(?:ARM|ARM64|LOONG64|MIPS|POWER)?|R_RISCV_(?:CALL|JAL|JAL_TRAMP)) p\.factory\+0$`)
	for _, tc := range []struct{ name, data, diagnostic string }{
		{"aggregate-array", `{"value":"factory"}`, ""},
		{"aggregate-struct", `{"value":"factory"}`, ""},
		{"aggregate-map", `{"value":"factory"}`, ""},
		{"aggregate-interface", `{"value":"factory"}`, "invalid certified literal initializer"},
		{"aggregate-slice", `{"value":"factory"}`, "invalid certified literal initializer"},
		{"large", string(data), ""},
		{"large-moved", string(data), ""},
		{"darwin-arm64-pic", string(data), ""},
		{"dynlink", string(data), ""},
		{"linkshared", string(data), ""},
		{"linkname-darwin-arm64", string(data), ""},
		{"linkname", string(data), ""},
		{"linkname-single", string(data), ""},
		{"linknamestd", string(data), ""},
		{"linknamestd-single", string(data), ""},
		{"invalid-linker-factory", `{"-X value":"missing"}`, "invalid -X literal factory"},
		{"mismatched-factory", `{"value":"otherFactory"}`, "invalid certified literal factory"},
		{"invalid-assignment", `{"value":"factory"}`, "invalid certified literal initializer"},
		{"malformed", "{bad json", "invalid literal init certificate"},
		{"unreadable", "", "cannot read literal init certificate"},
		{"malformed-noinit", "{bad json", "invalid literal init certificate"},
		{"unreadable-noinit", "", "cannot read literal init certificate"},
		{"malformed-shared", "{bad json", "invalid literal init certificate"},
		{"malformed-disabled", "{bad json", "invalid literal init certificate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, tc.name+".json")
			if !strings.HasPrefix(tc.name, "unreadable") {
				writeTestFile(t, path, []byte(tc.data), 0600)
			}
			text := "package p\nvar value = factory()\n//go:noinline\nfunc factory() string { return \"value\" }\n"
			if strings.HasPrefix(tc.name, "aggregate-") {
				result := map[string]string{"aggregate-map": "map[string]rune", "aggregate-array": "[2]string", "aggregate-struct": "struct{ Text string }", "aggregate-interface": "any", "aggregate-slice": "[]string"}[tc.name]
				body := result + "{}"
				if result == "any" {
					body = `"value"`
				}
				text = "package p\nvar value = factory()\n//go:noinline\nfunc factory() " + result + " { return " + body + " }\n"
			}
			linked := strings.HasPrefix(tc.name, "linkname")
			if linked {
				directive := "//go:linkname value sharedAliasReview"
				if tc.name == "linkname-single" {
					directive = "//go:linkname value"
				} else if tc.name == "linknamestd" {
					directive = "//go:linknamestd value sharedAliasReview"
				} else if tc.name == "linknamestd-single" {
					directive = "//go:linknamestd value"
				}
				text = "package p\nimport _ \"unsafe\"\n" + directive + "\nvar value = factory()\n//go:noinline\nfunc factory() string { return \"value\" }\n"
			}
			if tc.name == "invalid-linker-factory" {
				text = "package p\nvar value = folded()\nfunc folded() string { return \"old\" }\n"
			}
			if tc.name == "invalid-assignment" {
				text = "package p\nvar value = factory(1)\n//go:noinline\nfunc factory(n int) string { return \"value\" }\n"
			}
			if strings.HasSuffix(tc.name, "-noinit") {
				text = "package p\n"
			}
			writeTestFile(t, source, []byte(text), 0600)
			args := []string{"-S", "-p", "p", "-o", filepath.Join(dir, tc.name+".o")}
			if strings.HasSuffix(tc.name, "-shared") || tc.name == "darwin-arm64-pic" {
				args = append(args, "-shared")
			}
			if tc.name == "dynlink" || tc.name == "linkshared" {
				args = append(args, "-"+tc.name)
			}
			if strings.HasSuffix(tc.name, "-disabled") {
				args = append(args, "-d=wrapglobalmapctl=1")
			}
			cmd := exec.Command(compiler, append(args, source)...)
			for _, entry := range os.Environ() {
				if !strings.HasPrefix(entry, "GARBLE_LITERAL_INITS=") && !strings.HasPrefix(entry, "GARBLE_LITERAL_INITS_FILE=") && !strings.HasPrefix(entry, "GARBLE_PKGPATH_MAP_FILE=") && !strings.HasPrefix(entry, "GARBLE_SYMBOL_MAP_FILE=") && !strings.HasPrefix(entry, "GOOS=") && !strings.HasPrefix(entry, "GOARCH=") {
					cmd.Env = append(cmd.Env, entry)
				}
			}
			if strings.Contains(tc.name, "darwin-arm64") {
				cmd.Env = append(cmd.Env, "GOOS=darwin", "GOARCH=arm64")
			}
			cmd.Env = append(cmd.Env, "GARBLE_LITERAL_INITS_FILE="+path)
			output, err := cmd.CombinedOutput()
			if tc.diagnostic != "" {
				if err == nil || !strings.Contains(string(output), tc.diagnostic) {
					t.Fatalf("compiler did not fail closed: err=%v\n%s", err, output)
				}
			} else if linked || tc.name == "dynlink" || tc.name == "linkshared" {
				if err != nil || strings.Contains(string(output), "R_KEEP") || strings.Contains(string(output), "map.init.0") || !eagerFactoryCall.Match(output) {
					t.Fatalf("linknamed initializer was not kept eager: err=%v\n%s", err, output)
				}
			} else if err != nil || !strings.Contains(string(output), "R_KEEP") || !strings.Contains(string(output), "map.init.0") {
				t.Fatalf("file manifest did not certify initializer: err=%v\n%s", err, output)
			}
			if tc.name == "large-moved" {
				original, err := os.ReadFile(filepath.Join(dir, "large.o"))
				if err != nil {
					t.Fatal(err)
				}
				moved, err := os.ReadFile(filepath.Join(dir, "large-moved.o"))
				if err != nil {
					t.Fatal(err)
				}
				if string(original) != string(moved) {
					t.Fatal("compiler output depends on manifest path")
				}
			}
		})
	}
}
