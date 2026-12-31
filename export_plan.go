// Copyright (c) 2026, The Garble Authors.
// See LICENSE for licensing information.

package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"

	ah "mvdan.cc/garble/internal/asthelper"
)

type exportLoadedBuild struct {
	exportBuild
	packages []*packages.Package
}

func loadExportPlan(patterns []string) (*packages.Module, []exportLoadedBuild, *sourceExporter, error) {
	module, builds, err := discoverExportBuilds(patterns)
	if err != nil {
		return nil, nil, nil, err
	}
	plan := &sourceExporter{module: module.Path, moduleDir: module.Dir, embedded: make(map[string]bool), sources: make(map[string]bool)}
	for _, build := range builds {
		plan.targets = append(plan.targets, build.targets...)
	}
	var loaded []exportLoadedBuild
	selected := make(map[string]bool)
	for _, build := range builds {
		config := &packages.Config{
			Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles | packages.NeedModule |
				packages.NeedTypes | packages.NeedTypesInfo | packages.NeedSyntax | packages.NeedImports | packages.NeedEmbedFiles,
			BuildFlags: build.targets[0].buildFlags(),
			Env:        build.targets[0].env(),
			ParseFile: func(fset *token.FileSet, filename string, src []byte) (*ast.File, error) {
				return parser.ParseFile(fset, filename, src, parser.ParseComments)
			},
		}
		pkgs, err := packages.Load(config, build.paths...)
		if err == nil {
			err = exportPackageErrors(pkgs)
		}
		if err != nil {
			target := build.targets[0]
			return nil, nil, nil, fmt.Errorf("export %s: %w", target, err)
		}
		slices.SortFunc(pkgs, func(a, b *packages.Package) int { return strings.Compare(a.PkgPath, b.PkgPath) })
		for _, pkg := range pkgs {
			if pkg.Module == nil || pkg.Module.Path != module.Path || pkg.Module.Dir != module.Dir {
				return nil, nil, nil, fmt.Errorf("export requires packages from one module")
			}
			if err := plan.checkPackage(pkg); err != nil {
				return nil, nil, nil, err
			}
			for _, file := range pkg.CompiledGoFiles {
				plan.sources[filepath.Clean(file)] = true
			}
			selected[pkg.PkgPath] = true
		}
		plan.collectAPIEmbedded(pkgs)
		loaded = append(loaded, exportLoadedBuild{exportBuild: build, packages: pkgs})
	}
	plan.paths = exportPackagePaths(module.Path, selected)
	return module, loaded, plan, nil
}

// Go checks an internal import against the parent of its last internal
// directory. Rename each private directory once across all targets, including
// ancestors without Go files, so importers and imported packages share it.
func exportPackagePaths(module string, selected map[string]bool) map[string]string {
	dirs := map[string]string{module: module}
	for pkg := range selected {
		for dir := pkg; strings.HasPrefix(dir, module+"/"); dir = path.Dir(dir) {
			if _, ok := dirs[dir]; ok {
				break
			}
			dirs[dir] = ""
		}
	}
	for i, dir := range slices.Sorted(maps.Keys(dirs)) {
		if dir == module {
			continue
		}
		parent, name := path.Dir(dir), path.Base(dir)
		if name == "internal" || !strings.Contains(strings.TrimPrefix(dir, module), "/internal/") {
			dirs[dir] = dirs[parent] + "/" + name
			continue
		}
		// Preserve lexical package initialization order, including siblings
		// on either side of a literal internal directory.
		prefix := dirs[parent] + "/p"
		if name < "internal" {
			prefix = dirs[parent] + "/a"
		}
		// Both '-' and '.' sort before '/': a, a-b, a.b, a/child.
		// Keep such siblings between the parent package and its children.
		for j := len(name) - 1; j > 0; j-- {
			if name[j] == '-' || name[j] == '.' {
				if sibling, ok := dirs[parent+"/"+name[:j]]; ok {
					prefix = sibling + "-"
					break
				}
			}
		}
		dirs[dir] = fmt.Sprintf("%s%06d_%s", prefix, i, hashWithCustomSalt([]byte("export path"), dir))
	}
	return dirs
}

func (e *sourceExporter) checkPackage(pkg *packages.Package) error {
	if pkg.Name == "main" {
		return fmt.Errorf("export requires libraries, not main package %s", pkg.PkgPath)
	}
	if len(pkg.OtherFiles) > 0 || !slices.Equal(pkg.GoFiles, pkg.CompiledGoFiles) {
		return fmt.Errorf("export: cgo and assembly are not supported in %s", pkg.PkgPath)
	}
	for _, file := range pkg.Syntax {
		for _, group := range file.Comments {
			for _, comment := range group.List {
				if fields := ah.LinknameFields(comment.Text); len(fields) > 0 {
					return fmt.Errorf("export does not support %s directives in %s", strings.TrimPrefix(fields[0], "//"), pkg.PkgPath)
				}
			}
		}
	}
	return nil
}

func exportTypeIdentity(named *types.TypeName) string {
	if named.Pkg() == nil {
		return named.Name()
	}
	return named.Pkg().Path() + "." + named.Name()
}

// collectAPIEmbedded records the exported named types embedded in structs that
// are reachable from the exported API of public packages. Embedded field names
// of those structs are part of the public API, so both the field and its type
// must keep their spelling. Structs outside that reach, such as unexported
// structs used only inside an implementation, keep the ordinary renaming rule.
func (e *sourceExporter) collectAPIEmbedded(pkgs []*packages.Package) {
	w := apiReachability{plan: e, seen: make(map[types.Type]bool)}
	for _, pkg := range pkgs {
		if pkg.Types == nil {
			continue
		}
		rel := strings.TrimPrefix(pkg.PkgPath, e.module)
		if strings.Contains(rel+"/", "/internal/") {
			continue
		}
		scope := pkg.Types.Scope()
		for _, name := range scope.Names() {
			if token.IsExported(name) {
				w.walkObject(scope.Lookup(name))
			}
		}
	}
}

type apiReachability struct {
	plan *sourceExporter
	seen map[types.Type]bool
}

func (w *apiReachability) walkObject(obj types.Object) {
	if obj != nil {
		w.walkType(obj.Type())
	}
}

func (w *apiReachability) localNamed(t *types.Named) bool {
	obj := t.Obj()
	if obj == nil || obj.Pkg() == nil {
		return false
	}
	path := obj.Pkg().Path()
	return path == w.plan.module || strings.HasPrefix(path, w.plan.module+"/")
}

func (w *apiReachability) walkType(t types.Type) {
	if t == nil {
		return
	}
	t = types.Unalias(t)
	if w.seen[t] {
		return
	}
	w.seen[t] = true
	switch t := t.(type) {
	case *types.Named:
		for i := range t.TypeArgs().Len() {
			w.walkType(t.TypeArgs().At(i))
		}
		if !w.localNamed(t) {
			return
		}
		params := t.TypeParams()
		for i := range params.Len() {
			w.walkType(params.At(i).Constraint())
		}
		w.walkType(t.Underlying())
		if origin := t.Origin(); origin != t {
			// An instantiated generic type expands each generic method
			// with fresh method type parameters on every call, so a
			// signature mentioning the type instantiated with one of them
			// can never repeat a pointer and defeats the seen set. The
			// origin carries the method signatures, while the concrete
			// type arguments were already walked above.
			w.walkType(origin)
			return
		}
		for i := range t.NumMethods() {
			if method := t.Method(i); method.Exported() {
				w.walkType(method.Type())
			}
		}
	case *types.Struct:
		for i := range t.NumFields() {
			field := t.Field(i)
			if field.Embedded() {
				if named := namedType(field.Type()); named != nil && named.Exported() {
					w.plan.embedded[exportTypeIdentity(named)] = true
				}
			}
			w.walkType(field.Type())
		}
	case *types.Pointer:
		w.walkType(t.Elem())
	case *types.Slice:
		w.walkType(t.Elem())
	case *types.Array:
		w.walkType(t.Elem())
	case *types.Map:
		w.walkType(t.Key())
		w.walkType(t.Elem())
	case *types.Chan:
		w.walkType(t.Elem())
	case *types.Signature:
		w.walkType(t.Params())
		w.walkType(t.Results())
		if t.Recv() != nil {
			w.walkType(t.Recv().Type())
		}
	case *types.Tuple:
		for i := range t.Len() {
			w.walkType(t.At(i).Type())
		}
	case *types.Interface:
		for i := range t.NumEmbeddeds() {
			w.walkType(t.EmbeddedType(i))
		}
		for i := range t.NumMethods() {
			w.walkType(t.Method(i).Type())
		}
	case *types.TypeParam:
		w.walkType(t.Constraint())
	case *types.Union:
		for i := range t.Len() {
			w.walkType(t.Term(i).Type())
		}
	}
}
