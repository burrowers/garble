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
	plan := &sourceExporter{module: module.Path, embedded: make(map[string]bool)}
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
			selected[pkg.PkgPath] = true
		}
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
		for node := range ast.Preorder(file) {
			structType, ok := node.(*ast.StructType)
			if !ok {
				continue
			}
			for _, field := range structType.Fields.List {
				if len(field.Names) != 0 {
					continue
				}
				if named := namedType(pkg.TypesInfo.TypeOf(field.Type)); named != nil && named.Exported() {
					e.embedded[exportTypeIdentity(named)] = true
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
