package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"testing"
)

// Real consumers and typed constants are exercised by runtime_metadata.txtar.
// Keep synthetic literals here to cover names absent from a consumer's sources.
func TestRuntimeMetadataConsumerBoundaries(t *testing.T) {
	oldCache := sharedCache
	t.Cleanup(func() { sharedCache = oldCache })
	sharedCache = &sharedCacheType{ListedPackages: newListedPackages()}
	for _, path := range []string{"runtime", "reflect"} {
		sharedCache.ListedPackages.set(path, &listedPackage{ImportPath: path, CompiledGoFiles: []string{"file.go"}, GarbleActionID: [32]byte{87}})
	}
	for _, path := range []string{"runtime", "runtime/pprof", "testing", "example/user", "reflect"} {
		t.Run(path, func(t *testing.T) {
			file, err := parser.ParseFile(token.NewFileSet(), "file.go", `package p
var names = []string{"runtime.goexit", "runtime.gopanic", "reflect.makeFuncStub", "reflect.methodValueCall", "unrelated"}
func other() string { return "reflect.Value." }
const diagnostic = "reflect.Value."
`, 0)
			if err != nil {
				t.Fatal(err)
			}
			original := make(map[*ast.BasicLit]string)
			for node := range ast.Preorder(file) {
				if literal, ok := node.(*ast.BasicLit); ok {
					original[literal] = literal.Value
				}
			}
			transformRuntimeMetadataNames(&listedPackage{ImportPath: path}, file)
			for literal, before := range original {
				name, err := strconv.Unquote(before)
				if err != nil {
					t.Fatal(err)
				}
				shouldChange := (path == "runtime" || path == "runtime/pprof") && name != "unrelated" && name != "reflect.Value." || path == "testing" && name == "runtime.gopanic"
				if (before != literal.Value) != shouldChange {
					t.Errorf("metadata literal %s -> %s, shouldChange=%v", before, literal.Value, shouldChange)
				}
			}
		})
	}
}

func TestFramePrefixScope(t *testing.T) {
	for _, path := range []string{"example.org/pkg", "net/http"} {
		pkg := &listedPackage{ImportPath: path, Standard: path == "net/http", CompiledGoFiles: []string{"file.go"}, GarbleActionID: [32]byte{87}}
		file, err := parser.ParseFile(token.NewFileSet(), "file.go", fmt.Sprintf(`package p
const diagnostic = %q
func relevantCaller() string { return %q }
`, path+".", path+"."), 0)
		if err != nil {
			t.Fatal(err)
		}
		transformRuntimeMetadataNames(pkg, file)
		for _, decl := range file.Decls {
			want := strconv.Quote(path + ".")
			if _, ok := decl.(*ast.FuncDecl); ok && path == "net/http" {
				want = strconv.Quote(pkg.obfuscatedImportPath() + ".")
			}
			for node := range ast.Preorder(decl) {
				if str, ok := node.(*ast.BasicLit); ok && str.Value != want {
					t.Errorf("%s: got %s, want %s", path, str.Value, want)
				}
			}
		}
	}
}

func TestHTTP2RoundTripperRewrite(t *testing.T) {
	oldCache := sharedCache
	t.Cleanup(func() { sharedCache = oldCache })
	const src = `package p
import "reflect"
func knownRoundTripperImpl(rt any) bool {
	if reflect.TypeOf(rt).String() == "*http2.Transport" {
		return true
	}
	return false
}
func other() string { return "*http2.Transport" }
`
	for _, tc := range []struct {
		name  string
		paths []string
	}{
		{name: "none"},
		{name: "one", paths: []string{"example.com/a/http2"}},
		{name: "two", paths: []string{"example.com/a/http2", "example.com/b/http2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sharedCache = &sharedCacheType{ListedPackages: newListedPackages()}
			var wantNames []string
			for i, path := range tc.paths {
				pkg := &listedPackage{ImportPath: path, Name: "http2", CompiledGoFiles: []string{"file.go"}, GarbleActionID: [32]byte{byte(80 + i)}}
				sharedCache.ListedPackages.set(path, pkg)
				wantNames = append(wantNames, strconv.Quote("*"+pkg.obfuscatedPackageName()+".Transport"))
			}
			file, err := parser.ParseFile(token.NewFileSet(), "client.go", src, 0)
			if err != nil {
				t.Fatal(err)
			}
			lpkg := &listedPackage{ImportPath: "net/http", Standard: true, CompiledGoFiles: []string{"client.go"}, GarbleActionID: [32]byte{87}}
			transformRuntimeMetadataNames(lpkg, file)
			var check *ast.FuncDecl
			var other *ast.FuncDecl
			for _, decl := range file.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok {
					switch fn.Name.Name {
					case "knownRoundTripperImpl":
						check = fn
					case "other":
						other = fn
					}
				}
			}
			// The same literal text outside the standard library consumer is
			// ordinary data and must stay unchanged.
			for node := range ast.Preorder(other) {
				if lit, ok := node.(*ast.BasicLit); ok && lit.Value != `"*http2.Transport"` {
					t.Fatalf("other literal changed to %s", lit.Value)
				}
			}
			if len(tc.paths) == 0 {
				for node := range ast.Preorder(check) {
					if lit, ok := node.(*ast.BasicLit); ok && lit.Value != `"*http2.Transport"` {
						t.Fatalf("literal changed without an http2 package: %s", lit.Value)
					}
				}
				return
			}
			var matches []string
			calls := 0
			for node := range ast.Preorder(check) {
				switch node := node.(type) {
				case *ast.CallExpr:
					calls++
				case *ast.BasicLit:
					if node.Kind != token.STRING {
						continue
					}
					if node.Value == `"*http2.Transport"` {
						t.Errorf("plaintext literal remains in knownRoundTripperImpl")
					} else {
						matches = append(matches, node.Value)
					}
				}
			}
			if calls != 2 {
				t.Errorf("got %d reflect call expressions, want 2", calls)
			}
			slices.Sort(matches)
			slices.Sort(wantNames)
			if !slices.Equal(matches, wantNames) {
				t.Errorf("rewritten literals = %v, want %v", matches, wantNames)
			}
		})
	}
}

// A cached net/http can be reused by an unrelated main package. Its
// comparison must also work for packages absent when it was compiled.
func TestHTTP2CachedComparison(t *testing.T) {
	t.Skip("TODO: cached net/http must recognize later imports")
	oldCache := sharedCache
	t.Cleanup(func() { sharedCache = oldCache })
	sharedCache = &sharedCacheType{ListedPackages: newListedPackages(), BinaryContentID: []byte("test")}
	file, err := parser.ParseFile(token.NewFileSet(), "client.go", `package http
func knownRoundTripperImpl(s string) bool {
	if s == "*http2.Transport" { return true }
	return false
}
func other() string { return "*http2.Transport" }
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	transformRuntimeMetadataNames(&listedPackage{ImportPath: "net/http", Standard: true}, file)
	for i, path := range []string{"example.org/a", "example.org/b"} {
		pkg := &listedPackage{ImportPath: path, Name: "http2", CompiledGoFiles: []string{"transport.go"}, GarbleActionID: [32]byte{byte(i+1)}}
		sharedCache.ListedPackages.set(path, pkg)
		name := pkg.obfuscatedPackageName()
		if name == "http2" {
			t.Fatal("package name remains in plaintext")
		}
		for _, decl := range file.Decls {
			fn := decl.(*ast.FuncDecl)
			want := `"*http2.Transport"`
			if fn.Name.Name == "knownRoundTripperImpl" {
				want = strconv.Quote("*" + name + ".Transport")
			}
			for node := range ast.Preorder(fn.Body) {
				if lit, ok := node.(*ast.BasicLit); ok && lit.Value != want {
					t.Errorf("%s in %s: got %s, want %s", fn.Name, path, lit.Value, want)
				}
			}
		}
	}
}
