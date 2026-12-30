// Copyright (c) 2026, The Garble Authors.
// See LICENSE for licensing information.

package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"os"
	"strings"
)

// Exported method identities are global: an interface can be declared in a
// package which neither the implementation nor its dependencies import. Do not
// include the signature: generic declarations and their instantiations must
// use the same spelling even when their parameter types differ.
func obfuscatedMethodName(name string) string {
	// Error implements Go's predeclared error interface. Other package-defined
	// method identities, including former FIPS/cgo exemptions, are obfuscated.
	if name == "Error" {
		return name
	}
	return hashWithBuildSalt("garble exported method", name)
}

func methodName(lpkg *listedPackage, name string) string {
	if !lpkg.toObfuscate() {
		return name
	}
	if token.IsExported(name) {
		return obfuscatedMethodName(name)
	}
	if lpkg.isMainLinknameTarget(name) {
		return name
	}
	// Unexported methods retain their declaring package's identity in Go.
	return hashWithPackage(lpkg, name)
}

// A dependency can reflect on a receiver supplied only by its importers. Build
// the compiler's retention-name map from evaluated string constants, not the
// concrete reflected types known while compiling that dependency.
func writeCompilerMethodNames(info *types.Info, genericNames map[string]bool) (string, error) {
	names := make(map[string]string)
	// These names are consumed by compiler semantics even when the package
	// contains no corresponding string constants.
	for _, name := range []string{"Method", "MethodByName", "Pointer", "UnsafeAddr"} {
		names[name] = obfuscatedMethodName(name)
	}
	for _, tv := range info.Types {
		if tv.Value == nil || tv.Value.Kind() != constant.String {
			continue
		}
		name := constant.StringVal(tv.Value)
		if token.IsIdentifier(name) && token.IsExported(name) {
			names[name] = obfuscatedMethodName(name)
		}
	}
	// Generic function bodies from imported packages are compiled here, but
	// their constants belong to the declaring package's type info.
	for name := range genericNames {
		if token.IsIdentifier(name) && token.IsExported(name) {
			names[name] = obfuscatedMethodName(name)
		}
	}
	file, err := os.CreateTemp(sharedTempDir, "method-names-")
	if err != nil {
		return "", err
	}
	if err := json.NewEncoder(file).Encode(names); err != nil {
		file.Close()
		os.Remove(file.Name())
		return "", err
	}
	if err := file.Close(); err != nil {
		os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}

// collectGenericMethodNameConstants records exported identifier string
// constants evaluated in generic function and method bodies. The declaring
// package evaluates them, but only an importing package instantiates and
// compiles the body, so the caller's own type info never sees the constants.
func collectGenericMethodNameConstants(files []*ast.File, info *types.Info) map[string]bool {
	names := make(map[string]bool)
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			obj, ok := info.Defs[fn.Name].(*types.Func)
			if !ok {
				continue
			}
			sig, ok := obj.Type().(*types.Signature)
			if !ok || sig.TypeParams().Len() == 0 && sig.RecvTypeParams().Len() == 0 {
				continue
			}
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				expr, ok := node.(ast.Expr)
				if !ok {
					return true
				}
				tv, ok := info.Types[expr]
				if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
					return true
				}
				name := constant.StringVal(tv.Value)
				if token.IsIdentifier(name) && token.IsExported(name) {
					names[name] = true
				}
				return true
			})
		}
	}
	return names
}

// The linker replaces original method IDs with their lexical ranks.
const reflectPkgOrderPrefix = "garble-pkg-order:"

// Reflection exposes original names in lexical order, while the ABI method
// tables must stay in hashed order for interface dispatch. Translate indexes
// at the public reflection boundary, never by mutating those shared tables.
func reflectMethodsPatch(path, base string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	source := string(data)
	replace := func(old, new string) error {
		if strings.Count(source, old) != 1 {
			return fmt.Errorf("cannot patch reflected methods in %s: %q", path, old)
		}
		source = strings.Replace(source, old, new, 1)
		return nil
	}
	var edits [][2]string
	switch base {
	case "type.go":
		edits = [][2]string{
			{"p := methods[i]\n	pname :=", "p := methods[_garbleMethodIndex(t, i)]\n	pname :="},
			{"p := &t.Methods[i]\n	pname :=", "p := &t.Methods[_garbleMethodIndex((*rtype)(unsafe.Pointer(t)), i)]\n	pname :="},
			{"return t.Method(i), true\n		}", "return t.Method(_garbleMethodMatchRank((*rtype)(unsafe.Pointer(t)), i)), true\n		}"},
		}
		start := strings.Index(source, "	// We are looking for the first index i where the string becomes >= s.")
		if start < 0 {
			return "", fmt.Errorf("cannot find MethodByName search in %s", path)
		}
		// cmd/cover prepends its counter statement to the line it instruments,
		// so the return cannot be anchored at the start of a line. Find the
		// statement and cut at the beginning of its line, which keeps the
		// counter of that block in the rewritten source.
		end := strings.Index(source[start:], "return Method{}, false")
		if end < 0 {
			return "", fmt.Errorf("cannot find MethodByName search in %s", path)
		}
		if lineStart := strings.LastIndexByte(source[:start+end], '\n'); lineStart >= start {
			end = lineStart - start
		}
		source = source[:start] + `	for i := range methods {
		if name == t.nameOff(methods[i].Name).Name() {
			return t.Method(_garbleMethodRank(t, i)), true
		}
	}
` + source[start+end:]
		source += reflectMethodIndexCode
	case "value.go":
		edits = [][2]string{{"fl |= flag(i)<<flagMethodShift | flagMethod", "fl |= flag(_garbleMethodIndex(toRType(v.typ()), i))<<flagMethodShift | flagMethod"}}
	}
	for _, edit := range edits {
		if err := replace(edit[0], edit[1]); err != nil {
			return "", err
		}
	}
	return source, nil
}

const reflectMethodIndexCode = `
//go:linkname _garbleReflectNames go:garbleReflectNames
var _garbleReflectNames string

const _garblePkgOrderPrefix = "garble-pkg-order:"

var _garbleReflectMetaOnce sync.Once
var _garbleReflectPkgOrder map[string]string

func _garbleMethodCount(t *rtype) int {
	if t.Kind() == Interface { return len((*interfaceType)(unsafe.Pointer(t)).Methods) }
	return len(t.exportedMethods())
}

func _garbleMethodName(t *rtype, i int) string {
	if t.Kind() == Interface { return t.nameOff((*interfaceType)(unsafe.Pointer(t)).Methods[i].Name).Name() }
	return t.nameOff(t.exportedMethods()[i].Name).Name()
}

func _garbleCutLine(s string) (string, string, bool) {
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' { return s[:i], s[i+1:], true }
	}
	return s, "", false
}

func _garbleInitReflectMeta() {
	_garbleReflectPkgOrder = make(map[string]string)
	rest := _garbleReflectNames
	for {
		key, r1, ok := _garbleCutLine(rest)
		if !ok { break }
		value, r2, ok := _garbleCutLine(r1)
		if !ok { break }
		rest = r2
		if len(key) > len(_garblePkgOrderPrefix) && key[:len(_garblePkgOrderPrefix)] == _garblePkgOrderPrefix {
			_garbleReflectPkgOrder[key[len(_garblePkgOrderPrefix):]] = value
		}
	}
}

func _garbleInterfaceMethodOrderKey(t *rtype, raw int) string {
	it := (*interfaceType)(unsafe.Pointer(t))
	n := t.nameOff(it.Methods[raw].Name)
	path := pkgPath(n)
	if path == "" { path = it.PkgPath.Name() }
	return _garbleReflectPkgOrder[path + ":" + n.Name()]
}

func _garbleMethodBefore(t *rtype, a, b int) bool {
	if t.Kind() == Interface && a != b {
		_garbleReflectMetaOnce.Do(_garbleInitReflectMeta)
		ka := _garbleInterfaceMethodOrderKey(t, a)
		kb := _garbleInterfaceMethodOrderKey(t, b)
		if ka != kb { return ka < kb }
	}
	return a < b
}

func _garbleMethodRank(t *rtype, raw int) int {
	name := _garbleMethodName(t, raw)
	rank := 0
	for i := 0; i < _garbleMethodCount(t); i++ {
		other := _garbleMethodName(t, i)
		if other < name || other == name && _garbleMethodBefore(t, i, raw) { rank++ }
	}
	return rank
}

func _garbleMethodMatchRank(t *rtype, raw int) int {
	name := _garbleMethodName(t, raw)
	best := raw
	for i := 0; i < _garbleMethodCount(t); i++ {
		if _garbleMethodName(t, i) == name && _garbleMethodBefore(t, i, best) {
			best = i
		}
	}
	return _garbleMethodRank(t, best)
}

func _garbleMethodIndex(t *rtype, index int) int {
	for i := 0; i < _garbleMethodCount(t); i++ {
		if _garbleMethodRank(t, i) == index { return i }
	}
	panic("reflect: Method index out of range")
}
`
