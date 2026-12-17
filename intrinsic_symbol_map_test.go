package main

import (
	"strings"
	"testing"
)

func TestSymbolMapDefersGoFunctionRenaming(t *testing.T) {
	oldCache := sharedCache
	defer func() { sharedCache = oldCache }()
	sharedCache = &sharedCacheType{ListedPackages: newListedPackages()}
	for _, tc := range []struct {
		path  string
		names []string
	}{
		{"math/bits", []string{"Len64", "ReverseBytes64", "Div32"}},
		{"internal/byteorder", []string{
			"LEUint16", "LEUint32", "LEUint64",
			"BEUint16", "BEUint32", "BEUint64",
			"LEPutUint16", "LEPutUint32", "LEPutUint64",
			"BEPutUint16", "BEPutUint32", "BEPutUint64",
			"LEAppendUint16", "LEAppendUint32", "LEAppendUint64",
			"BEAppendUint16", "BEAppendUint32", "BEAppendUint64",
		}},
		{"internal/runtime/math", []string{"Add64", "MulUintptr"}},
	} {
		pkg := &listedPackage{ImportPath: tc.path, Standard: true, CompiledGoFiles: []string{"source.go"}}
		pkg.GarbleActionID[0] = 83
		sharedCache.ListedPackages.set(pkg.ImportPath, pkg)
		prefix := pkg.obfuscatedImportPath()
		symbols := "," + buildSymbolMap() + ","
		for _, name := range tc.names {
			emitted := prefix + "." + obfuscatedPackageObjectName(pkg, name)
			want := "@" + prefix + "." + name + "=" + emitted
			if !strings.Contains(symbols, ","+want+",") {
				t.Errorf("%s.%s: missing emission mapping", tc.path, name)
			}
			if strings.Contains(symbols, ","+emitted+"="+tc.path+"."+name+",") {
				t.Errorf("%s.%s: unexpectedly uses a reverse symbol mapping", tc.path, name)
			}
		}
		if tc.path == "math/bits" && strings.Contains(symbols, ",@"+prefix+".divideError=") {
			t.Error("linkname alias incorrectly marked for renaming at emission")
		}
	}
}

// A SIMD intrinsic is registered per receiver type and method, and the
// compiler looks up the original spelling of each half, so the symbol map has
// to carry each declaration instead of the qualified combination.
func TestIntrinsicSymbolMapSplitsReceiverQualifiedNames(t *testing.T) {
	oldCache := sharedCache
	defer func() { sharedCache = oldCache }()
	pkg := &listedPackage{ImportPath: "simd/archsimd", Name: "archsimd", CompiledGoFiles: []string{"types_amd64.go"}}
	pkg.GarbleActionID[0] = 85
	sharedCache = &sharedCacheType{ListedPackages: newListedPackages(), BinaryContentID: []byte("test")}
	sharedCache.ListedPackages.set(pkg.ImportPath, pkg)
	mapText := buildSymbolMap()
	if strings.Contains(mapText, "=simd/archsimd.Uint8x16.Add") {
		t.Fatal("symbol map maps a receiver-qualified name instead of its declarations")
	}
	for _, want := range []struct {
		name   string
		method bool
	}{
		{name: "Uint8x16"},
		{name: "Add", method: true},
		{name: "v128"},
	} {
		obfuscated := obfuscatedPackageObjectName(pkg, want.name)
		if want.method {
			obfuscated = methodName(pkg, want.name)
		}
		entry := pkg.obfuscatedImportPath() + "." + obfuscated + "=" + pkg.ImportPath + "." + want.name
		if !strings.Contains(","+mapText+",", ","+entry+",") {
			t.Fatalf("missing SIMD symbol mapping %s", entry)
		}
	}
}

// The inliner's cheap-call rule for encoding/binary compares the callee's
// package path and a receiver-qualified method name, both of which Garble
// hashes. Every spelling the rule switches on has to resolve through the
// symbol map, or those calls silently cost 31 more units than plain Go.
func TestEncodingBinaryCostRuleSymbols(t *testing.T) {
	oldCache := sharedCache
	defer func() { sharedCache = oldCache }()
	pkg := &listedPackage{ImportPath: "encoding/binary", Name: "binary", Standard: true, CompiledGoFiles: []string{"binary.go"}}
	pkg.GarbleActionID[0] = 87
	sharedCache = &sharedCacheType{ListedPackages: newListedPackages(), BinaryContentID: []byte("test")}
	sharedCache.ListedPackages.set(pkg.ImportPath, pkg)
	mapText := "," + buildSymbolMap() + ","
	for _, want := range []struct {
		name   string
		method bool
	}{
		{name: "littleEndian"},
		{name: "bigEndian"},
		{name: "Uint16", method: true},
		{name: "Uint32", method: true},
		{name: "Uint64", method: true},
		{name: "PutUint16", method: true},
		{name: "PutUint32", method: true},
		{name: "PutUint64", method: true},
		{name: "AppendUint16", method: true},
		{name: "AppendUint32", method: true},
		{name: "AppendUint64", method: true},
	} {
		obfuscated := obfuscatedPackageObjectName(pkg, want.name)
		if want.method {
			obfuscated = methodName(pkg, want.name)
		}
		entry := pkg.obfuscatedImportPath() + "." + obfuscated + "=" + pkg.ImportPath + "." + want.name
		if !strings.Contains(mapText, ","+entry+",") {
			t.Errorf("missing encoding/binary cost-rule mapping %s", entry)
		}
	}
}

func TestIntrinsicAndBuiltinSymbolProducersAgree(t *testing.T) {
	oldCache := sharedCache
	defer func() { sharedCache = oldCache }()
	pkg := &listedPackage{ImportPath: "math/bits", Name: "bits", CompiledGoFiles: []string{"bits.go"}}
	pkg.GarbleActionID[0] = 84
	sharedCache = &sharedCacheType{ListedPackages: newListedPackages()}
	sharedCache.ListedPackages.set(pkg.ImportPath, pkg)
	oldBuiltin := builtinSymbols[pkg.ImportPath]
	defer func() {
		if oldBuiltin == nil {
			delete(builtinSymbols, pkg.ImportPath)
		} else {
			builtinSymbols[pkg.ImportPath] = oldBuiltin
		}
	}()
	builtinSymbols[pkg.ImportPath] = []string{"Len32"}
	mapping := pkg.obfuscatedImportPath() + "." + obfuscatedPackageObjectName(pkg, "Len32") + "=" + pkg.ImportPath + ".Len32"
	count := 0
	for _, entry := range strings.Split(buildSymbolMap(), ",") {
		if entry == mapping {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("intrinsic/builtin duplicate or conflicting mapping: %d for %q", count, mapping)
	}
}

func TestRuntimeSentinelUsesMappedDeclaration(t *testing.T) {
	if isToolchainNameDependency("runtime", "goexit") {
		t.Fatal("runtime sentinel declaration must be eligible for renaming")
	}
}

// The linker's blocked-linkname check translates the referenced symbol back
// to its original name, so the target declarations need ordinary reverse
// symbol-map entries even when no compiler pass consumes them itself.
func TestSymbolMapCarriesBlockedLinknameTargets(t *testing.T) {
	oldCache := sharedCache
	defer func() { sharedCache = oldCache }()
	sharedCache = &sharedCacheType{ListedPackages: newListedPackages(), BinaryContentID: []byte("test")}
	for i, path := range []string{"time", "internal/synctest", "runtime/secret"} {
		pkg := &listedPackage{ImportPath: path, Standard: true, CompiledGoFiles: []string{"source.go"}}
		pkg.GarbleActionID[0] = byte(90 + i)
		sharedCache.ListedPackages.set(path, pkg)
	}
	mapText := "," + buildSymbolMap() + ","
	for _, want := range []struct {
		path, name string
	}{
		{"time", "runtimeNow"},
		{"time", "runtimeNano"},
		{"internal/synctest", "Wait"},
		{"runtime/secret", "eraseSecrets"},
	} {
		pkg, _ := sharedCache.ListedPackages.get(want.path)
		entry := pkg.obfuscatedImportPath() + "." + obfuscatedPackageObjectName(pkg, want.name) + "=" + want.path + "." + want.name
		if !strings.Contains(mapText, ","+entry+",") {
			t.Errorf("missing blocked linkname symbol mapping %s", entry)
		}
	}
}

// The compiler's b.Loop keep-alive pass recovers the callee
// testing.(*B).Loop from the symbol map, which stores a receiver type and a
// method as separate declarations, so both halves need an entry.
func TestSymbolMapCarriesTestingBLoop(t *testing.T) {
	oldCache := sharedCache
	defer func() { sharedCache = oldCache }()
	pkg := &listedPackage{ImportPath: "testing", Name: "testing", Standard: true, CompiledGoFiles: []string{"testing.go"}}
	pkg.GarbleActionID[0] = 87
	sharedCache = &sharedCacheType{ListedPackages: newListedPackages(), BinaryContentID: []byte("test")}
	sharedCache.ListedPackages.set(pkg.ImportPath, pkg)
	mapText := "," + buildSymbolMap() + ","
	for _, want := range []struct {
		name   string
		method bool
	}{
		{name: "B"},
		{name: "Loop", method: true},
	} {
		obfuscated := obfuscatedPackageObjectName(pkg, want.name)
		if want.method {
			obfuscated = methodName(pkg, want.name)
		}
		entry := pkg.obfuscatedImportPath() + "." + obfuscated + "=testing." + want.name
		if !strings.Contains(mapText, ","+entry+",") {
			t.Fatalf("missing testing symbol mapping %s", entry)
		}
	}
}
