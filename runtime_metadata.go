package main

import (
	"go/ast"
	"go/token"
	"slices"
	"strconv"
	"strings"
)

// transformRuntimeMetadataNames keeps runtime consumers in step with the
// linker's hashed function metadata. Package prefixes still carry runtime
// classification, but these declarations no longer need plaintext names.
// Rewrite before type checking so constant references and folded expressions
// use the same spelling as the source, including during literal obfuscation.
func transformRuntimeMetadataNames(lpkg *listedPackage, file *ast.File) {
	consumer := lpkg.baseImportPath()
	if consumer == "net/http" {
		// Limit these literals to their standard library consumers. The same
		// text elsewhere can be ordinary program data.
		rewriteNetHTTPSelfFramePrefix(lpkg, file)
		rewriteHTTP2RoundTripperCheck(file)
		return
	}
	var root ast.Node = file
	switch consumer {
	case "runtime", "runtime/pprof", "testing":
	case "reflect":
		body := topLevelFuncBody(file, "valueMethodName")
		if body == nil {
			return
		}
		root = body
	default:
		return
	}
	ast.Inspect(root, func(node ast.Node) bool {
		literal, ok := node.(*ast.BasicLit)
		if !ok || literal.Kind != token.STRING {
			return true
		}
		value, err := strconv.Unquote(literal.Value)
		if err != nil {
			panic(err)
		}
		switch consumer {
		case "testing":
			if value != "runtime.gopanic" {
				return true
			}
		case "reflect":
			if value != "reflect.Value." {
				return true
			}
			value = strings.TrimSuffix(value, ".")
		default:
			switch value {
			case "runtime.goexit", "runtime.gopanic", "reflect.makeFuncStub", "reflect.methodValueCall":
			default:
				return true
			}
		}
		path, name, _ := strings.Cut(value, ".")
		pkg, _ := sharedCache.ListedPackages.get(path)
		if pkg == nil {
			panic("runtime metadata package not listed: " + path)
		}
		value = path + "." + obfuscatedPackageObjectName(pkg, name)
		if consumer == "reflect" {
			value += "."
		}
		literal.Value = strconv.Quote(value)
		return true
	})
}

func topLevelFuncBody(file *ast.File, name string) *ast.BlockStmt {
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == name && fn.Body != nil {
			return fn.Body
		}
	}
	return nil
}

// rewriteNetHTTPSelfFramePrefix makes relevantCaller's frame filter use the
// package's obfuscated import path.
func rewriteNetHTTPSelfFramePrefix(lpkg *listedPackage, file *ast.File) {
	body := topLevelFuncBody(file, "relevantCaller")
	if body == nil {
		return
	}
	ast.Inspect(body, func(node ast.Node) bool {
		literal, ok := node.(*ast.BasicLit)
		if !ok || literal.Kind != token.STRING {
			return true
		}
		value, err := strconv.Unquote(literal.Value)
		if err != nil {
			panic(err)
		}
		if value == "net/http." {
			literal.Value = strconv.Quote(lpkg.obfuscatedImportPath() + ".")
		}
		return true
	})
}

// rewriteHTTP2RoundTripperCheck keeps knownRoundTripperImpl's heuristic
// working when the http2 package or its Transport type name is obfuscated.
// The reflection name table restores the type name but not the package
// qualifier, so the comparison literal has to name every obfuscated package
// named http2 in the build.
func rewriteHTTP2RoundTripperCheck(file *ast.File) {
	body := topLevelFuncBody(file, "knownRoundTripperImpl")
	if body == nil || sharedCache == nil || sharedCache.ListedPackages == nil {
		return
	}
	var names []string
	seen := make(map[string]bool)
	for _, pkg := range sharedCache.ListedPackages.all() {
		if pkg.Name != "http2" || !pkg.toObfuscate() {
			continue
		}
		name := pkg.obfuscatedPackageName()
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return
	}
	slices.Sort(names)
	const plain = "*http2.Transport"
	ast.Inspect(body, func(node ast.Node) bool {
		ifStmt, ok := node.(*ast.IfStmt)
		if !ok || ifStmt.Init != nil {
			return true
		}
		eq, ok := ifStmt.Cond.(*ast.BinaryExpr)
		if !ok || eq.Op != token.EQL {
			return true
		}
		literal, ok := eq.X.(*ast.BasicLit)
		expr := eq.Y
		if !ok || literal.Kind != token.STRING {
			literal, ok = eq.Y.(*ast.BasicLit)
			expr = eq.X
		}
		if !ok || literal.Kind != token.STRING {
			return true
		}
		value, err := strconv.Unquote(literal.Value)
		if err != nil || value != plain {
			return true
		}
		if len(names) == 1 {
			literal.Value = strconv.Quote("*" + names[0] + ".Transport")
			return false
		}
		// Bind the type string once so the condition names each obfuscated
		// package without repeating the reflect call.
		identName := "_garbleRoundTripperType"
		var cond ast.Expr
		for _, name := range names {
			cmp := &ast.BinaryExpr{
				X:  &ast.Ident{Name: identName},
				Op: token.EQL,
				Y:  &ast.BasicLit{Kind: token.STRING, Value: strconv.Quote("*" + name + ".Transport")},
			}
			if cond == nil {
				cond = cmp
			} else {
				cond = &ast.BinaryExpr{X: cond, Op: token.LOR, Y: cmp}
			}
		}
		ifStmt.Init = &ast.AssignStmt{
			Lhs: []ast.Expr{&ast.Ident{Name: identName}},
			Tok: token.DEFINE,
			Rhs: []ast.Expr{expr},
		}
		ifStmt.Cond = cond
		return false
	})
}
