package main

import (
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/types"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/rogpeppe/go-internal/cache"
	"golang.org/x/tools/go/ssa"
	"mvdan.cc/garble/internal/literals"
)

// "maps binkeys" lets pkgCache.ReflectAPIs use its int-keyed inner map.
//go:generate go tool msgp -file=$GOFILE -o=cache_pkg_gen.go -io=false -tests=false -unexported -d "maps binkeys"

// The package cache key includes Garble's binary content ID, so readers and
// writers agree on field order. Omit field names from each reflection fact.
//msgp:tuple pkgCache reflectCallEdge reflectParamStore reflectResultParam reflectContainerStore reflectCallback

// importerWithMap holds func fields and is never serialized.
//msgp:ignore importerWithMap

// goAsmNames maps go_asm.h names to obfuscated ones. It is a named type so msgp
// can generate its marshalers; see [transformer.saveGoAsmNames].
type goAsmNames map[string]string

// cachedDebugArtifacts is defined here, rather than in debugdir.go, so msgp
// generates its marshalers alongside the other cache types; see debugdir.go.
type cachedDebugArtifacts struct {
	SourceFiles  map[string][]byte
	GarbledFiles map[string][]byte
}

// pkgCache contains information about a package that will be stored in fsCache.
// Analysis summaries include transitive dependencies. The names emitted into
// the object archive are the records discovered in this package alone.
type pkgCache struct {
	// ReflectAPIs is a static record of what std APIs use reflection on their
	// parameters, so we can avoid obfuscating types used with them.
	// The key is a [types.Func.FullName] plus [stripTypeArgs].
	//
	// TODO: we're not including fmt.Printf, as it would have many false positives,
	// unless we were smart enough to detect which arguments get used as %#v or %T.
	ReflectAPIs map[string]map[int]bool
	// ReflectTypeParams records, per function name, the positions of its type
	// parameters whose instantiation is passed to reflect.TypeFor. The declared
	// body cannot resolve them, since only a call site knows what instantiates
	// the function, so the positions travel to the callers instead.
	ReflectTypeParams map[string]map[int]bool
	// ReflectCallEdges retain parameter forwarding through named calls even when
	// the callee's reflection use is only discovered in a downstream package.
	ReflectCallEdges []reflectCallEdge
	// ReflectParamStores record the container positions this package's
	// functions write their parameters into. A package which reflects on such
	// a position must reach the argument its own call site passes, and only
	// the callee package knows which parameter ends up in the position.
	ReflectParamStores []reflectParamStore
	// ReflectResultParams record the results a function returns unchanged
	// from one of its parameters, so a caller which reflects on the result
	// reaches its own argument.
	ReflectResultParams []reflectResultParam
	// ReflectContainerStores record the containers this package's functions
	// write their parameters into, when the container is another parameter or
	// the receiver. A caller which reflects on such a container has to reach
	// the argument its own call site passes to the value parameter.
	ReflectContainerStores []reflectContainerStore
	// ReflectCallbacks describes calls through parameters. Only the caller
	// knows whether the supplied function reflects on the argument.
	ReflectCallbacks []reflectCallback

	// ReflectedObjects is the transitive set used to propagate reflection through
	// stores and conversions. Only ReflectObjectNames is sent to the linker.
	ReflectedObjects map[string]bool
	// ReflectObjectNames maps names recorded while analyzing this package to
	// their original spellings, even if the objects are declared elsewhere.
	ReflectObjectNames map[string]string

	// MethodNameConstants holds exported identifier string constants evaluated in
	// generic function bodies. A generic body is compiled only where it is
	// instantiated, so the importing package's compiler method-name map has to
	// include the constants of the declaring package in its import graph.
	MethodNameConstants map[string]bool

	// PureConstructors records body-proven value constructors by Func.FullName.
	PureConstructors map[string]bool
}

type reflectCallEdge struct {
	Caller, Callee           string
	CallerParam, CalleeParam int
}

// reflectParamStore records that a function writes one of its parameters into a
// container position of its own package. The position is named by a printed
// type, because a field's type object only identifies it within one package's
// type check and the package that reflects on the position is another process.
type reflectParamStore struct {
	Func  string
	Param int
	// Type and Field name one field of a named struct type. Field is -1 when
	// the position is a package-level variable instead, which Global names.
	Type   string
	Field  int
	Global string
}

// reflectResultParam records that a function returns one of its parameters
// unchanged, so reflection on the result reaches the caller's argument.
type reflectResultParam struct {
	Func   string
	Param  int
	Result int
}

// reflectContainerStore records that a function writes a value derived from
// one of its parameters into a container reached from another parameter or
// from its receiver. The caller which reflects on that container is another
// process and only sees its own call arguments, so the positions have to
// travel here. Param is -1 for a concrete value the function constructs
// itself, whose archived name pairs Names carries instead.
type reflectContainerStore struct {
	Func      string
	Param     int
	Container int
	Recv      bool
	Channel   bool   // Only a reflected receive follows sends into the container.
	Names     string // Name pairs of a value the function constructs itself.
	// Type and Field name a pointer field of a named struct type whose pointee
	// is written instead of the container itself. Empty Type means Container
	// names the written container directly.
	Type  string
	Field int
	// Closure marks a store performed by a function literal that Func returns
	// at result Result. Param then names the closure's parameter and
	// Container/Recv the enclosing function's, which the caller passes at its
	// own factory call.
	Closure bool
	Result  int
}

// reflectCallback records a call to parameter Callback of Func, possibly
// through a container Path. Argument Arg comes from the enclosing parameter
// Param, or from a concrete value with the given archive Names if Param is -1.
type reflectCallback struct {
	Func     string
	Callback int
	Path     string
	Arg      int
	Param    int
	Names    string
}

func (c *pkgCache) CopyFrom(c2 pkgCache) {
	maps.Copy(c.PureConstructors, c2.PureConstructors)
	maps.Copy(c.MethodNameConstants, c2.MethodNameConstants)
	for name, params := range c2.ReflectAPIs {
		mergeReflectParams(c.ReflectAPIs, name, params)
	}
	for name, positions := range c2.ReflectTypeParams {
		mergeReflectParams(c.ReflectTypeParams, name, positions)
	}
	maps.Copy(c.ReflectedObjects, c2.ReflectedObjects)
	c.ReflectCallEdges = appendUnique(c.ReflectCallEdges, c2.ReflectCallEdges)
	c.ReflectParamStores = appendUnique(c.ReflectParamStores, c2.ReflectParamStores)
	c.ReflectResultParams = appendUnique(c.ReflectResultParams, c2.ReflectResultParams)
	c.ReflectContainerStores = appendUnique(c.ReflectContainerStores, c2.ReflectContainerStores)
	c.ReflectCallbacks = appendUnique(c.ReflectCallbacks, c2.ReflectCallbacks)
}

// appendUnique appends the entries of src which dst does not hold yet. The
// summaries are sets of facts, and a package merges the caches of all its
// dependencies, which share most of them.
func appendUnique[T comparable](dst, src []T) []T {
	if len(src) == 0 {
		return dst
	}
	seen := make(map[T]bool, len(dst)+len(src))
	for _, entry := range dst {
		seen[entry] = true
	}
	for _, entry := range src {
		if !seen[entry] {
			seen[entry] = true
			dst = append(dst, entry)
		}
	}
	return dst
}

func ssaBuildPkg(pkg *types.Package, files []*ast.File, info *types.Info) *ssa.Package {
	// Create SSA packages only for pkg's direct imports. pkg's syntax can only
	// name objects from those, so the builder's package-level lookups never need
	// the transitive closure; methods of types from deeper packages are created
	// on demand by go/ssa (see Program.objectMethod).
	ssaProg := ssa.NewProgram(fset, 0)
	for _, p := range pkg.Imports() {
		ssaProg.CreatePackage(p, nil, nil, true)
	}

	ssaPkg := ssaProg.CreatePackage(pkg, files, info, false)
	ssaPkg.Build()
	return ssaPkg
}

// openCache opens the hashed build cache, memoized per process since
// sharedCache.CacheDir is fixed and it is called several times per compile.
var openCache = sync.OnceValues(func() (*cache.Cache, error) {
	// Use a subdirectory for the hashed build cache, to clarify what it is,
	// and to allow us to have other directories or files later on without mixing.
	dir := filepath.Join(sharedCache.CacheDir, "build")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return nil, err
	}
	return cache.Open(dir)
})

// coveredFileSuffix is what cmd/cover appends to the rewritten copy of a file it
// instruments: a covered package is compiled from <base>.cover.go copies in the
// build's work directory, never from its own files.
const coveredFileSuffix = ".cover.go"

// patchedBasename reports the file name that garble's per-file source patches
// match against. With -cover the compiler reads '<base>.cover.go' instead of
// '<base>.go', so a rule keyed on the plain name silently skips exactly the
// source that ends up in the binary, and the covered copy keeps the plaintext
// constants the patched linker has already replaced.
func patchedBasename(name string) string {
	if trimmed, ok := strings.CutSuffix(name, coveredFileSuffix); ok {
		return trimmed + ".go"
	}
	return name
}

// parseFiles takes either the files named by go list (dir is lpkg.Dir)
// or the actual compiler inputs (dir is empty). Both must use the listed
// names for positions so that reverse can reproduce the file markers.
func parseFiles(lpkg *listedPackage, dir string, paths []string) (files []*ast.File, err error) {
	overlay := sourceOverlay()
	var listedNames map[string]string
	if dir == "" && len(overlay) > 0 {
		// A backing file may be shared by multiple packages. Only consider
		// replacements for this package's files.
		listedNames = make(map[string]string)
		for _, name := range lpkg.CompiledGoFiles {
			if !filepath.IsAbs(name) {
				name = filepath.Join(lpkg.Dir, name)
			}
			if backing := overlay[name]; backing != "" {
				listedNames[backing] = name
			}
		}
	}
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		name := path
		if dir != "" {
			if backing := overlay[path]; backing != "" {
				path = backing
			}
		} else if listed := listedNames[path]; listed != "" {
			// cmd/go already substituted the input. Applying the overlay
			// again could change its contents if it too is replaced.
			name = listed
		}

		var src any
		base := patchedBasename(filepath.Base(name))
		if flagTiny && lpkg.baseImportPath() == "runtime" && (base == "panic.go" || base == "print.go" || base == "symtab.go") {
			if base == "symtab.go" {
				src, err = tinyFuncPkgPathSource(path)
			} else {
				src, err = tinyPanicRuntimeSource(path, base)
			}
			if err != nil {
				return nil, err
			}
		} else if lpkg.baseImportPath() == "internal/abi" && base == "type.go" {
			src, err = abiNamePatch(path)
			if err != nil {
				return nil, err
			}
		} else if lpkg.baseImportPath() == "reflect" && (base == "type.go" || base == "value.go") {
			src, err = reflectMethodsPatch(path, base)
			if err != nil {
				return nil, err
			}
		} else if path != name {
			src, err = os.ReadFile(path)
			if err != nil {
				return nil, err
			}
		}

		file, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution|parser.ParseComments)
		if err != nil {
			return nil, err
		}

		transformRuntimeMetadataNames(lpkg, file)
		files = append(files, file)
	}
	return files, nil
}

func loadPkgCache(lpkg *listedPackage, pkg *types.Package, files []*ast.File, info *types.Info, ssaPkg *ssa.Package) (pkgCache, error) {
	fsCache, err := openCache()
	if err != nil {
		return pkgCache{}, err
	}
	filename, _, err := fsCache.GetFile(lpkg.GarbleActionID)
	// Already in the cache; load it directly.
	if err == nil {
		data, err := os.ReadFile(filename)
		if err != nil {
			return pkgCache{}, err
		}
		var loaded pkgCache
		if _, err := loaded.UnmarshalMsg(data); err != nil {
			return pkgCache{}, fmt.Errorf("msgp decode: %w", err)
		}
		return loaded, nil
	}
	return computePkgCache(fsCache, lpkg, pkg, files, info, ssaPkg)
}

// computePkgCache merges the package caches of the packages this one imports.
func computePkgCache(fsCache *cache.Cache, lpkg *listedPackage, pkg *types.Package, files []*ast.File, info *types.Info, ssaPkg *ssa.Package) (pkgCache, error) {
	// Not yet in the cache. Load the cache entries for all direct dependencies,
	// build our cache entry, and write it to disk.
	// Note that practically all errors from Cache.GetFile are a cache miss;
	// for example, a file might exist but be empty if another process
	// is filling the same cache entry concurrently.
	computed := pkgCache{
		ReflectAPIs: map[string]map[int]bool{
			"reflect.TypeOf":  {0: true},
			"reflect.ValueOf": {0: true},
		},
		ReflectTypeParams:   map[string]map[int]bool{},
		ReflectedObjects:    map[string]bool{},
		ReflectObjectNames:  map[string]string{},
		PureConstructors:    map[string]bool{},
		MethodNameConstants: collectGenericMethodNameConstants(files, info),
	}
	constructors := flagLiterals && !isRuntimePkgPath(lpkg.baseImportPath())
	// Standard packages with no reflection dependency cannot contribute reflected
	// names. Non-standard packages may still forward models to an interface whose
	// implementation is found downstream, so retain their call edges.
	reflectAnalysis := lpkg.hasDep("reflect") || !lpkg.Standard || constructors
	// Generic function bodies travel in export data to their instantiation site,
	// so every package carries the method-name constants its importers need.
	for _, imp := range lpkg.Imports {
		if imp == "C" {
			// `go list -json` shows "C" in Imports but not Deps.
			// See https://go.dev/issue/60453.
			continue
		}
		// Shadowing lpkg ensures we don't use the wrong listedPackage below.
		lpkg, err := listPackage(lpkg, imp)
		if err != nil {
			return computed, err
		}
		if lpkg.BuildID == "" {
			continue // nothing to load
		}
		loaded, err := loadListedPkgCache(fsCache, lpkg)
		if err != nil {
			return pkgCache{}, fmt.Errorf("pkgCache load for %s: %w", imp, err)
		}
		// Merge rather than decode onto computed,
		// as msgp replaces maps rather than merging into them.
		computed.CopyFrom(loaded)
	}
	if !reflectAnalysis {
		if err := putPkgCache(fsCache, lpkg, computed); err != nil {
			return pkgCache{}, err
		}
		return computed, nil
	}

	if constructors {
		maps.Copy(computed.PureConstructors, literals.ConstructorSummaries(files, info, computed.PureConstructors))
	}
	if lpkg.Name == "main" {
		matchReflectedInterfaceMethods(pkg, &computed)
	}
	// Reflection discovered by a downstream implementation must flow back across
	// interface calls in already compiled dependencies.
	solveReflectCallEdges(computed.ReflectAPIs, computed.ReflectCallEdges)

	// Fill the reflect info from SSA, which builds on top of the syntax tree and type info.
	inspector := reflectInspector{
		lpkg:                 lpkg,
		pkg:                  pkg,
		propagatedInstr:      map[ssa.Instruction]bool{},
		walkedInstantiations: map[types.Type]bool{},
		result:               computed, // append the results
	}
	if ssaPkg == nil {
		ssaPkg = ssaBuildPkg(pkg, files, info)
	}
	// A host reflecting on a value that comes out of a plugin never sees the
	// plugin's declarations in its own build. Record every declared type of
	// the plugin's own packages so the plugin's name table covers them.
	if sharedCache != nil && pluginBuildMode() && !lpkg.Standard {
		inspector.recordPluginTypeNames()
	}
	// TypeFor can receive a type through generic wrappers rather than an SSA
	// value. Conservatively retain method metadata for type arguments; method
	// identifiers still use the global hash, and fields/type names are untouched.
	methodTypes := make(map[types.Type]bool)
	for _, instance := range info.Instances {
		for i := range instance.TypeArgs.Len() {
			inspector.recordGenericMethodNames(instance.TypeArgs.At(i), methodTypes)
		}
	}
	inspector.recordReflection(ssaPkg)
	computed = inspector.result // the edge slice header can grow during analysis

	if err := putPkgCache(fsCache, lpkg, computed); err != nil {
		return pkgCache{}, err
	}
	return computed, nil
}

// putPkgCache writes a package's cache entry for later compilations.
func putPkgCache(fsCache *cache.Cache, lpkg *listedPackage, computed pkgCache) error {
	data, err := computed.MarshalMsg(nil)
	if err != nil {
		return err
	}
	return fsCache.PutBytes(lpkg.GarbleActionID, data)
}

// loadListedPkgCache loads the cache entry of a package which the current
// process is not compiling, such as a dependency, computing it if missing.
func loadListedPkgCache(fsCache *cache.Cache, lpkg *listedPackage) (pkgCache, error) {
	if filename, _, err := fsCache.GetFile(lpkg.GarbleActionID); err == nil {
		data, err := os.ReadFile(filename)
		if err != nil {
			return pkgCache{}, err
		}
		var loaded pkgCache
		if _, err := loaded.UnmarshalMsg(data); err != nil {
			return pkgCache{}, fmt.Errorf("msgp decode: %w", err)
		}
		return loaded, nil
	}
	// Missing or corrupted entry in the cache.
	// Could happen if GARBLE_CACHE was emptied but GOCACHE was not.
	// Compute it, which can recurse if many entries are missing.
	files, err := parseFiles(lpkg, lpkg.Dir, lpkg.CompiledGoFiles)
	if err != nil {
		return pkgCache{}, err
	}
	origImporter := importerForPkg(lpkg)
	pkg, info, err := typecheck(lpkg, files, origImporter, true, "")
	if err != nil {
		return pkgCache{}, err
	}
	return computePkgCache(fsCache, lpkg, pkg, files, info, nil)
}

type importerWithMap struct {
	importMap  map[string]string
	importFrom func(path, dir string, mode types.ImportMode) (*types.Package, error)
}

func (im importerWithMap) Import(path string) (*types.Package, error) {
	panic("should never be called")
}

func (im importerWithMap) ImportFrom(path, dir string, mode types.ImportMode) (*types.Package, error) {
	if path2 := im.importMap[path]; path2 != "" {
		path = path2
	}
	return im.importFrom(path, dir, mode)
}

func importerForPkg(lpkg *listedPackage) importerWithMap {
	return importerWithMap{
		importFrom: importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
			pkg, err := listPackage(lpkg, path)
			if err != nil {
				return nil, err
			}
			return os.Open(pkg.Export)
		}).(types.ImporterFrom).ImportFrom,
		importMap: lpkg.ImportMap,
	}
}
