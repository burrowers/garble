// Copyright (c) 2020, The Garble Authors.
// See LICENSE for licensing information.

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"go/scanner"
	"go/token"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tinylib/msgp/msgp"

	ah "mvdan.cc/garble/internal/asthelper"
)

//go:generate go run scripts/gen_go_std_tables.go

// msgp generates the MessagePack marshalers in cache_shared_gen.go. -unexported
// is needed since our types are unexported; `msg:"-"` skips a field.
//go:generate go tool msgp -file=$GOFILE -o=cache_shared_gen.go -io=false -tests=false -unexported

// The shared file lives for one build and all readers run the same binary.
// Encode records positionally so each package can omit the field names.
//msgp:tuple sharedCacheType listedPackage listedModule packageError

// listedPackages is ignored as it has hand-written marshalers for its lazy index.
//msgp:ignore listedPackages

// symbolMapEntry is only used while building the serialized SymbolMap string.
//msgp:ignore symbolMapEntry

// sharedCacheType is shared as a read-only cache between the many garble toolexec
// sub-processes.
//
// Note that we fill this cache once from the root process in saveListedPackages,
// store it into a temporary file via msgp encoding, and then reuse that file
// in each of the garble toolexec sub-processes.
type sharedCacheType struct {
	Words             []string
	WordCount         int
	ForwardBuildFlags []string // build flags fed to the original "garble ..." command

	// UsesPlugins records the actual build graph, excluding packages listed only for linknames.
	UsesPlugins bool

	// These maps are derived once from the build graph for all patched tools.
	RuntimePkgPathMap string
	SymbolMap         string

	CacheDir string // absolute path to the GARBLE_CACHE directory being used

	// ListedPackages contains data obtained via 'go list -json -export -deps'.
	// This allows us to obtain the non-obfuscated export data of all dependencies,
	// useful for type checking of the packages as we obfuscate them.
	ListedPackages *listedPackages

	// We can't use garble's own module version, as it may not exist.
	// We can't use the stamped VCS information either,
	// as uncommitted changes simply show up as "dirty".
	//
	// The only unique way to identify garble's version without being published
	// or committed is to use its content ID from the build cache.
	BinaryContentID []byte

	// LinknameActionID covers naming dependencies absent from Go's import graph,
	// such as the packages whose runtime hooks are defined by outgoing linknames.
	LinknameActionID [sha256.Size]byte

	// Pin names that would otherwise depend on main's identity. A referrer
	// cannot import main, so that hash would go stale when only main changes.
	MainLinknameTargets []string

	// LinknameReferrers maps the target of each //go:linkname outside std
	// to the import paths of the packages which contain the directive.
	LinknameReferrers map[string][]string

	// GoCmd is [GoEnv.GOROOT]/bin/go, so that we run exactly the same version
	// of the Go tool that the original "go build" invocation did.
	GoCmd string

	// Filled directly from "go env".
	// Keep in sync with fetchGoEnv.
	GoEnv struct {
		GOOS   string // the GOOS build target
		GOARCH string // the GOARCH build target

		GOVERSION string
		GOROOT    string

		// GOFLAGS as cmd/go applies it, including a value set with "go env -w".
		GOFLAGS string
	}
}

func (c *sharedCacheType) strongLiteralInit() bool {
	if c.UsesPlugins {
		return true
	}
	switch flagValue(c.ForwardBuildFlags, "-buildmode") {
	case "c-archive", "c-shared", "shared", "plugin":
		return true
	}
	linkshared := false
	for _, flag := range c.ForwardBuildFlags {
		if flag == "-linkshared" {
			linkshared = true
		} else if value, ok := strings.CutPrefix(flag, "-linkshared="); ok {
			parsed, err := strconv.ParseBool(value)
			linkshared = err != nil || parsed
		}
	}
	return linkshared
}

var sharedCache *sharedCacheType

// listedPackages holds the listedPackage entries obtained via 'go list'.
//
// The root process fills entries eagerly. Each toolexec subprocess decodes
// only the packages it touches, plus any it adds via appendListedPackages.
type listedPackages struct {
	entries map[string]*listedPackage
	// The payloads alias the shared cache file buffer read by loadSharedCache.
	// Keep that buffer immutable for the lifetime of the index.
	index map[string][]byte
}

func newListedPackages() *listedPackages {
	return &listedPackages{entries: make(map[string]*listedPackage)}
}

// get returns the listed package for an import path, decoding it from the
// lazy blob on first access. The boolean reports whether the package is known,
// mirroring a map lookup.
func (l *listedPackages) get(path string) (*listedPackage, bool) {
	if pkg, ok := l.entries[path]; ok {
		return pkg, true
	}
	data, ok := l.index[path]
	if !ok {
		return nil, false
	}
	pkg := new(listedPackage)
	if _, err := pkg.UnmarshalMsg(data); err != nil {
		panic(fmt.Sprintf("cannot decode listed package %q: %v", path, err))
	}
	l.entries[path] = pkg
	return pkg, true
}

// has reports whether a package is known without decoding it.
func (l *listedPackages) has(path string) bool {
	if _, ok := l.entries[path]; ok {
		return true
	}
	_, ok := l.index[path]
	return ok
}

// set records a package, used while filling the cache via 'go list'.
func (l *listedPackages) set(path string, pkg *listedPackage) {
	l.entries[path] = pkg
}

// all decodes every package and returns the full map. It is only used by cold
// paths such as -debugdir and 'garble reverse', so forcing a full decode is fine.
func (l *listedPackages) all() map[string]*listedPackage {
	for path := range l.index {
		l.get(path)
	}
	return l.entries
}

// MarshalMsg writes a map of import paths to length-prefixed package
// payloads. Reuse one scratch buffer to determine each payload's length.
func (l *listedPackages) MarshalMsg(b []byte) ([]byte, error) {
	entries := l.all()
	b = msgp.AppendMapHeader(b, uint32(len(entries)))
	var payload []byte
	for path, pkg := range entries {
		var err error
		payload, err = pkg.MarshalMsg(payload[:0])
		if err != nil {
			return nil, err
		}
		b = msgp.AppendString(b, path)
		b = msgp.AppendBytes(b, payload)
	}
	return b, nil
}

// UnmarshalMsg indexes payloads without copying or decoding them.
func (l *listedPackages) UnmarshalMsg(b []byte) ([]byte, error) {
	count, b, err := msgp.ReadMapHeaderBytes(b)
	if err != nil {
		return b, err
	}
	// Each entry needs at least a key and a value header.
	if uint64(count) > uint64(len(b)/2) {
		return b, msgp.ErrShortBytes
	}
	index := make(map[string][]byte, count)
	for range count {
		var path string
		path, b, err = msgp.ReadStringBytes(b)
		if err != nil {
			return b, err
		}
		index[path], b, err = msgp.ReadBytesZC(b)
		if err != nil {
			return b, err
		}
	}
	l.entries = make(map[string]*listedPackage)
	l.index = index
	return b, nil
}

// Msgsize estimates the encoded size for msgp's preallocation.
func (l *listedPackages) Msgsize() int {
	size := msgp.MapHeaderSize
	for path, pkg := range l.all() {
		size += msgp.StringPrefixSize + len(path) + msgp.BytesPrefixSize + pkg.Msgsize()
	}
	return size
}

// sharedCacheFilename is the msgp-encoded cache file in the GARBLE_SHARED dir.
const sharedCacheFilename = "main-cache.bin"

// loadSharedCache the shared data passed from the entry garble process
func loadSharedCache() error {
	if sharedCache != nil {
		panic("shared cache loaded twice?")
	}
	startTime := time.Now()
	path := filepath.Join(sharedTempDir, sharedCacheFilename)
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf(`cannot open shared file: %v\ndid you run "go [command] -toolexec=garble" instead of "garble [command]"?`, err)
	}
	defer func() {
		log.Printf("shared cache loaded in %s from %s", debugSince(startTime), path)
	}()
	sharedCache = new(sharedCacheType)
	if _, err := sharedCache.UnmarshalMsg(data); err != nil {
		return fmt.Errorf("cannot decode shared file: %v", err)
	}
	return nil
}

// saveSharedCache writes the msgp-encoded cache global into sharedTempDir,
// the temporary directory shared between garble processes.
func saveSharedCache() error {
	if sharedCache == nil {
		panic("saving a missing cache?")
	}
	data, err := sharedCache.MarshalMsg(nil)
	if err != nil {
		return err
	}
	return writeFileExclusive(filepath.Join(sharedTempDir, sharedCacheFilename), data)
}

func createExclusive(name string) (*os.File, error) {
	return os.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o666)
}

func writeFileExclusive(name string, data []byte) error {
	f, err := createExclusive(name)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err2 := f.Close(); err == nil {
		err = err2
	}
	return err
}

// listedPackage contains the 'go list -json -export' fields obtained by the
// root process, shared with all garble sub-processes via a file.
type listedPackage struct {
	Name       string
	ImportPath string
	ForTest    string
	Export     string
	BuildID    string
	ImportMap  map[string]string
	Standard   bool

	// Module is nil for standard library packages, and its version is empty
	// for the main module. Both decide how the go command trims a compiled
	// file name, which 'garble reverse' has to reproduce.
	Module *listedModule

	Dir             string
	CompiledGoFiles []string // all .go files to build
	SFiles          []string // all .s (asm) files to build
	Imports         []string

	Error *packageError // to report package loading errors to the user

	// The fields below are not part of 'go list', but are still reused
	// between garble processes. Use "Garble" as a prefix to ensure no
	// collisions with the JSON fields from 'go list'.

	// allDeps is like the Deps field given by 'go list', but in the form of a map
	// for the sake of fast lookups. It's also unnecessary to consume or store Deps
	// as returned by 'go list', as it can be reconstructed from Imports.
	// Not serialized: rebuilt lazily by hasDep.
	allDeps map[string]struct{} `msg:"-"`

	// GarbleActionID is a hash combining the Action ID from BuildID,
	// with Garble's own inputs as per addGarbleToHash.
	// It is set even when toObfuscate is false, as it is also used for random
	// seeds and build cache paths, and not just to obfuscate names.
	GarbleActionID [sha256.Size]byte `json:"-"`
}

// listedModule holds the 'go list' module fields which decide how the go
// command trims the compiled file names of a package's module, and the module's
// Go version, which decides the language version of its files.
type listedModule struct {
	Path      string
	Version   string
	GoVersion string
}

// baseImportPath returns the package's import path without the " [pkg.test]"
// suffix which the go command adds to a package rebuilt for a test binary.
// That suffix names the test, not the package, so every decision about the
// package itself uses the base path.
func (p *listedPackage) baseImportPath() string {
	path, _, _ := strings.Cut(p.ImportPath, " [")
	return path
}

// languageVersion returns the language version for the package as
// [types.Config.GoVersion]. The go command compiles a package with the go
// directive of its module, while packages outside a module (the standard
// library) use the toolchain's own version, which an empty GoVersion selects.
// go/types records the effective version of every file from this and from
// file-level //go:build go1.N lines, and go/ssa rebuilds loops according to it.
func (p *listedPackage) languageVersion() string {
	if m := p.Module; m != nil && m.GoVersion != "" {
		return "go" + m.GoVersion
	}
	return ""
}

// trimpathDir returns the directory which the go command's -trimpath rewriting
// gives the compiled files of the package, or an empty string when it is the
// import path itself. Command line compiler diagnostics and runtime tracebacks
// carry the trimmed name, so reversing a position means reproducing it: see
// [Action.trimpath] in cmd/go, which replaces the module directory with the
// module path and version and appends the rest of the import path.
func (p *listedPackage) trimpathDir() string {
	m := p.Module
	if m == nil || m.Version == "" {
		return ""
	}
	return m.Path + "@" + m.Version + strings.TrimPrefix(p.baseImportPath(), m.Path)
}

// namingPackage returns the package whose identity names p's symbols and
// import path. A package rebuilt for a test binary is the same package
// compiled with extra test files: the go command passes the plain import path
// to the compiler, the linker keys the object by it, and a package which is
// compiled only once - such as runtime - writes its //go:linkname targets
// against the plain package. Naming the variant after its plain package keeps
// those references resolvable, and it keeps a once-compiled package's
// transformed source identical between a test build and a plain build.
func (p *listedPackage) namingPackage() *listedPackage {
	base := p.baseImportPath()
	if base == p.ImportPath {
		return p
	}
	if sharedCache == nil || sharedCache.ListedPackages == nil {
		return p
	}
	if plain, ok := sharedCache.ListedPackages.get(base); ok && plain.ImportPath == base {
		return plain
	}
	return p
}

// toObfuscate excludes empty packages, such as OS-specific packages with no matching files.
func (p *listedPackage) toObfuscate() bool {
	if len(p.CompiledGoFiles) == 0 {
		return false
	}
	// The compiler's midway pass recognizes the portable SIMD API by the
	// literal package paths "simd" and "simd/internal/bridge" and rewrites its
	// declarations by name, including generating references to the bridge
	// package and to types such as Int32s. Obfuscating those packages would
	// hide every name the pass matches and emits. The archsimd intrinsics and
	// tag types stay obfuscated and are translated through the symbol map.
	//
	// Both packages only exist under GOEXPERIMENT=simd, and user modules do
	// not get the standard-package exemption.
	if p.Standard {
		switch p.baseImportPath() {
		case "simd", "simd/internal/bridge":
			return false
		}
	}
	return true
}

func (p *listedPackage) isMainLinknameTarget(name string) bool {
	return p.Name == "main" && p.ForTest == "" && slices.Contains(sharedCache.MainLinknameTargets, name)
}

// isLinknameMethodName reports whether name is a receiver-qualified method
// name such as "T.M" or "(*T).M" whose receiver and method are identifiers.
func isLinknameMethodName(name string) bool {
	if rest, ok := strings.CutPrefix(name, "(*"); ok {
		recv, method, ok := strings.Cut(rest, ").")
		return ok && token.IsIdentifier(recv) && token.IsIdentifier(method)
	}
	recv, method, ok := strings.Cut(name, ".")
	return ok && token.IsIdentifier(recv) && token.IsIdentifier(method)
}

// linknamedByDep reports whether a dependency of p linknames p's package-level
// name or one of its methods. That dependency compiles without knowing p's
// identity, so p has to emit the symbol under its original name. This is safe
// to cache, as p's build ID covers its dependencies.
func (p *listedPackage) linknamedByDep(name string) bool {
	referrers := sharedCache.LinknameReferrers[p.baseImportPath()+"."+name]
	if len(referrers) == 0 || !token.IsIdentifier(name) && !isLinknameMethodName(name) {
		return false
	}
	// Main's symbols do not use its import path; see MainLinknameTargets.
	// Assembly would keep referring to the obfuscated symbol.
	if p.Name == "main" && p.ForTest == "" || len(p.SFiles) > 0 {
		return false
	}
	return slices.ContainsFunc(referrers, p.hasDep)
}

func (p *listedPackage) hasDep(path string) bool {
	if p.allDeps == nil {
		p.allDeps = make(map[string]struct{}, len(p.Imports)*2)
		p.addImportsFrom(p)
	}
	_, ok := p.allDeps[path]
	return ok
}

func (p *listedPackage) addImportsFrom(from *listedPackage) {
	for _, path := range from.Imports {
		if path == "C" {
			// `go list -json` shows "C" in Imports but not Deps.
			// See https://go.dev/issue/60453.
			continue
		}
		if path2 := from.ImportMap[path]; path2 != "" {
			path = path2
		}
		if _, ok := p.allDeps[path]; ok {
			continue // already added
		}
		p.allDeps[path] = struct{}{}
		dep, _ := sharedCache.ListedPackages.get(path)
		p.addImportsFrom(dep)
	}
}

type packageError struct {
	Pos string
	Err string
}

// obfuscatedPackageName returns a package's obfuscated package name,
// which may be unchanged in some cases where we cannot obfuscate it.
// Note that package main is unchanged as it is treated in a special way by the toolchain.
// The package name must stay in sync with the import path - if the import path is not
// obfuscated (e.g., for compiler intrinsics), the name must also be preserved.
func (p *listedPackage) obfuscatedPackageName() string {
	if p.Name == "main" || !p.toObfuscate() {
		return p.Name
	}
	// An unchanged import path also keeps its original package name.
	if p.obfuscatedImportPath() == p.ImportPath {
		return p.Name
	}
	if p.Name == "http2" {
		return http2PackageName()
	}
	// The package name itself is obfuscated like any other name.
	return hashWithPackage(p, p.Name)
}

// net/http identifies *http2.Transport by the package name alone. It can
// be compiled before any http2 package is known, so the two sides must
// agree independently of which packages happen to be in this build.
// Import paths and declarations still use each package's own identity.
func http2PackageName() string {
	return hashWithBuildSalt("garble http2 package", "http2")
}

// obfuscatedSourceDir returns an obfuscated directory name which can be used
// to write obfuscated source files to. This directory name should be unique per package,
// even when building many main packages at once, such as in `go test ./...`.
func (p *listedPackage) obfuscatedSourceDir() string {
	// Keep the listing identity here: a plain package and its test variant may
	// be compiled in the same invocation, and each needs its own directory.
	return hashWithListingIdentity(p, p.ImportPath)
}

func (p *listedPackage) isPluginMain() bool {
	return p.Name == "main" && p.ForTest == "" && pluginBuildMode()
}

// pluginBuildMode reports whether this garble invocation builds a plugin. Every
// package it compiles needs the same answer, because a plugin's types are
// reflected by a host built in a different invocation.
func pluginBuildMode() bool {
	return flagValue(effectiveBuildFlags(sharedCache.GoEnv.GOFLAGS, sharedCache.ForwardBuildFlags), "-buildmode") == "plugin"
}

// obfuscatedImportPath returns a package's obfuscated import path,
// which may be unchanged in some cases where we cannot obfuscate it.
// Note that package main always has the unchanged import path "main" as part of a build,
// but not if it's a main package as part of a test, which can be imported.
func (p *listedPackage) obfuscatedImportPath() string {
	// A package rebuilt for a test binary has an ImportPath such as
	// "crypto/internal/fips140 [strings.test]". The go command passes the
	// package's real path to the compiler and resolves the variant through the
	// import config, and a Go import cannot carry the variant suffix, so every
	// path we keep has to be the real one.
	path := p.baseImportPath()
	if p.Name == "main" && p.ForTest == "" {
		return "main"
	}
	if !p.toObfuscate() {
		return path
	}
	// The patched tools translate runtime and other special package paths
	// through GARBLE_PKGPATH_MAP before applying their semantic checks.

	newPath := hashWithPackage(p, path)
	log.Printf("import path %q hashed with %x to %q", p.ImportPath, p.GarbleActionID, newPath)
	return newPath
}

var runtimePkgPathSet = func() map[string]struct{} {
	set := make(map[string]struct{}, len(runtimePkgPaths))
	for _, pkgPath := range runtimePkgPaths {
		set[pkgPath] = struct{}{}
	}
	return set
}()

func isRuntimePkgPath(path string) bool {
	_, ok := runtimePkgPathSet[path]
	return ok
}

// linkerLoadedPkgPaths are packages that cmd/link opens by a literal import
// path instead of following a package's Imports: it adds runtime/cgo for external
// linking and the instrumentation runtime for -race, -msan and -asan.
// Obscuring their paths only works while the obfuscated path is mapped back to
// the original, otherwise loadinternal silently finds no matching package.
var linkerLoadedPkgPaths = [...]string{
	"plugin", // cmd/link checks LibraryByPkg to enable plugin support
	"runtime/cgo",
	"runtime/race",
	"runtime/msan",
	"runtime/asan",
}

// specialPkgPaths supplements runtimePkgPaths with compiler and assembler
// identities: reflection metadata, embed directives, host layout, and ABI access.
var specialPkgPaths = [...]string{
	"reflect",
	"embed",
	"structs",
	"syscall",
	"internal/runtime/startlinetest",
	// The b.Loop keep-alive pass recognizes the testing package by its import
	// path, so the path has to be translated back for obfuscated builds.
	"testing",
}

// buildRuntimePkgPathMap builds a mapping of obfuscated->original paths for
// every package whose path the toolchain resolves in a special-package table:
// runtime packages for write barriers and related checks, packages without race
// or sanitizer instrumentation, and packages whose assembly may use ABI
// selectors. Linker-loaded packages and additional semantic identities such as
// embed, host layout, runtime linkname targets and blocked-linkname referrers
// are included too.
// This is passed to the patched compiler, assembler and linker so they keep
// applying those properties to obfuscated paths; a missing entry silently drops
// the property, such as race instrumentation leaking into sync internals.
// Format: "obfuscated1=original1,obfuscated2=original2,..."
func buildRuntimePkgPathMap() string {
	pkgPaths := slices.Concat(objabiSpecialPkgPaths, linkerLoadedPkgPaths[:], specialPkgPaths[:],
		blockedLinknameReferrers, slices.Sorted(maps.Keys(runtimeAndLinknamed)), slices.Sorted(maps.Keys(compilerNamedFunctions)))
	var mappings []string
	seen := make(map[string]bool, len(pkgPaths))
	for _, pkgPath := range pkgPaths {
		if seen[pkgPath] {
			continue
		}
		seen[pkgPath] = true
		lpkg, _ := sharedCache.ListedPackages.get(pkgPath)
		if lpkg == nil {
			continue // Package not in current build
		}
		obfuscatedPath := lpkg.obfuscatedImportPath()
		if obfuscatedPath != pkgPath {
			mappings = append(mappings, obfuscatedPath+"="+pkgPath)
		}
	}
	// The compiler and assembler must classify renamed FIPS packages before
	// generating code, so the no-relocation rules and integrity scope survive.
	for _, pkg := range sharedCache.ListedPackages.all() {
		path := pkg.baseImportPath()
		if path == "crypto/internal/fips140" || strings.HasPrefix(path, "crypto/internal/fips140/") {
			if obfuscated := pkg.obfuscatedImportPath(); obfuscated != path {
				mappings = append(mappings, obfuscated+"="+path)
			}
		}
	}
	slices.Sort(mappings)
	return strings.Join(slices.Compact(mappings), ",")
}

// symbolMapEntry is one declaration which the patched compiler translates on
// its own.
type symbolMapEntry struct {
	name   string
	method bool
}

// symbolMapEntries expands a compiler intrinsic name into the declarations the
// patched compiler resolves separately. A receiver-qualified intrinsic such as
// "Uint8x16.Add" names a receiver type and a method, and findIntrinsic looks up
// the original spelling of each half rather than of the whole name.
func symbolMapEntries(symbol string) []symbolMapEntry {
	if recv, method, qualified := strings.Cut(symbol, "."); qualified {
		return []symbolMapEntry{{name: recv}, {name: method, method: true}}
	}
	return []symbolMapEntry{{name: symbol}}
}

// buildSymbolMap maps emitted names back to original names for toolchain
// consumers. Functions renamed at emission instead get an emission-only entry
// keyed by their compiler spelling (marked with @).
func buildSymbolMap() string {
	// Intrinsics and builtin symbols can overlap. Use one naming rule and
	// one entry per original symbol so neither producer can disagree.
	pkgSymbols := make(map[string][]string)
	for pkgPath, symbols := range compilerIntrinsics {
		pkgSymbols[pkgPath] = slices.Collect(maps.Keys(symbols))
	}
	for pkgPath, names := range compilerNamedFunctions {
		pkgSymbols[pkgPath] = slices.AppendSeq(pkgSymbols[pkgPath], maps.Keys(names))
	}
	for _, registry := range []map[string][]string{mappedToolchainSymbols, builtinSymbols, blockedLinknameSymbols} {
		for pkgPath, symbols := range registry {
			pkgSymbols[pkgPath] = append(pkgSymbols[pkgPath], symbols...)
		}
	}
	var mappings []string
	for pkgPath, symbols := range pkgSymbols {
		lpkg, _ := sharedCache.ListedPackages.get(pkgPath)
		if lpkg == nil || !lpkg.toObfuscate() {
			continue
		}
		obfuscatedPath := lpkg.obfuscatedImportPath()
		for _, symbol := range symbols {
			for _, entry := range symbolMapEntries(symbol) {
				// Methods hash with the global method salt rather than with the
				// declaring package's identity.
				obfuscatedSymbol := obfuscatedPackageObjectName(lpkg, entry.name)
				if entry.method {
					obfuscatedSymbol = methodName(lpkg, entry.name)
				}
				emitted := obfuscatedPath + "." + obfuscatedSymbol
				if !entry.method && renameFunctionAtEmission(lpkg, entry.name) {
					mappings = append(mappings, "@"+obfuscatedPath+"."+entry.name+"="+emitted)
				} else if obfuscatedPath != pkgPath || obfuscatedSymbol != entry.name {
					mappings = append(mappings, emitted+"="+pkgPath+"."+entry.name)
				}
			}
		}
	}
	if pkg := fips140Package(); pkg != nil {
		for _, name := range []string{"fatal", "getIndicator", "setIndicator"} {
			mappings = append(mappings, pkg.obfuscatedImportPath()+"."+hashWithPackage(pkg, name)+"=crypto/internal/fips140."+name)
		}
	}
	slices.Sort(mappings)
	return strings.Join(slices.Compact(mappings), ",")
}

// garbleBuildFlags are always passed to top-level build commands such as
// "go build", "go list", or "go test".
var garbleBuildFlags = []string{"-trimpath", "-buildvcs=false"}

// linknamedToList returns the runtimeAndLinknamed packages to list on the
// current GOOS, sorted for determinism. They are reached via runtime linkname
// rather than imports, so they don't show up in the dependency graph.
func linknamedToList() []string {
	linknamed := slices.Sorted(maps.Keys(runtimeAndLinknamed))
	linknamed = slices.DeleteFunc(linknamed, func(path string) bool {
		switch {
		case sharedCache.GoEnv.GOOS != "js" && path == "syscall/js":
			// GOOS-specific package.
			return true
		case sharedCache.GoEnv.GOOS != "darwin" && sharedCache.GoEnv.GOOS != "ios" && path == "crypto/x509/internal/macos":
			// GOOS-specific package.
			return true
		}
		return false
	})
	return linknamed
}

// isSynthesizedTestMain reports whether lpkg is the test main package which
// go list generates for a test binary, rather than a package on disk.
func isSynthesizedTestMain(lpkg listedPackage) bool {
	return lpkg.Name == "main" && lpkg.ForTest == "" && strings.HasSuffix(lpkg.ImportPath, ".test")
}

// listedPackageErrors formats the errors of the listed packages which this
// command will build, and drops those of a package form the go command only
// listed to obtain export data.
func listedPackageErrors(pkgs []listedPackage, imported, cleanVariants map[string]struct{}) string {
	var b strings.Builder
	for _, pkg := range pkgs {
		if unbuiltPlainForm(pkg, imported, cleanVariants) {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		if pkg.Error.Pos != "" {
			b.WriteString(pkg.Error.Pos)
			b.WriteString(": ")
		}
		// Error messages sometimes include a trailing newline.
		b.WriteString(strings.TrimRight(pkg.Error.Err, "\n"))
	}
	return b.String()
}

// unbuiltPlainForm reports whether pkg's listing error belongs to a package
// form which this command never builds. A -test listing compiles each tested
// package's plain form only because -export asks for its export data, while
// the test binary imports the variant instead: a plain form which fails to
// build, for example because its assembly needs a go_asm.h constant of a type
// only the test files declare, leaves the test build intact, which is why
// `go test` succeeds without ever compiling that form. Tolerate the error when
// its test variant listed cleanly and nothing else in the listing imports the
// plain form, which would make it a dependency of a package that is built.
func unbuiltPlainForm(pkg listedPackage, imported, cleanVariants map[string]struct{}) bool {
	if pkg.ForTest != "" {
		return false
	}
	if _, ok := cleanVariants[pkg.ImportPath]; !ok {
		return false
	}
	_, isImported := imported[pkg.ImportPath]
	return !isImported
}

// speculativeLoadFailure reports whether pkg's listing error comes from a
// speculative listing of a package which nothing in that listing imports.
func speculativeLoadFailure(pkg listedPackage, requested []string, imported map[string]struct{}) bool {
	if !slices.Contains(requested, pkg.ImportPath) {
		return false
	}
	_, isImported := imported[pkg.ImportPath]
	return !isImported
}

// linknameActionID hashes original Go action IDs, before Garble adds its own
// inputs. A runtime object can name foreign packages without importing them;
// their compile flags must invalidate that object even when Go reuses runtime's
// ordinary action ID. Restrict this to the registry so application edits do not
// invalidate unrelated standard-library objects.
func linknameActionID() [sha256.Size]byte {
	h := sha256.New()
	for _, path := range slices.Sorted(maps.Keys(runtimeAndLinknamed)) {
		pkg, _ := sharedCache.ListedPackages.get(path)
		if path == "crypto/internal/fips140" {
			pkg = fips140Package()
		}
		if strings.HasSuffix(path, "_test") {
			pkg = listedTestVariant(path)
			if pkg != nil {
				// Presence changes runtime's linkname output even if namingPackage
				// selects an empty plain-path placeholder. The variant's own action
				// ID does not name symbols; hash only its presence before canonicalizing.
				fmt.Fprintf(h, "external-test=%q\n", path)
			}
		}
		if pkg == nil {
			continue
		}
		pkg = pkg.namingPackage()
		if pkg.BuildID == "" {
			continue // unavailable or build-constrained package
		}
		fmt.Fprintf(h, "%q ", pkg.ImportPath)
		h.Write(decodeBuildIDHash(splitActionID(pkg.BuildID)))
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return sum
}

// readSourceFile reads a listed source file as the build sees it. cmd/go names
// the replaced path in `go list` but hands the compiler the overlay's
// replacement, so a scan of listed sources has to apply the same mapping, or it
// may pick up directives absent from the compilation.
func readSourceFile(overlay map[string]string, path string) ([]byte, error) {
	if replacement, ok := overlay[path]; ok {
		if replacement == "" {
			return nil, os.ErrNotExist // the overlay deletes the file
		}
		path = replacement
	}
	return os.ReadFile(path)
}

// sourceOverlay returns the -overlay replacements the build applies, keyed by
// the replaced path. The go command reads the same file and reports a missing
// or malformed overlay itself, so a read failure here means this process cannot
// use the mapping and has to fall back to the files on disk.
var sourceOverlay = sync.OnceValue(func() map[string]string {
	flags := effectiveBuildFlags(sharedCache.GoEnv.GOFLAGS, sharedCache.ForwardBuildFlags)
	path := flagValue(flags, "-overlay")
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var file struct {
		Replace map[string]string
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil
	}
	overlay := make(map[string]string, len(file.Replace))
	for from, to := range file.Replace {
		// Overlay paths are relative to the directory the build runs in.
		from, err := filepath.Abs(from)
		if err != nil {
			return nil
		}
		if to != "" {
			if to, err = filepath.Abs(to); err != nil {
				return nil
			}
		}
		overlay[from] = to
	}
	return overlay
})

// scanLinknameTargets scans before compilation: with multiple mains, a referrer
// need not compile before the main whose names it pins.
func scanLinknameTargets() (mainTargets []string, referrers map[string][]string, _ error) {
	targets := make(map[string]bool)
	referrers = make(map[string][]string)
	overlay := sourceOverlay()
	for _, lpkg := range sharedCache.ListedPackages.all() {
		for _, path := range lpkg.CompiledGoFiles {
			if !filepath.IsAbs(path) {
				path = filepath.Join(lpkg.Dir, path)
			}
			src, err := readSourceFile(overlay, path)
			if errors.Is(err, os.ErrNotExist) {
				continue // generated file no longer retained by go list
			}
			if err != nil {
				return nil, nil, err
			}
			for _, target := range linknameTargets(src) {
				if name, ok := strings.CutPrefix(target, "main."); ok {
					collectMainLinknameTarget(name, targets)
				} else if !lpkg.Standard {
					referrers[target] = append(referrers[target], lpkg.ImportPath)
				}
			}
		}
	}
	return slices.Sorted(maps.Keys(targets)), referrers, nil
}

// linknameTargets returns the target of every two-argument //go:linkname in src.
func linknameTargets(src []byte) []string {
	if !bytes.Contains(src, []byte("//go:linkname")) {
		return nil
	}
	var targets []string
	// Scan comments rather than lines so raw strings and block comments cannot
	// accidentally disable obfuscation. The compiler diagnoses invalid source.
	var scan scanner.Scanner
	scan.Init(token.NewFileSet().AddFile("", -1, len(src)), src, nil, scanner.ScanComments)
	for {
		_, tok, text := scan.Scan()
		if tok == token.EOF {
			return targets
		}
		if tok != token.COMMENT {
			continue
		}
		if fields := ah.LinknameFields(text); len(fields) == 3 {
			targets = append(targets, fields[2])
		}
	}
}

func collectMainLinknameTarget(name string, targets map[string]bool) {
	if receiver, method, ok := strings.Cut(name, "."); ok {
		targets[strings.Trim(receiver, "(*)")] = true
		if token.IsExported(method) {
			return // the shared exported method hash does not depend on main
		}
		name = method
	}
	targets[name] = true
}

// appendListedPackages gets information about the current package
// and all of its dependencies. A speculative listing asks only for packages
// which no build target reaches, such as the runtime-linknamed ones absent from
// the build graph; its packages are listed for their build IDs alone.
func appendListedPackages(packages []string, mainBuild, speculative bool) error {
	startTime := time.Now()
	args := []string{
		"list",
		// Similar flags to what go/packages uses.
		"-json", "-export", "-compiled", "-e",
	}
	// Both the build targets and the extra linknamed packages need their
	// transitive dependencies. The latter can reach standard packages absent
	// from the build graph, which compile subprocesses cannot list themselves.
	args = append(args, "-deps")
	args = append(args, garbleBuildFlags...)
	args = append(args, sharedCache.ForwardBuildFlags...)

	if !mainBuild {
		// If the top-level build included the -mod or -modfile flags,
		// they should be used when loading the top-level packages.
		// However, when loading standard library packages,
		// using those flags would likely result in an error,
		// as the standard library uses its own Go module and vendoring.
		args = slices.DeleteFunc(args, func(arg string) bool {
			return strings.HasPrefix(arg, "-mod=") || strings.HasPrefix(arg, "-modfile=")
		})
	}

	// List the build targets alone. Mixing extra standard packages into this
	// invocation makes go list report PGO dependencies as "path [main]" variants,
	// even though TOOLEXEC_IMPORTPATH uses the unadorned path. The variants can
	// also shadow the build IDs of the actual packages being compiled.

	args = append(args, packages...)
	cmd := exec.Command(sharedCache.GoCmd, args...)

	defer func() {
		log.Printf("original build info obtained in %s via: go %s", debugSince(startTime), strings.Join(args, " "))
	}()

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("go list error: %v", err)
	}

	dec := json.NewDecoder(stdout)
	// A listed package's error is fatal, except where the go command will not
	// build that form of the package for this command. Collect the errors and
	// decide once the whole listing is known, as the evidence for that rests
	// on entries which may come before or after the erroring one.
	var pkgErrors []listedPackage
	imported := make(map[string]struct{})
	cleanVariants := make(map[string]struct{})
	for dec.More() {
		var pkg listedPackage
		if err := dec.Decode(&pkg); err != nil {
			return err
		}

		// Record the paths which the listing actually links against: a test
		// variant's imports are mapped to the variant of a package under test,
		// so the plain form of such a package is imported by nothing.
		for _, path := range pkg.Imports {
			if mapped := pkg.ImportMap[path]; mapped != "" {
				path = mapped
			}
			imported[path] = struct{}{}
		}
		if pkg.ForTest != "" && pkg.Error == nil {
			cleanVariants[pkg.ForTest] = struct{}{}
		}

		if perr := pkg.Error; perr != nil {
			// Separately listed linknamed packages may fail benignly, like sync_test
			// being "not in std"; ignore those, but still report errors for the
			// user's own packages.
			lenient := !mainBuild || runtimeAndLinknamed[pkg.ImportPath]
			if lenient && strings.Contains(perr.Err, "build constraints exclude all Go files") {
				// Some packages in runtimeAndLinknamed need a build tag to be importable,
				// like crypto/internal/boring/fipstls with boringcrypto,
				// so any pkg.Error should be ignored when the build tag isn't set.
			} else if lenient && strings.Contains(perr.Err, "is not in std") {
				// When we support multiple Go versions at once, some packages may only
				// exist in the newer version, so we fail to list them with the older.
			} else if isSynthesizedTestMain(pkg) && strings.Contains(perr.Err, "cover: open") {
				// With -test and -cover together, go list sets the synthesized test
				// main's GoFiles to a file in the build cache and still builds the
				// package, so cmd/cover joins that cache path with the package
				// directory and fails to open a nonexistent .cover.go file. We need
				// -cover in the listing for the coverage import graph, and nothing
				// garble takes from this package depends on that build; the real
				// build reports any genuine failure of the test main.
			} else if speculative && speculativeLoadFailure(pkg, packages, imported) {
				// The go command loads the module graph to resolve a package which
				// no build target reaches, so a requirement which the workspace
				// itself satisfies can still fail to load when its version cannot
				// be fetched. Nothing this command builds depends on such a
				// package, and a missing entry is already treated as an absent
				// linknamed target, so the load failure cannot change the result.
			} else {
				pkgErrors = append(pkgErrors, pkg)
			}
		}

		// Note that we use the `-e` flag above with `go list`.
		// If a package fails to load, the Incomplete and Error fields will be set.
		// We still record failed packages in the ListedPackages map,
		// because some like crypto/internal/boring/fipstls simply fall under
		// "build constraints exclude all Go files" and can be ignored.
		// Real build errors will still be surfaced by `go build -toolexec` later.
		if sharedCache.ListedPackages.has(pkg.ImportPath) {
			if !mainBuild {
				// Keep the original build variant and its build ID.
				continue
			}
			return fmt.Errorf("duplicate package: %q", pkg.ImportPath)
		}
		// Note that GarbleActionID is filled by toolexecCmd once the listing
		// is done, as hashing it needs garble's own content ID.

		if mainBuild && pkg.ImportPath == "plugin" {
			sharedCache.UsesPlugins = true
		}
		sharedCache.ListedPackages.set(pkg.ImportPath, &pkg)
	}

	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("go list error: %v:\nargs: %q\n%s", err, args, stderr.Bytes())
	}
	if mainBuild {
		// List only the linknamed packages absent from the build graph, once in
		// the parent. Keep their -export BuildIDs for stable GarbleActionIDs;
		// listing them alongside the build targets changes PGO package identity.
		missing := slices.DeleteFunc(linknamedToList(), sharedCache.ListedPackages.has)
		if len(missing) > 0 {
			if err := appendListedPackages(missing, false, true); err != nil {
				return fmt.Errorf("failed to load missing runtime-linknamed packages: %v", err)
			}
		}

		// A test binary compiles its packages as variants of their plain
		// packages, and a once-compiled package such as runtime writes linkname
		// targets against the plain identity. List any plain counterpart which
		// the -test listing omitted, so a variant is always named after the
		// package the go command itself knows.
		var plainMissing []string
		for _, pkg := range sharedCache.ListedPackages.all() {
			base := pkg.baseImportPath()
			if base == pkg.ImportPath || sharedCache.ListedPackages.has(base) {
				continue
			}
			if pkg.ForTest != "" && base == pkg.ForTest+"_test" {
				// An external test package has no plain counterpart: its test
				// files live in the tested package's directory, so the go
				// command cannot load "pkg_test" as a package. Asking for it
				// fails the whole run for every module path which cmd/go does
				// not read as a standard-library path, and namingPackage falls
				// back to the variant itself when it is absent.
				continue
			}
			plainMissing = append(plainMissing, base)
		}
		slices.Sort(plainMissing)
		plainMissing = slices.Compact(plainMissing)
		if len(plainMissing) > 0 {
			if err := appendListedPackages(plainMissing, false, false); err != nil {
				return fmt.Errorf("failed to load plain packages of test variants: %v", err)
			}
		}
	}

	// Report the collected listing errors last. A `garble test` which still
	// runs the go command needs the auxiliary listings above: they name the
	// standard packages reached only through linkname, and a missing entry
	// there is fatal to the name translation.
	if msg := listedPackageErrors(pkgErrors, imported, cleanVariants); msg != "" {
		return errors.New(msg)
	}

	return nil
}

var ErrNotFound = errors.New("not found")

var ErrNotDependency = errors.New("not a dependency")

// testVariantPath returns the listed import path of the test variant of path
// that from compiles against, or "" if from is not part of a test binary.
//
// A test binary links the test variants of its packages, which go list keys as
// "path [pkg.test]", while the code compiled into it refers to those packages
// by their bare import path. Note that the bare path may name a different,
// non-variant package, or not be listed at all.
func (from *listedPackage) testVariantPath(path string) string {
	if from.ForTest != "" {
		return path + " [" + from.ForTest + ".test]"
	}
	if strings.HasSuffix(from.ImportPath, ".test") {
		return path + " [" + from.ImportPath + "]"
	}
	return ""
}

// getForTool returns the listing entry which describes a toolexec import path,
// or nil if the listing cannot explain it.
//
// A test build compiles some packages as copies which cmd/go names
// "<path> [<forTest>.test]". The listing carries a variant only when the
// package's own in-package test files are merged into it. A copy made for
// coverage alone carries no test files: it is path itself compiled from
// generated coverage files, and the go command passes the plain import path to
// the compiler, so the plain entry describes it. That covers the package under
// test when all of its tests are external, and every dependency which -cover
// instruments for the test binary. Naming, import path and action hash stay
// those of the package, which keeps the copy's symbols resolvable from the
// packages referring to it by the bare import path.
func (l *listedPackages) getForTool(path string) *listedPackage {
	if pkg, ok := l.get(path); ok {
		return pkg
	}
	base, suffix, ok := strings.Cut(path, " [")
	if !ok || !strings.HasSuffix(suffix, ".test]") {
		return nil
	}
	pkg, _ := l.get(base)
	return pkg
}

// implicitLinkerDeps are the packages which the go command adds to main
// packages on behalf of the linker, depending on the target platform and build
// flags. They are never in a package's Imports, so any package may refer to
// them and to their dependencies.
// Keep in sync with cmd/go/internal/load.LinkerDeps.
var implicitLinkerDeps = [...]string{
	"runtime",          // always
	"runtime/cgo",      // external linking
	"math",             // GOARCH=arm
	"runtime/race",     // -race
	"runtime/msan",     // -msan
	"runtime/asan",     // -asan
	"runtime/coverage", // -cover
}

// listPackage gets the listedPackage information for a certain package
func listPackage(from *listedPackage, path string) (*listedPackage, error) {
	if path == from.ImportPath {
		return from, nil
	}

	// A package rebuilt for a test binary is the same package compiled with
	// extra test files, and it names its symbols after its plain path. A
	// directive in one of those test files which refers to the package's own
	// path therefore names this variant, not a separate package which the
	// variant would have to depend on; importing itself cannot satisfy such a
	// dependency check.
	if path == from.baseImportPath() {
		return from, nil
	}

	// If the path is listed in the top-level ImportMap, use its mapping instead.
	// This is a common scenario when dealing with vendored packages in GOROOT.
	// The map is flat, so we don't need to recurse.
	if path2 := from.ImportMap[path]; path2 != "" {
		path = path2
	}

	pkg, ok := sharedCache.ListedPackages.get(path)
	// Frozen modules retain unversioned assembly and linkname spellings.
	// Resolve them to the selected implementation without changing dependency
	// checks or accepting a target which is not actually in this build.
	if !ok && (path == "crypto/internal/fips140" || strings.HasPrefix(path, "crypto/internal/fips140/")) {
		if root := fips140Package(); root != nil {
			frozen := root.baseImportPath() + strings.TrimPrefix(path, "crypto/internal/fips140")
			if selected, found := sharedCache.ListedPackages.get(frozen); found {
				path, pkg, ok = frozen, selected, true
			}
		}
	}

	// A std package may list any other package in std, even those it doesn't depend on.
	// This is due to how runtime linkname-implements std packages,
	// such as sync/atomic or reflect, without importing them in any way.
	// A few other cases don't involve runtime, like time/tzdata linknaming to time,
	// but luckily those few cases are covered by runtimeAndLinknamed as well,
	// which appendListedPackages lists separately in the parent process.
	if from.Standard {
		if ok {
			return pkg, nil
		}
		return nil, fmt.Errorf("std listed another std package that we can't find: %s", path)
	}

	// Packages outside std can list any package,
	// as long as they depend on it directly or indirectly.
	if ok && from.hasDep(pkg.ImportPath) {
		return pkg, nil
	}

	// A test binary "foo.test" depends on the test variants of its packages,
	// compiled under a "path [foo.test]" key, but refers to some of them by
	// their bare import path. The bare path may be unknown, or belong to a
	// non-variant package which the test binary does not depend on. Resolve
	// to the variant so we use its obfuscated import path.
	if variantPath := from.testVariantPath(path); variantPath != "" {
		if variant, ok := sharedCache.ListedPackages.get(variantPath); ok && from.hasDep(variant.ImportPath) {
			return variant, nil
		}
	}

	if !ok {
		return nil, fmt.Errorf("list %s: %w", path, ErrNotFound)
	}

	// As a special case, any package can list an implicit linker dependency
	// or one of its dependencies.
	// We need to handle this ourselves as they do not appear in Imports.
	for _, implicit := range implicitLinkerDeps {
		if pkg.ImportPath == implicit {
			return pkg, nil
		}
		// Only runtime is guaranteed to be listed.
		if implicitPkg, ok := sharedCache.ListedPackages.get(implicit); ok && implicitPkg.hasDep(pkg.ImportPath) {
			return pkg, nil
		}
	}

	return nil, fmt.Errorf("list %s: %w", path, ErrNotDependency)
}
