// Copyright (c) 2026, The Garble Authors.
// See LICENSE for licensing information.

package main

import (
	"encoding/json"
	"fmt"
	"go/build/constraint"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
)

type exportTarget struct {
	GOOS, GOARCH string
	Tags         string
}

func (t exportTarget) buildFlags() []string {
	if t.Tags == "" {
		return nil
	}
	return []string{"-tags=" + t.Tags}
}

func (t exportTarget) String() string {
	return strings.Join(append([]string{t.GOOS + "/" + t.GOARCH}, t.buildFlags()...), " ")
}

type exportBuild struct {
	targets []exportTarget
	paths   []string
	guards  map[string]constraint.Expr
}

// Tests that don't need the full platform matrix can narrow discovery.
var exportPlatformsForTest []string

// discoverExportBuilds lists metadata, not export data: cross-target discovery
// must not invoke a compiler or require a cross-target standard library cache.
func discoverExportBuilds(patterns []string) (*packages.Module, []exportBuild, error) {
	// Use a fixed target even for the initial wildcard and module queries.
	env := exportTarget{GOOS: "linux", GOARCH: "amd64"}.env()
	runGo := func(args ...string) ([]byte, error) {
		cmd := exec.Command("go", args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("export: go %s: %w\n%s", strings.Join(args, " "), err, out)
		}
		return out, nil
	}
	data, err := runGo("env", "-json", "GOROOT", "GOMOD")
	if err != nil {
		return nil, nil, err
	}
	var goEnv struct{ GOROOT, GOMOD string }
	if err := json.Unmarshal(data, &goEnv); err != nil {
		return nil, nil, fmt.Errorf("export: decoding go env: %w", err)
	}
	data, err = runGo("tool", "dist", "list")
	if err != nil {
		return nil, nil, err
	}
	pairs := strings.Fields(string(data))
	if exportPlatformsForTest != nil {
		pairs = slices.Clone(exportPlatformsForTest)
	}
	slices.Sort(pairs)
	pairs = slices.Compact(pairs)
	var module *packages.Module
	var builds []exportBuild
	groups := make(map[string]int)
	dirs := make(map[string]string)
	tags, err := newExportTags(pairs)
	if err != nil {
		return nil, nil, err
	}
	tags.minRelease = exportModuleRelease(goEnv.GOMOD)
	roots, err := exportPatternRoots(patterns, goEnv.GOMOD, env)
	if err != nil {
		return nil, nil, err
	}
	if err := tags.discover(roots); err != nil {
		return nil, nil, err
	}
	for target := range tags.targets {
		config := &packages.Config{
			Mode: packages.NeedName | packages.NeedFiles | packages.NeedModule | packages.NeedImports | packages.NeedDeps | packages.NeedEmbedFiles,
			Env:  target.env(), BuildFlags: target.buildFlags(),
		}
		roots, err := packages.Load(config, patterns...)
		if err != nil {
			return nil, nil, fmt.Errorf("export: target %s metadata: %w", target, err)
		}
		if err := tags.discover(roots); err != nil {
			return nil, nil, err
		}
		roots, unsupported, err := exportTargetPackages(roots)
		if err != nil {
			return nil, nil, fmt.Errorf("export: target %s: %w", target, err)
		}
		if unsupported || len(roots) == 0 {
			continue
		}
		for _, pkg := range roots {
			if pkg.Module == nil {
				return nil, nil, fmt.Errorf("export: target %s requires packages in a Go module: %s", target, pkg.PkgPath)
			}
			if module == nil {
				module = pkg.Module
			}
			if pkg.Module.Path != module.Path || pkg.Module.Dir != module.Dir {
				return nil, nil, fmt.Errorf("export: target %s requires packages from one module: %s", target, pkg.PkgPath)
			}
		}
		signature, paths, err := exportTargetSignature(target, roots, module, goEnv.GOROOT)
		if err != nil {
			return nil, nil, fmt.Errorf("export: target %s: %w", target, err)
		}
		var dirError error
		packages.Visit(roots, func(pkg *packages.Package) bool {
			if pkg.Module != nil && pkg.Module.Path == module.Path {
				if pkg.Module.Dir != module.Dir {
					dirError = fmt.Errorf("module directory changed for %s: %s, %s", pkg.PkgPath, module.Dir, pkg.Module.Dir)
					return false
				}
				if previous, ok := dirs[pkg.PkgPath]; ok && previous != pkg.Dir {
					dirError = fmt.Errorf("package directory changed for %s: %s, %s", pkg.PkgPath, previous, pkg.Dir)
					return false
				}
				dirs[pkg.PkgPath] = pkg.Dir
			}
			return true
		}, nil)
		if dirError != nil {
			return nil, nil, fmt.Errorf("export: target %s: %w", target, dirError)
		}
		index, ok := groups[signature]
		if !ok {
			index = len(builds)
			groups[signature] = index
			builds = append(builds, exportBuild{paths: paths, guards: tags.guards})
		}
		build := &builds[index]
		// Keep the first target in deterministic discovery order. The
		// representative supplies standard library types for the whole group.
		build.targets = append(build.targets, target)
	}
	if len(builds) == 0 {
		return nil, nil, fmt.Errorf("export: no packages matched any supported target")
	}
	return module, builds, nil
}

func exportTargetSignature(target exportTarget, roots []*packages.Package, module *packages.Module, goroot string) (string, []string, error) {
	sizes := types.SizesFor("gc", target.GOARCH)
	if sizes == nil {
		return "", nil, fmt.Errorf("export: unknown type sizes for %s/%s", target.GOOS, target.GOARCH)
	}
	type sourcePackage struct {
		Path, Dir, Name                          string
		GoFiles, OtherFiles, EmbedFiles, Imports []string
	}
	signature := struct {
		IntSize, MaxAlign int64
		Paths             []string
		Packages          []sourcePackage
	}{IntSize: sizes.Sizeof(types.Typ[types.Int])}
	for _, basic := range types.Typ {
		if basic != nil && basic.Info()&types.IsUntyped == 0 && basic.Kind() != types.Invalid {
			signature.MaxAlign = max(signature.MaxAlign, sizes.Alignof(basic))
		}
	}
	sorted := func(values []string) []string { values = slices.Clone(values); slices.Sort(values); return values }
	var paths []string
	packages.Visit(roots, func(pkg *packages.Package) bool {
		if pkg.Module != nil && pkg.Module.Path == module.Path && pkg.Module.Dir == module.Dir {
			paths = append(paths, pkg.PkgPath)
		}
		rel, err := filepath.Rel(filepath.Join(goroot, "src"), pkg.Dir)
		if pkg.Module == nil && pkg.Dir != "" && err == nil && filepath.IsLocal(rel) {
			return false
		}
		source := sourcePackage{Path: pkg.PkgPath, Dir: pkg.Dir, Name: pkg.Name, GoFiles: sorted(pkg.GoFiles), OtherFiles: sorted(pkg.OtherFiles), EmbedFiles: sorted(pkg.EmbedFiles)}
		for path, imported := range pkg.Imports {
			source.Imports = append(source.Imports, path+"="+imported.PkgPath)
		}
		slices.Sort(source.Imports)
		signature.Packages = append(signature.Packages, source)
		return true
	}, nil)
	slices.SortFunc(signature.Packages, func(a, b sourcePackage) int { return strings.Compare(a.Path, b.Path) })
	slices.Sort(paths)
	signature.Paths = paths
	encoded, err := json.Marshal(signature)
	return string(encoded), paths, err
}

// exportTargetPackages distinguishes a platform-excluded root from a broken graph.
// Dependency exclusions make the target unsupported; all other errors are fatal,
// even when another package in the same graph is platform-excluded.
func exportTargetPackages(roots []*packages.Package) ([]*packages.Package, bool, error) {
	excluded := make(map[*packages.Package]bool)
	var messages []string
	packages.Visit(roots, nil, func(pkg *packages.Package) {
		for _, err := range pkg.Errors {
			absent := err.Kind == packages.ListError && strings.HasPrefix(err.Msg, "build constraints exclude all Go files in ")
			if err.Kind == packages.ListError && strings.HasPrefix(err.Msg, "no Go files in ") {
				for _, file := range pkg.IgnoredFiles {
					if strings.HasSuffix(file, ".go") {
						absent = true
						break
					}
				}
			}
			if absent {
				excluded[pkg] = true
			} else {
				messages = append(messages, pkg.PkgPath+": "+err.Error())
			}
		}
	})
	if len(messages) > 0 {
		slices.Sort(messages)
		return nil, false, fmt.Errorf("loading export metadata:\n%s", strings.Join(slices.Compact(messages), "\n"))
	}
	var selected []*packages.Package
	for _, pkg := range roots {
		if !excluded[pkg] {
			selected = append(selected, pkg)
		}
	}
	unsupported := false
	packages.Visit(selected, func(pkg *packages.Package) bool {
		if excluded[pkg] {
			unsupported = true
			return false
		}
		return true
	}, nil)
	return selected, unsupported, nil
}

func (t exportTarget) env() []string {
	return append(os.Environ(), "GOOS="+t.GOOS, "GOARCH="+t.GOARCH,
		"CGO_ENABLED=0", "GOWORK=off", "GOFLAGS=",
		// Pin architecture tags throughout discovery, type checking and
		// validation, including overrides persisted with go env -w.
		"GO386=sse2", "GOAMD64=v1", "GOARM=7", "GOARM64=v8.0",
		"GOMIPS=hardfloat", "GOMIPS64=hardfloat", "GOPPC64=power8",
		"GORISCV64=rva20u64")
}
