// Copyright (c) 2020, The Garble Authors.
// See LICENSE for licensing information.

package literals

import (
	"go/ast"
	"go/types"
	mathrand "math/rand"
)

// GeneratedPredeclared reports whether name is a predeclared identifier that
// the literal decoders generated in this package reference unqualified. Keep
// this list in sync with the ASTs built in obfuscators.go, seed.go, split.go,
// swap.go, shuffle.go, shared.go, literals.go and asthelper.ByteSliceType.
func GeneratedPredeclared(name string) bool {
	switch name {
	case "byte", "int", "string", "uint8", "uint16", "uint32", "uint64", "len", "make":
		return true
	default:
		return false
	}
}

// renameShadowedImports gives a fresh spelling to each file-scope import
// binding whose name is a predeclared identifier referenced by generated
// decoder code. An explicit alias or a package whose own name is such an
// identifier is left unchanged by name obfuscation, so decoders appended to
// that file would resolve the predeclared name to the imported package and
// fail to type-check. The binding's uses in the file are updated with it.
func renameShadowedImports(file *ast.File, info *types.Info, rand *mathrand.Rand, nameFunc NameProviderFunc) {
	if info == nil || len(file.Imports) == 0 {
		return
	}
	renamed := make(map[*types.PkgName]string)
	for _, imp := range file.Imports {
		pkgName := info.PkgNameOf(imp)
		if pkgName == nil || !GeneratedPredeclared(pkgName.Name()) {
			continue
		}
		newName := nameFunc(rand, "import_"+pkgName.Name())
		renamed[pkgName] = newName
		if imp.Name != nil {
			imp.Name.Name = newName
			continue
		}
		// An unnamed import gets an explicit alias so PkgNameOf keeps
		// resolving this binding through Defs.
		nameIdent := &ast.Ident{NamePos: imp.Path.ValuePos, Name: newName}
		imp.Name = nameIdent
		info.Defs[nameIdent] = pkgName
	}
	if len(renamed) == 0 {
		return
	}
	ast.Inspect(file, func(node ast.Node) bool {
		id, ok := node.(*ast.Ident)
		if !ok {
			return true
		}
		if pkgName, ok := info.Uses[id].(*types.PkgName); ok {
			if newName, ok := renamed[pkgName]; ok {
				id.Name = newName
			}
		}
		return true
	})
}
