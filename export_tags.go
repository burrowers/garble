// Copyright (c) 2026, The Garble Authors.
// See LICENSE for licensing information.

package main

import (
	"cmp"
	"fmt"
	"go/build"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"go/version"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
type exportTags struct {
	platforms        []exportTarget
	reserved         map[string]bool
	arches           map[string]bool
	seen             map[string]bool
	custom, external map[string]bool
	guards           map[string]constraint.Expr
	// minRelease is the release number required by the module's go directive.
	// Consumers of the exported module cannot use an older toolchain, so older
	// go1.N release tags are always true.
	minRelease int
}

// exportModuleRelease returns the minimum Go release required by go.mod, or 0
// when the file cannot be read or carries no go directive.
func exportModuleRelease(goMod string) int {
	if goMod == "" {
		return 0
	}
	data, err := os.ReadFile(goMod)
	if err != nil {
		return 0
	}
	mod, err := modfile.ParseLax(goMod, data, nil)
	if err != nil || mod.Go == nil || mod.Go.Version == "" {
		return 0
	}
	lang := "go" + mod.Go.Version
	if !version.IsValid(lang) {
		return 0
	}
	n, _ := exportReleaseNumber(version.Lang(lang))
	return n
}

func newExportTags(pairs []string) (*exportTags, error) {
	reserved := map[string]bool{
		"ignore": true, "unix": true, "cgo": true, "gc": true, "gccgo": true,
		"race": true, "msan": true, "asan": true, "boringcrypto": true,
	}
	tags := &exportTags{
		reserved: reserved, arches: make(map[string]bool), seen: make(map[string]bool),
		custom: make(map[string]bool), external: make(map[string]bool),
		guards: make(map[string]constraint.Expr),
	}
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

	var scanErr error
	packages.Visit(roots, func(pkg *packages.Package) bool {
		if scanErr != nil {
			return false
		}
		local := pkg.Module != nil && modules[pkg.Module.Dir]
		for _, name := range slices.Concat(pkg.GoFiles, pkg.IgnoredFiles, pkg.OtherFiles) {
			if tags.seen[name] || strings.HasSuffix(name, "_test.go") || strings.HasSuffix(name, ".syso") {
				continue
			}
			tags.seen[name] = true
			if err := tags.scan(name, local && strings.HasSuffix(name, ".go")); err != nil {
				scanErr = fmt.Errorf("export: %s: %w", name, err)
				return false
			}
		}
		return true
	}, nil)
	// Another module can distinguish tags that are interchangeable here.
	// Keep those tags independent without introducing dependency-only tags.
	for tag := range tags.custom {
		if tags.external[tag] {
			tags.guards[tag] = &constraint.TagExpr{Tag: tag}
		}
	}
	return scanErr
}

func (tags *exportTags) scan(name string, local bool) error {
	data, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	expr, err := exportFileConstraint(data)
	if !local && err != nil {
		return nil // Leave diagnostics for excluded dependencies to the Go command.
	}
	if err != nil || expr == nil {
		if err == nil && local && exportImportsC(data) {
			return fmt.Errorf("imports \"C\"; cgo is not supported")
		}
		return err
	}
	if local {
		// A constraint no supported target and tag assignment can satisfy is
		// never compiled, so its imports and build-mode tags need no support.
		if !tags.constraintSatisfiable(expr) {
			return nil
		}
		if tag := exportUnsupportedConsumerTag(expr); tag != "" {
			return fmt.Errorf("build tag %q is not supported", tag)
		}
		if exportImportsC(data) {
			return fmt.Errorf("imports \"C\"; cgo is not supported")
		}
	}
	if !local {
		expr.Eval(func(tag string) bool {
			tags.external[tag] = true
			return false
		})
	} else if tags.customExpr(expr) {
		tags.addGuard(expr)
	}
	return nil
}

// exportUnsupportedConsumerTag reports a build-mode tag export cannot reproduce
// for consumers: export fixes CGO_ENABLED=0, cannot select race, msan or asan
// without changing standard-library constraints, cannot choose another
// architecture feature level, and cannot toggle GOEXPERIMENT-dependent tags
// through -tags.
func exportUnsupportedConsumerTag(expr constraint.Expr) string {
	var found string
	var walk func(constraint.Expr)
	walk = func(expr constraint.Expr) {
		switch x := expr.(type) {
		case *constraint.TagExpr:
			if exportUnsupportedTag(x.Tag) && (found == "" || x.Tag < found) {
				found = x.Tag
			}
		case *constraint.NotExpr:
			walk(x.X)
		case *constraint.AndExpr:
			walk(x.X)
			walk(x.Y)
		case *constraint.OrExpr:
			walk(x.X)
			walk(x.Y)
		}
	}
	walk(expr)
	return found
}

func exportUnsupportedTag(tag string) bool {
	if exportFeatureTag(tag) {
		return true
	}
	base, _, _ := strings.Cut(tag, ".")
	switch tag {
	case "cgo", "race", "msan", "asan", "boringcrypto":
		return true
	}
	return base == "goexperiment"
}

// exportUnixOS is the set of GOOS values matched by the unix build tag, as in
// go/build and cmd/dist.
var exportUnixOS = map[string]bool{
	"aix": true, "android": true, "darwin": true, "dragonfly": true,
	"freebsd": true, "hurd": true, "illumos": true, "ios": true,
	"linux": true, "netbsd": true, "openbsd": true, "solaris": true,
}

// exportKnownOS and exportKnownArch are the GOOS and GOARCH names Go
// recognizes, as in go/build, including targets outside the export matrix.
var exportKnownOS = map[string]bool{
	"aix": true, "android": true, "darwin": true, "dragonfly": true,
	"freebsd": true, "hurd": true, "illumos": true, "ios": true,
	"js": true, "linux": true, "nacl": true, "netbsd": true,
	"openbsd": true, "plan9": true, "solaris": true, "wasip1": true,
	"windows": true, "zos": true,
}

var exportKnownArch = map[string]bool{
	"386": true, "amd64": true, "amd64p32": true, "arm": true,
	"armbe": true, "arm64": true, "arm64be": true, "loong64": true,
	"mips": true, "mipsle": true, "mips64": true, "mips64le": true,
	"mips64p32": true, "mips64p32le": true, "ppc": true, "ppc64": true,
	"ppc64le": true, "riscv": true, "riscv64": true, "s390": true,
	"s390x": true, "sparc": true, "sparc64": true, "wasm": true,
}

// exportFixedTag returns the value of tag for target when the Go toolchain
// decides it without -tags or a build-mode environment variable. Platform,
// unix, compiler and ignore tags are fixed; custom, release and consumer mode
// tags are not.
func (tags *exportTags) exportFixedTag(tag string, target exportTarget) (value, fixed bool) {
	switch tag {
	case "linux":
		if target.GOOS == "android" {
			return true, true
		}
	case "solaris":
		if target.GOOS == "illumos" {
			return true, true
		}
	case "darwin":
		if target.GOOS == "ios" {
			return true, true
		}
	case "unix":
		return exportUnixOS[target.GOOS], true
	case "gc":
		return true, true
	case "gccgo":
		return false, true
	case "ignore":
		return false, true
	}
	if tag == target.GOOS {
		return true, true
	}
	if exportKnownOS[tag] {
		return false, true
	}
	if exportKnownArch[tag] {
		return tag == target.GOARCH, true
	}
	return false, false
}

// constraintSatisfiable reports whether some export target and assignment of
// consumer tags can satisfy expr. A file whose constraint is false for every
// such configuration is never compiled, so its build-mode tags and imports
// need no support from export.
func (tags *exportTags) constraintSatisfiable(expr constraint.Expr) bool {
	for _, target := range tags.platforms {
		if tags.targetSatisfies(expr, target) {
			return true
		}
	}
	return false
}

// exportReleaseNumber reports the release number of a go1.N build tag.
// go/build sets release tags cumulatively from go1.1 through the toolchain
// release, so values for go1.M and go1.N with M < N cannot vary independently.
func exportReleaseNumber(tag string) (int, bool) {
	rest, ok := strings.CutPrefix(tag, "go1.")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n < 1 || strconv.Itoa(n) != rest {
		return 0, false
	}
	return n, true
}

func (tags *exportTags) targetSatisfies(expr constraint.Expr, target exportTarget) bool {
	values := make(map[string]bool)
	var releaseTags []string
	expr.Eval(func(tag string) bool {
		if value, fixed := tags.exportFixedTag(tag, target); fixed {
			values[tag] = value
		} else if _, ok := exportReleaseNumber(tag); ok {
			releaseTags = append(releaseTags, tag)
		}
		return false
	})
	// Release tags are a prefix: a toolchain matching go1.N also matches every
	// older release. Try each possible cutoff instead of treating them as
	// independent custom tags.
	slices.SortFunc(releaseTags, func(a, b string) int {
		an, _ := exportReleaseNumber(a)
		bn, _ := exportReleaseNumber(b)
		return cmp.Compare(an, bn)
	})
	releaseTags = slices.Compact(releaseTags)
	// Bound the search per target. If undecided, keep the file so export
	// still diagnoses unsupported modes instead of silently omitting them.
	budget := 1 << 14
	var possible func() bool
	possible = func() bool {
		if budget == 0 {
			return true
		}
		budget--
		value, next := exportTagDecision(expr, values)
		if next == "" {
			return value
		}
		values[next] = false
		if possible() {
			return true
		}
		values[next] = true
		ok := possible()
		delete(values, next)
		return ok
	}
	minTrue := 0
	for _, tag := range releaseTags {
		if n, _ := exportReleaseNumber(tag); n <= tags.minRelease {
			minTrue++
		}
	}
	for trueThrough := minTrue; trueThrough <= len(releaseTags); trueThrough++ {
		for i, tag := range releaseTags {
			values[tag] = i < trueThrough
		}
		if possible() {
			return true
		}
	}
	return false
}

// exportFeatureArches lists the GOARCH names whose build tags include
// feature-level tags such as amd64.v3 or arm64.v9.0. Export pins one level per
// architecture, so a file guarded by another level is never selected for any
// target while the consumer may build at that level.
var exportFeatureArches = map[string]bool{
	"386": true, "amd64": true, "arm": true, "arm64": true,
	"mips": true, "mipsle": true, "mips64": true, "mips64le": true,
	"ppc64": true, "ppc64le": true, "riscv64": true, "wasm": true,
}

// exportBaselineFeatureTags lists the feature tags that every valid value of
// their architecture's feature setting enables. Consumers may choose a higher
// level, but these tags stay true, so export's fixed level selects the same
// files as the consumer.
var exportBaselineFeatureTags = map[string]bool{
	"amd64.v1":         true,
	"arm.5":            true,
	"arm64.v8.0":       true,
	"ppc64.power8":     true,
	"ppc64le.power8":   true,
	"riscv64.rva20u64": true,
	"wasm.satconv":     true,
	"wasm.signext":     true,
}

// exportFeatureTag reports whether tag is an architecture feature-level tag
// whose value can differ between an export target and the consumer's setting.
// Every other tag, including an unknown future level, is rejected so a file
// cannot silently fall out of the exported tree.
func exportFeatureTag(tag string) bool {
	base, _, ok := strings.Cut(tag, ".")
	if !ok || !exportFeatureArches[base] {
		return false
	}
	return !exportBaselineFeatureTags[tag]
}

// exportImportsC reports whether a local Go file imports "C". Such files stay
// ignored under CGO_ENABLED=0 instead of reaching the cgo check on loaded packages.
func exportImportsC(data []byte) bool {
	file, err := parser.ParseFile(token.NewFileSet(), "", data, parser.ImportsOnly)
	if err != nil {
		return false
	}
	for _, spec := range file.Imports {
		if path, err := strconv.Unquote(spec.Path.Value); err == nil && path == "C" {
			return true
		}
	}
	return false
}

// Extract maximal custom-only subexpressions, leaving platform and
// toolchain decisions to go list. For linux && (a || b), keep a || b.
func (tags *exportTags) customExpr(expr constraint.Expr) bool {
	var left, right constraint.Expr
	switch x := expr.(type) {
	case *constraint.TagExpr:
		base, _, _ := strings.Cut(x.Tag, ".")
		if tags.reserved[x.Tag] || tags.arches[base] || version.IsValid(x.Tag) || base == "goexperiment" {
			return false
		}
		tags.custom[x.Tag] = true
		return true
	case *constraint.NotExpr:
		return tags.customExpr(x.X)
	case *constraint.AndExpr:
		left, right = x.X, x.Y
	case *constraint.OrExpr:
		left, right = x.X, x.Y
	}
	l, r := tags.customExpr(left), tags.customExpr(right)
	if l && r {
		return true
	}
	if l {
		tags.addGuard(left)
	}
	if r {
		tags.addGuard(right)
	}
	return false
}

func (tags *exportTags) addGuard(expr constraint.Expr) {
	if neg, ok := expr.(*constraint.NotExpr); ok {
		expr = neg.X
	}
	tags.guards[expr.String()] = expr
}

// exportTagDecision returns a constraint's value, or a tag still needed to
// decide it. A known false operand settles an AND, a known true settles an OR.
func exportTagDecision(expr constraint.Expr, values map[string]bool) (bool, string) {
	switch x := expr.(type) {
	case *constraint.TagExpr:
		if v, ok := values[x.Tag]; ok {
			return v, ""
		}
		return false, x.Tag
	case *constraint.NotExpr:
		v, next := exportTagDecision(x.X, values)
		return !v, next
	case *constraint.AndExpr:
		return exportBinaryDecision(x.X, x.Y, false, values)
	case *constraint.OrExpr:
		return exportBinaryDecision(x.X, x.Y, true, values)
	default:
		panic("unknown build constraint")
	}
}

func exportBinaryDecision(x, y constraint.Expr, decisive bool, values map[string]bool) (bool, string) {
	left, next := exportTagDecision(x, values)
	if next == "" && left == decisive {
		return left, ""
	}
	right, other := exportTagDecision(y, values)
	if next == "" || (other == "" && right == decisive) {
		return right, other
	}
	return false, next
}

// Build expressions cannot contain commas, so the existing comma-separated
// target key can also represent a set of satisfied expressions.
func exportGuardKey(flags string, guards map[string]constraint.Expr) string {
	active := strings.Split(flags, ",")
	var keys []string
	for key, expr := range guards {
		if expr.Eval(func(tag string) bool { return slices.Contains(active, tag) }) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return strings.Join(keys, ",")
}

// Visit one representative for each distinct set of satisfied constraints.
// For example, a || b || c needs only the default build and one tagged build.
func (tags *exportTags) targets(yield func(exportTarget) bool) {
	loaded := make(map[string]bool)
	for {
		keys := slices.Sorted(maps.Keys(tags.guards))
		seen := make(map[string]bool)
		for flags := range loaded {
			seen[exportGuardKey(flags, tags.guards)] = true
		}
		values := make(map[string]bool)
		stopped := false
		var walk func() bool
		walk = func() bool {
			var satisfied []string
			for _, key := range keys {
				v, next := exportTagDecision(tags.guards[key], values)
				if next != "" {
					values[next] = false
					if !walk() {
						return false
					}
					values[next] = true
					if !walk() {
						return false
					}
					delete(values, next)
					return true
				}
				if v {
					satisfied = append(satisfied, key)
				}
			}
			key := strings.Join(satisfied, ",")
			if seen[key] {
				return true
			}
			seen[key] = true
			var active []string
			for name, on := range values {
				if on {
					active = append(active, name)
				}
			}
			slices.Sort(active)
			flags := strings.Join(active, ",")
			loaded[flags] = true
			for _, target := range tags.platforms {
				target.Tags = flags
				if !yield(target) {
					stopped = true
					return false
				}
			}
			return len(keys) == len(tags.guards)
		}
		// Tagged imports can add new constraints. Refine the partition
		// and reuse any representatives that were already loaded.
		if walk() || stopped {
			return
		}
	}
}
