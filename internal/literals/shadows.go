// Copyright (c) 2020, The Garble Authors.
// See LICENSE for licensing information.

package literals

import (
	"go/ast"
	"go/token"
	"go/types"
)

// shadowScopes records the objects visible by lexical name where a literal
// conversion may be inserted. Garble hashes every object in one package from
// its original spelling, so a function-local declaration and a package-level
// named type that share a spelling also share their obfuscated spelling.
// Naming the type at a position where such a declaration is in scope therefore
// resolves to the declaration after renaming, even though the original source
// never named the type there.
type shadowScopes struct {
	file *ast.File
	info *types.Info
	// built is set after the first query; most files never need this analysis.
	built bool
	// fileNames holds file-scope import bindings, which shadow package-level
	// declarations of the same name in this file.
	fileNames map[string]map[types.Object]bool
	scopes    []objectScope
}

type objectScope struct {
	start, end token.Pos
	names      map[string]map[types.Object]bool
}

func addScopeObject(names map[string]map[types.Object]bool, name string, obj types.Object) {
	objs := names[name]
	if objs == nil {
		objs = make(map[types.Object]bool)
		names[name] = objs
	}
	objs[obj] = true
}

func newShadowScopes(file *ast.File, info *types.Info) *shadowScopes {
	if file == nil || info == nil {
		return nil
	}
	return &shadowScopes{file: file, info: info}
}

func (s *shadowScopes) build() {
	s.built = true
	info := s.info
	s.fileNames = make(map[string]map[types.Object]bool)
	for _, imp := range s.file.Imports {
		if pkgName := info.PkgNameOf(imp); pkgName != nil {
			addScopeObject(s.fileNames, pkgName.Name(), pkgName)
		}
	}
	ast.Inspect(s.file, func(node ast.Node) bool {
		switch node.(type) {
		case *ast.FuncDecl, *ast.FuncLit:
		default:
			return true
		}
		scope := objectScope{
			start: node.Pos(),
			end:   node.End(),
			names: make(map[string]map[types.Object]bool),
		}
		ast.Inspect(node, func(inner ast.Node) bool {
			ident, ok := inner.(*ast.Ident)
			if !ok {
				return true
			}
			obj := info.Defs[ident]
			if obj == nil {
				obj = info.Uses[ident]
			}
			if obj == nil {
				return true
			}
			// Labels have their own namespace and cannot shadow a type name.
			if _, isLabel := obj.(*types.Label); isLabel {
				return true
			}
			addScopeObject(scope.names, ident.Name, obj)
			return true
		})
		s.scopes = append(s.scopes, scope)
		return true
	})
}

// shadowed reports whether any identifier that typeExpr resolves lexically at
// pos names a declaration other than the object the converted type uses.
func (s *shadowScopes) shadowed(pos token.Pos, typeExpr ast.Expr) bool {
	if s == nil || typeExpr == nil {
		return false
	}
	if !s.built {
		s.build()
	}
	shadowed := false
	eachLexicalIdent(typeExpr, func(ident *ast.Ident) {
		if shadowed {
			return
		}
		expected := s.info.Uses[ident]
		if expected == nil {
			expected = types.Universe.Lookup(ident.Name)
		}
		if expected == nil {
			return
		}
		for obj := range s.fileNames[ident.Name] {
			if obj != expected {
				shadowed = true
				return
			}
		}
		for i := range s.scopes {
			scope := &s.scopes[i]
			if pos < scope.start || pos > scope.end {
				continue
			}
			for obj := range scope.names[ident.Name] {
				if obj != expected {
					shadowed = true
					return
				}
			}
		}
	})
	return shadowed
}

// eachLexicalIdent visits identifiers an expression resolves through the
// package or file scope. A selector's selected name is not resolved lexically,
// so only its left side is visited.
func eachLexicalIdent(expr ast.Expr, visit func(*ast.Ident)) {
	switch expr := expr.(type) {
	case *ast.Ident:
		visit(expr)
	case *ast.SelectorExpr:
		eachLexicalIdent(expr.X, visit)
	case *ast.ParenExpr:
		eachLexicalIdent(expr.X, visit)
	case *ast.StarExpr:
		eachLexicalIdent(expr.X, visit)
	case *ast.Ellipsis:
		if expr.Elt != nil {
			eachLexicalIdent(expr.Elt, visit)
		}
	case *ast.ArrayType:
		if expr.Len != nil {
			eachLexicalIdent(expr.Len, visit)
		}
		eachLexicalIdent(expr.Elt, visit)
	case *ast.MapType:
		eachLexicalIdent(expr.Key, visit)
		eachLexicalIdent(expr.Value, visit)
	case *ast.ChanType:
		eachLexicalIdent(expr.Value, visit)
	case *ast.IndexExpr:
		eachLexicalIdent(expr.X, visit)
		eachLexicalIdent(expr.Index, visit)
	case *ast.IndexListExpr:
		eachLexicalIdent(expr.X, visit)
		for _, index := range expr.Indices {
			eachLexicalIdent(index, visit)
		}
	case *ast.FuncType:
		eachFieldListIdents(expr.Params, visit)
		eachFieldListIdents(expr.Results, visit)
	}
}

func eachFieldListIdents(list *ast.FieldList, visit func(*ast.Ident)) {
	if list == nil {
		return
	}
	for _, field := range list.List {
		eachLexicalIdent(field.Type, visit)
	}
}
