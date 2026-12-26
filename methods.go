// Copyright (c) 2026, The Garble Authors.
// See LICENSE for licensing information.

package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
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
func writeCompilerMethodNames(info *types.Info) (string, error) {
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

// Object.Id sorts unexported methods by their declaring package path and name,
// but obfuscated package paths are hash-salted. Reflection therefore carries an
// order-preserving encoding of the original path, keyed by the obfuscated path,
// plus the per-build byte mapping needed to encode method names the same way.
const (
	reflectPkgOrderPrefix = "garble-pkg-order:"
	reflectOrderTableKey  = "garble-pkg-order-table:"
)

func packageOrderSalt() []byte {
	salt := []byte("garble package order")
	if !flagSeed.present() {
		withGarble := addGarbleToHash(salt)
		salt = withGarble[:]
	}
	return salt
}

func packageOrderJitters(salt []byte) [256]uint32 {
	var jitters [256]uint32
	for i := range 256 {
		var buf [64]byte
		n := copy(buf[:], salt)
		n += copy(buf[n:], flagSeed.bytes)
		n += copy(buf[n:], "jitter ")
		buf[n] = byte(i)
		n++
		sum := sha256.Sum256(buf[:n])
		jitters[i] = uint32(binary.BigEndian.Uint16(sum[:2])) & 0xfff
	}
	return jitters
}

func packageOrderTable(jitters [256]uint32) string {
	var b strings.Builder
	b.Grow(256 * 3)
	for _, jitter := range jitters {
		fmt.Fprintf(&b, "%03x", jitter)
	}
	return b.String()
}

// packageOrderPathKey encodes path and the '.' that joins it to a method name.
func packageOrderPathKey(path string, jitters [256]uint32) string {
	var b strings.Builder
	b.Grow((len(path) + 1) * 6)
	for i := 0; i < len(path); i++ {
		fmt.Fprintf(&b, "%06x", (uint32(path[i])+1)*4096+jitters[path[i]])
	}
	fmt.Fprintf(&b, "%06x", (uint32('.')+1)*4096+jitters['.'])
	return b.String()
}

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
const _garbleOrderTableKey = "garble-pkg-order-table:"

var _garbleReflectMetaOnce sync.Once
var _garbleReflectPkgOrder map[string]string
var _garbleOrderJitters [256]uint32
var _garbleOrderTableOK bool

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

func _garbleHex3(s string) (uint32, bool) {
	if len(s) < 3 { return 0, false }
	var v uint32
	for i := 0; i < 3; i++ {
		c := s[i]
		var d uint32
		switch {
		case '0' <= c && c <= '9': d = uint32(c - '0')
		case 'a' <= c && c <= 'f': d = uint32(c-'a') + 10
		default: return 0, false
		}
		v = v<<4 | d
	}
	return v, true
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
		} else if key == _garbleOrderTableKey && len(value) == 256*3 {
			good := true
			for i := 0; i < 256; i++ {
				v, ok := _garbleHex3(value[i*3:])
				if !ok { good = false; break }
				_garbleOrderJitters[i] = v
			}
			_garbleOrderTableOK = good
		}
	}
}

func _garbleAppendOrderBlocks(out []byte, s string) []byte {
	const digits = "0123456789abcdef"
	for i := 0; i < len(s); i++ {
		v := (uint32(s[i])+1)*4096 + _garbleOrderJitters[s[i]]
		out = append(out,
			digits[(v>>20)&0xf], digits[(v>>16)&0xf], digits[(v>>12)&0xf],
			digits[(v>>8)&0xf], digits[(v>>4)&0xf], digits[v&0xf])
	}
	return out
}

func _garbleInterfaceMethodOrderKey(t *rtype, raw int) (string, bool) {
	_garbleReflectMetaOnce.Do(_garbleInitReflectMeta)
	if !_garbleOrderTableOK { return "", false }
	p := (*interfaceType)(unsafe.Pointer(t)).Methods[raw]
	n := t.nameOff(p.Name)
	name := n.Name()
	var out []byte
	if !n.IsExported() {
		prefix, ok := _garbleReflectPkgOrder[pkgPath(n)]
		if !ok { return "", false }
		out = append(out, prefix...)
	}
	out = _garbleAppendOrderBlocks(out, name)
	out = append(out, '0', '0', '0', '0', '0', '0')
	return string(out), true
}

func _garbleMethodBefore(t *rtype, a, b int) bool {
	if t.Kind() == Interface {
		ka, oka := _garbleInterfaceMethodOrderKey(t, a)
		kb, okb := _garbleInterfaceMethodOrderKey(t, b)
		if oka && okb {
			if ka != kb { return ka < kb }
			return a < b
		}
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
