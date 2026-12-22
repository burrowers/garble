// Copyright (c) 2026, The Garble Authors.
// See LICENSE for licensing information.

package main

import (
	"fmt"
	"go/build"
	"go/version"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/tools/go/packages"
)

// A wildcard normally omits directories with no active Go files. Ask the Go
// command's module pattern matcher to consider all tags, as in go mod tidy.
// Local directory patterns use a different matcher, so resolve them relative
// to the module first. Only use this pass to find constraints, never to build.
func exportPatternRoots(patterns []string, goMod string, env []string) ([]*packages.Package, error) {
	var wildcards []string
	for _, pattern := range patterns {
		if !strings.Contains(pattern, "...") {
			continue
		}
		if build.IsLocalImport(filepath.ToSlash(pattern)) {
			// Keep the literal "..." suffix when resolving Windows paths.
			dir, err := os.Getwd()
			if err != nil {
				return nil, err
			}
			pattern = filepath.Join(dir, pattern)
		}
		if filepath.IsAbs(pattern) {
			data, err := os.ReadFile(goMod)
			if err != nil {
				return nil, err
			}
			rel, err := filepath.Rel(filepath.Dir(goMod), pattern)
			if err != nil || !filepath.IsLocal(rel) {
				continue
			}
			pattern = modfile.ModulePath(data) + "/" + filepath.ToSlash(rel)
		}
		wildcards = append(wildcards, pattern)
	}
	if len(wildcards) == 0 {
		return nil, nil
	}
	return packages.Load(&packages.Config{
		Mode: packages.NeedFiles | packages.NeedModule,
		Env:  env, BuildFlags: []string{"-tags=*"},
	}, wildcards...)
}

// exportTags grows as tagged imports reveal more packages in the module.
// Append new tags as higher bits so we also visit combinations with earlier
// tags, without keeping a queue of every possible subset.
type exportTags struct {
	platforms []exportTarget
	reserved  map[string]bool
	arches    map[string]bool
	seen      map[string]bool
	names     []string
}

func newExportTags(pairs []string) (*exportTags, error) {
	reserved := map[string]bool{
		"ignore": true, "unix": true, "cgo": true, "gc": true, "gccgo": true,
		"race": true, "msan": true, "asan": true, "boringcrypto": true,
	}
	tags := &exportTags{reserved: reserved, arches: make(map[string]bool), seen: make(map[string]bool)}
	for _, pair := range pairs {
		goos, goarch, ok := strings.Cut(pair, "/")
		if !ok || goos == "" || goarch == "" || strings.Contains(goarch, "/") {
			return nil, fmt.Errorf("export: invalid go tool dist target %q", pair)
		}
		tags.platforms = append(tags.platforms, exportTarget{GOOS: goos, GOARCH: goarch})
		reserved[goos], reserved[goarch] = true, true
		tags.arches[goarch] = true
	}
	return tags, nil
}

func (tags *exportTags) discover(roots []*packages.Package) error {
	modules := make(map[string]bool)
	for _, root := range roots {
		if root.Module != nil {
			modules[root.Module.Dir] = true
		}
	}
	found := make(map[string]bool)
	var scanErr error
	packages.Visit(roots, func(pkg *packages.Package) bool {
		if scanErr != nil || pkg.Module == nil || !modules[pkg.Module.Dir] {
			return false
		}
		for _, name := range slices.Concat(pkg.GoFiles, pkg.IgnoredFiles) {
			if tags.seen[name] || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			tags.seen[name] = true
			if err := tags.scan(name, found); err != nil {
				scanErr = fmt.Errorf("export: %s: %w", name, err)
				return false
			}
		}
		return true
	}, nil)
	for _, tag := range slices.Sorted(maps.Keys(found)) {
		if !slices.Contains(tags.names, tag) {
			tags.names = append(tags.names, tag)
		}
	}
	return scanErr
}

func (tags *exportTags) scan(name string, found map[string]bool) error {
	data, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	expr, err := exportFileConstraint(data)
	if err != nil || expr == nil {
		return err
	}
	// Eval visits every tag, even on the short-circuited side of && and ||.
	expr.Eval(func(tag string) bool {
		base, _, _ := strings.Cut(tag, ".")
		if !tags.reserved[tag] && !tags.arches[base] && !version.IsValid(tag) && base != "goexperiment" {
			found[tag] = true
		}
		return false
	})
	return nil
}

func (tags *exportTags) targets(yield func(exportTarget) bool) {
	var enabled []bool
	for {
		var active []string
		for i, on := range enabled {
			if on {
				active = append(active, tags.names[i])
			}
		}
		flags := strings.Join(active, ",")
		for _, target := range tags.platforms {
			target.Tags = flags
			if !yield(target) {
				return
			}
		}
		// Loading any of these targets may have extended tags.names.
		i := 0
		for i < len(enabled) && enabled[i] {
			enabled[i] = false
			i++
		}
		if i == len(tags.names) {
			return
		}
		if i == len(enabled) {
			enabled = append(enabled, true)
		} else {
			enabled[i] = true
		}
	}
}
