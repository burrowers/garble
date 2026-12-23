// Copyright (c) 2026, The Garble Authors.
// See LICENSE for licensing information.

package main

import (
	"fmt"
	"go/constant"
	"go/token"
	"go/types"
	"iter"
	"strings"

	"golang.org/x/tools/go/packages"
)

func (e *sourceExporter) checkAPI(dir string, build exportLoadedBuild) error {
	// Load internal packages from source too, so both sides see the same
	// details of any internal types exposed by a public signature.
	var paths []string
	for _, pkg := range build.packages {
		paths = append(paths, e.paths[pkg.PkgPath])
	}
	target := build.targets[0]
	pkgs, err := packages.Load(&packages.Config{
		Dir: dir, Env: target.env(), BuildFlags: target.buildFlags(),
		Mode: packages.LoadTypes | packages.NeedSyntax,
	}, paths...)
	if err != nil {
		return err
	}
	if err := exportPackageErrors(pkgs); err != nil {
		return err
	}
	staged := make(map[string]*types.Package)
	for _, pkg := range pkgs {
		staged[pkg.PkgPath] = pkg.Types
	}
	c := apiComparison{plan: e, seen: make(map[[2]*types.Named]bool)}
	for _, pkg := range build.packages {
		if strings.Contains(strings.TrimPrefix(pkg.PkgPath, e.module)+"/", "/internal/") {
			continue
		}
		if err := c.compare(pkg.Types, staged[pkg.PkgPath]); err != nil {
			return err
		}
	}
	return nil
}

// The two loads have distinct type identities. Match named types by their
// planned paths and names, following even private types reachable from the API.
type apiComparison struct {
	plan *sourceExporter
	seen map[[2]*types.Named]bool
}

func (c *apiComparison) compare(a, b *types.Package) error {
	if b == nil || a.Name() != b.Name() {
		return fmt.Errorf("missing or renamed package %s", a.Path())
	}
	for _, name := range a.Scope().Names() {
		if !token.IsExported(name) {
			continue
		}
		x, y := a.Scope().Lookup(name), b.Scope().Lookup(name)
		if y == nil {
			return fmt.Errorf("missing %s.%s", a.Path(), name)
		}
		if !c.sameObject(x, y) {
			return fmt.Errorf("changed %s.%s", a.Path(), name)
		}
	}
	for _, name := range b.Scope().Names() {
		if token.IsExported(name) && a.Scope().Lookup(name) == nil {
			return fmt.Errorf("unexpected %s.%s", a.Path(), name)
		}
	}
	return nil
}

func (c *apiComparison) sameObject(a, b types.Object) bool {
	switch a := a.(type) {
	case *types.Const:
		v, ok := b.(*types.Const)
		if !ok || a.Val().Kind() != v.Val().Kind() || !constant.Compare(a.Val(), token.EQL, v.Val()) {
			return false
		}
	case *types.TypeName:
		v, ok := b.(*types.TypeName)
		if !ok || a.IsAlias() != v.IsAlias() {
			return false
		}
		if a.IsAlias() && !c.params(a.Type().(*types.Alias).TypeParams(), v.Type().(*types.Alias).TypeParams()) {
			return false
		}
	case *types.Var:
		if _, ok := b.(*types.Var); !ok {
			return false
		}
	case *types.Func:
		if _, ok := b.(*types.Func); !ok {
			return false
		}
	}
	return c.same(a.Type(), b.Type())
}

func (c *apiComparison) params(a, b *types.TypeParamList) bool {
	if a.Len() != b.Len() {
		return false
	}
	for i := range a.Len() {
		if !c.same(a.At(i).Constraint(), b.At(i).Constraint()) {
			return false
		}
	}
	return true
}

func (c *apiComparison) methods(a, b iter.Seq[*types.Func], iface bool) bool {
	got := make(map[string]*types.Func)
	for m := range b {
		if iface || m.Exported() {
			got[m.Name()] = m
		}
	}
	for m := range a {
		if !iface && !m.Exported() {
			continue
		}
		name := m.Name()
		if renamed := c.plan.name(m); renamed != "" {
			name = renamed
		}
		n := got[name]
		if n == nil || !c.same(m.Type(), n.Type()) {
			return false
		}
		delete(got, name)
	}
	return len(got) == 0
}

func (c *apiComparison) same(a, b types.Type) bool {
	b = types.Unalias(b)
	switch a := types.Unalias(a).(type) {
	case *types.Named:
		v, ok := b.(*types.Named)
		if !ok || a.TypeArgs().Len() != v.TypeArgs().Len() {
			return false
		}
		for i := range a.TypeArgs().Len() {
			if !c.same(a.TypeArgs().At(i), v.TypeArgs().At(i)) {
				return false
			}
		}
		a, v = a.Origin(), v.Origin()
		if a.Obj().Pkg() == nil || v.Obj().Pkg() == nil {
			return a == v
		}
		path, local := c.plan.paths[a.Obj().Pkg().Path()]
		if !local {
			return exportTypeIdentity(a.Obj()) == exportTypeIdentity(v.Obj())
		}
		name := a.Obj().Name()
		if renamed := c.plan.name(a.Obj()); renamed != "" {
			name = renamed
		}
		if path != v.Obj().Pkg().Path() || name != v.Obj().Name() {
			return false
		}
		key := [2]*types.Named{a, v}
		if c.seen[key] {
			return true
		}
		c.seen[key] = true
		return c.params(a.TypeParams(), v.TypeParams()) && c.same(a.Underlying(), v.Underlying()) &&
			c.methods(a.Methods(), v.Methods(), false)
	case *types.TypeParam:
		v, ok := b.(*types.TypeParam)
		return ok && a.Index() == v.Index()
	case *types.Signature:
		v, ok := b.(*types.Signature)
		if !ok || a.Variadic() != v.Variadic() || !c.params(a.TypeParams(), v.TypeParams()) {
			return false
		}
		if a.Recv() != nil && v.Recv() != nil {
			_, ap := a.Recv().Type().(*types.Pointer)
			_, bp := v.Recv().Type().(*types.Pointer)
			if ap != bp {
				return false
			}
		}
		return c.same(a.Params(), v.Params()) && c.same(a.Results(), v.Results())
	case *types.Tuple:
		v, ok := b.(*types.Tuple)
		if !ok || a.Len() != v.Len() {
			return false
		}
		for i := range a.Len() {
			if !c.same(a.At(i).Type(), v.At(i).Type()) {
				return false
			}
		}
		return true
	case *types.Struct:
		v, ok := b.(*types.Struct)
		if !ok || a.NumFields() != v.NumFields() {
			return false
		}
		for i := range a.NumFields() {
			x := a.Field(i)
			y := v.Field(i)
			if x.Exported() != y.Exported() || x.Exported() && x.Name() != y.Name() ||
				x.Embedded() != y.Embedded() || a.Tag(i) != v.Tag(i) || !c.same(x.Type(), y.Type()) {
				return false
			}
		}
		return true
	case *types.Interface:
		v, ok := b.(*types.Interface)
		if !ok || a.NumEmbeddeds() != v.NumEmbeddeds() {
			return false
		}
		for i := range a.NumEmbeddeds() {
			if !c.same(a.EmbeddedType(i), v.EmbeddedType(i)) {
				return false
			}
		}
		return c.methods(a.ExplicitMethods(), v.ExplicitMethods(), true)
	case *types.Union:
		v, ok := b.(*types.Union)
		if !ok || a.Len() != v.Len() {
			return false
		}
		for i := range a.Len() {
			if a.Term(i).Tilde() != v.Term(i).Tilde() || !c.same(a.Term(i).Type(), v.Term(i).Type()) {
				return false
			}
		}
		return true
	case *types.Pointer:
		v, ok := b.(*types.Pointer)
		return ok && c.same(a.Elem(), v.Elem())
	case *types.Slice:
		v, ok := b.(*types.Slice)
		return ok && c.same(a.Elem(), v.Elem())
	case *types.Array:
		v, ok := b.(*types.Array)
		return ok && a.Len() == v.Len() && c.same(a.Elem(), v.Elem())
	case *types.Map:
		v, ok := b.(*types.Map)
		return ok && c.same(a.Key(), v.Key()) && c.same(a.Elem(), v.Elem())
	case *types.Chan:
		v, ok := b.(*types.Chan)
		return ok && a.Dir() == v.Dir() && c.same(a.Elem(), v.Elem())
	default:
		return types.Identical(a, b)
	}
}
