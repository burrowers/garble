// Copyright (c) 2026, The Garble Authors.
// See LICENSE for licensing information.

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/build/constraint"
	"go/printer"
	"go/scanner"
	"go/token"
	"go/types"
	mathrand "math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/tools/go/packages"
	"mvdan.cc/garble/internal/literals"
)

func commandExport(args []string) error {
	flags := flag.NewFlagSet("export", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	flags.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: garble [garble flags] export directory packages")
		fmt.Fprintln(os.Stderr, "\nExport a pure-Go library for all supported platforms and custom build tags.")
	}
	if err := flags.Parse(args); err != nil {
		return errJustExit(2)
	}
	if flags.NArg() < 2 {
		flags.Usage()
		return errJustExit(2)
	}
	if flagTiny || flagDebugDir != "" || flagControlFlow {
		return fmt.Errorf("export does not support -tiny, -debugdir or experimental control flow")
	}
	if os.Getenv("GOFLAGS") != "" {
		return fmt.Errorf("export requires an empty GOFLAGS")
	}
	out, err := filepath.Abs(flags.Arg(0))
	if err != nil {
		return err
	}
	if _, err := os.Lstat(out); err == nil {
		return fmt.Errorf("export destination already exists: %s", out)
	} else if !os.IsNotExist(err) {
		return err
	}
	if flagWordList != "" {
		data, err := os.ReadFile(flagWordList)
		if err != nil {
			return err
		}
		words, count, err := parseWordList(string(data))
		if err != nil {
			return err
		}
		sharedCache = &sharedCacheType{Words: words, WordCount: count}
	}
	module, builds, plan, err := loadExportPlan(flags.Args()[1:])
	if err != nil {
		return err
	}
	goMod, err := os.ReadFile(module.GoMod)
	if err != nil {
		return err
	}
	parsedMod, err := modfile.Parse(module.GoMod, goMod, nil)
	if err != nil {
		return err
	}
	for _, replace := range parsedMod.Replace {
		if replace.New.Version == "" {
			return fmt.Errorf("export does not support local module replacements: %s", replace.Old.Path)
		}
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o777); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(filepath.Dir(out), ".export-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	moduleDir := filepath.Join(stage, filepath.FromSlash(module.Path))
	if err := os.MkdirAll(moduleDir, 0o777); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(moduleDir, "go.mod"), goMod, 0o666); err != nil {
		return err
	}
	if data, err := os.ReadFile(filepath.Join(module.Dir, "go.sum")); err == nil {
		if err := os.WriteFile(filepath.Join(moduleDir, "go.sum"), data, 0o666); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := writeExportBuilds(stage, module, builds, plan); err != nil {
		return err
	}
	for _, build := range builds {
		target := build.targets[0]
		cmd := exec.Command("go", append(append([]string{"build"}, target.buildFlags()...), "./...")...)
		cmd.Dir = moduleDir
		cmd.Env = target.env()
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("building exported source for %s: %w", target, err)
		}
		if err := plan.checkAPI(moduleDir, build); err != nil {
			return fmt.Errorf("checking exported API for %s: %w", target, err)
		}
	}
	// Never merge with or overwrite a tree created while the export was running.
	if _, err := os.Lstat(out); err == nil {
		return fmt.Errorf("export destination already exists: %s", out)
	} else if !os.IsNotExist(err) {
		return err
	}
	return os.Rename(stage, out)
}

func exportPackageErrors(pkgs []*packages.Package) error {
	var messages []string
	packages.Visit(pkgs, nil, func(pkg *packages.Package) {
		for _, err := range pkg.Errors {
			messages = append(messages, err.Error())
		}
	})
	if len(messages) == 0 {
		return nil
	}
	slices.Sort(messages)
	return fmt.Errorf("loading export packages:\n%s", strings.Join(slices.Compact(messages), "\n"))
}

type sourceExporter struct {
	fieldNames map[*types.Var]string
	module     string
	moduleDir  string
	paths      map[string]string
	embedded   map[string]bool
	sources    map[string]bool
	targets    []exportTarget
}

// privatePackage reports whether an exported module package lies behind an
// internal boundary, where every identifier including its declared package
// name is private. Public module packages keep their names as API.
func (e *sourceExporter) privatePackage(pkgPath string) bool {
	if _, ok := e.paths[pkgPath]; !ok {
		return false
	}
	rel := strings.TrimPrefix(pkgPath, e.module)
	return strings.Contains(rel+"/", "/internal/")
}

// packageName returns the hashed declared name of a private internal package,
// or "" when the package keeps its declared name.
func (e *sourceExporter) packageName(pkgPath, name string) string {
	if !e.privatePackage(pkgPath) {
		return ""
	}
	return hashWithCustomSalt([]byte("export package "+pkgPath+"|"), name)
}

func (e *sourceExporter) name(obj types.Object) string {
	if obj == nil || obj.Pkg() == nil || obj.Name() == "_" {
		return ""
	}
	pkgPath, name := obj.Pkg().Path(), obj.Name()
	if pn, ok := obj.(*types.PkgName); ok {
		if name == "." {
			return ""
		}
		imported := pn.Imported()
		if imported == nil {
			return ""
		}
		if name == imported.Name() {
			return e.packageName(imported.Path(), name)
		}
		// An explicit import alias is a private binding even when it renames
		// a package whose own name stays public.
		return hashWithCustomSalt([]byte("export import "+imported.Path()+"|"), name)
	}
	if _, ok := e.paths[pkgPath]; !ok {
		return ""
	}
	if fn, ok := obj.(*types.Func); ok {
		if name == "init" && fn.Signature().Recv() == nil {
			return ""
		}
		// Exported methods must still implement untouched, possibly unknown interfaces.
		if fn.Signature().Recv() != nil && obj.Exported() {
			return ""
		}
	}
	if field, ok := obj.(*types.Var); ok && field.IsField() && obj.Exported() {
		if field.Embedded() {
			if named := namedType(field.Type()); named != nil {
				return e.name(named)
			}
			return ""
		}
		return e.fieldNames[field.Origin()]
	}
	if named, ok := obj.(*types.TypeName); ok && e.embedded[exportTypeIdentity(named)] {
		return ""
	}
	rel := strings.TrimPrefix(pkgPath, e.module)
	internal := strings.Contains(rel+"/", "/internal/")
	// A capitalized spelling is part of the public API only for package-level
	// objects; exported fields and methods returned above. Capitalized
	// parameters, results, locals, labels and type parameters are private.
	if obj.Exported() && !internal && obj.Parent() == obj.Pkg().Scope() {
		return ""
	}
	return hashWithCustomSalt([]byte("export object "+pkgPath+"|"), name)
}

// exportPackageDocName rewrites the conventional "Package name" reference in a
// private package's comment so documentation follows the hashed package name.
func exportPackageDocName(text, oldName, newName string) string {
	prefix := "Package " + oldName
	var out strings.Builder
	for {
		i := strings.Index(text, prefix)
		if i < 0 {
			out.WriteString(text)
			return out.String()
		}
		end := i + len(prefix)
		if end < len(text) && isIdentCont(text[end]) {
			out.WriteString(text[:end])
			text = text[end:]
			continue
		}
		out.WriteString(text[:i])
		out.WriteString("Package " + newName)
		text = text[end:]
	}
}

func isIdentCont(b byte) bool {
	return b == '_' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b >= 0x80
}

func (e *sourceExporter) writePackage(root string, pkg *packages.Package) error {
	dir := filepath.Join(root, filepath.FromSlash(e.paths[pkg.PkgPath]))
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return err
	}
	// Literal obfuscation runs over the whole package before any file is
	// written: the generated proxy roots of every file must be declared in the
	// first file, because Go's initialization dependency analysis follows
	// function bodies and a root left in a later file would reorder the
	// initializers of earlier files.
	files := slices.Clone(pkg.Syntax)
	var literalRoots []ast.Decl
	for i, file := range files {
		source, err := os.ReadFile(pkg.CompiledGoFiles[i])
		if err != nil {
			return err
		}
		header, _, err := exportFileHeader(source)
		if err != nil {
			return err
		}
		exportComments(file, pkg.Fset, len(header))
		if flagLiterals {
			seed := sha256.Sum256(append([]byte(pkg.PkgPath+"|"+filepath.Base(pkg.CompiledGoFiles[i])), flagSeed.bytes...))
			rand := mathrand.New(mathrand.NewSource(int64(binary.BigEndian.Uint64(seed[:]))))
			info := portableExportInfo(file, pkg.TypesInfo)
			var roots []ast.Decl
			file, roots, _ = literals.ObfuscateWithGlobalInits(rand, file, info, nil, nil, nil, randomName)
			literalRoots = append(literalRoots, roots...)
			files[i] = file
		}
	}
	if len(files) > 0 {
		literals.InsertRoots(files[0], literalRoots)
	}
	pkgName := e.packageName(pkg.PkgPath, pkg.Name)
	for i, file := range files {
		if pkgName != "" {
			file.Name.Name = pkgName
			// The conventional package doc names the package, which is now
			// the hashed identifier rather than the original private name.
			for _, group := range file.Comments {
				for _, comment := range group.List {
					comment.Text = exportPackageDocName(comment.Text, pkg.Name, pkgName)
				}
			}
		}
		for node := range ast.Preorder(file) {
			id, ok := node.(*ast.Ident)
			if !ok {
				continue
			}
			obj := pkg.TypesInfo.ObjectOf(id)
			if field, ok := obj.(*types.Var); ok && field.Embedded() {
				obj = namedType(field.Type())
			}
			if name := e.name(obj); name != "" {
				id.Name = name
			}
			// Type-switch declarations have one implicit object per case, not one Def.
			if obj == nil && id.Name != "_" {
				if _, defined := pkg.TypesInfo.Defs[id]; defined && id != file.Name {
					id.Name = hashWithCustomSalt([]byte("export object "+pkg.PkgPath+"|"), id.Name)
				}
			}
		}
		for _, imp := range file.Imports {
			oldPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return err
			}
			if newPath, ok := e.paths[oldPath]; ok && newPath != oldPath {
				if imp.Name == nil {
					name := pkg.TypesInfo.PkgNameOf(imp).Name()
					if newName := e.packageName(oldPath, name); newName != "" {
						name = newName
					}
					imp.Name = ast.NewIdent(name)
				}
				imp.Path.Value = strconv.Quote(newPath)
			}
		}
		// go/printer promotes even misplaced legacy tags. Shield their '+' byte
		// until printing is done; a NUL cannot occur in valid original Go source.
		var legacyDocs []*ast.Comment
		for _, group := range file.Comments {
			for _, comment := range group.List {
				if constraint.IsPlusBuild(comment.Text) {
					comment.Text = strings.Replace(comment.Text, "+build", "\x00build", 1)
					legacyDocs = append(legacyDocs, comment)
				}
			}
		}
		var printed bytes.Buffer
		printErr := printer.Fprint(&printed, pkg.Fset, file)
		for _, comment := range legacyDocs {
			comment.Text = strings.Replace(comment.Text, "\x00build", "+build", 1)
		}
		if printErr != nil {
			return printErr
		}
		data, err := compactExportSource(bytes.ReplaceAll(printed.Bytes(), []byte("\x00build"), []byte("+build")))
		if err != nil {
			return err
		}
		filename := filepath.Join(dir, filepath.Base(pkg.CompiledGoFiles[i]))
		if err := os.WriteFile(filename, data, 0o666); err != nil {
			return err
		}
	}
	for _, name := range pkg.EmbedFiles {
		rel, err := filepath.Rel(pkg.Dir, name)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("export: invalid embedded file: %s", name)
		}
		if goSource, err := e.embeddedGoSource(name); err != nil {
			return err
		} else if goSource {
			return fmt.Errorf("export cannot embed Go source: %s", name)
		}
		if err := exportCopyFile(name, filepath.Join(dir, rel)); err != nil {
			return err
		}
	}
	return nil
}

// embeddedGoSource reports whether an embedded .go file would be compiled as
// Go source in the exported module. Assets under directories ignored by Go
// package patterns or excluded by every exported build's constraints stay
// plaintext data; compiled package sources and test files must stay rejected.
func (e *sourceExporter) embeddedGoSource(name string) (bool, error) {
	if !strings.HasSuffix(name, ".go") {
		return false, nil
	}
	if e.sources[filepath.Clean(name)] {
		return true, nil
	}
	rel, err := filepath.Rel(e.moduleDir, name)
	if err != nil || !filepath.IsLocal(rel) {
		return true, nil
	}
	if dir := filepath.ToSlash(filepath.Dir(rel)); dir != "." {
		for _, part := range strings.Split(dir, "/") {
			if part == "testdata" || part == "vendor" || strings.HasPrefix(part, ".") || strings.HasPrefix(part, "_") {
				return false, nil
			}
		}
	}
	for _, target := range e.targets {
		ctxt := build.Default
		ctxt.GOOS, ctxt.GOARCH = target.GOOS, target.GOARCH
		ctxt.CgoEnabled = false
		ctxt.BuildTags = nil
		if target.Tags != "" {
			ctxt.BuildTags = strings.Split(target.Tags, ",")
		}
		match, err := ctxt.MatchFile(filepath.Dir(name), filepath.Base(name))
		if err != nil {
			return true, err
		}
		if match {
			return true, nil
		}
	}
	return false, nil
}

func exportComments(file *ast.File, fset *token.FileSet, legacyEnd int) {
	tokenFile := fset.File(file.Pos())
	removedDocLines := make(map[int]bool)
	docs := make(map[*ast.CommentGroup]bool)
	docs[file.Doc] = true
	for node := range ast.Preorder(file) {
		switch node := node.(type) {
		case *ast.FuncDecl:
			if node.Name.IsExported() {
				docs[node.Doc] = true
			}
		case *ast.GenDecl:
			for _, spec := range node.Specs {
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					if spec.Name.IsExported() {
						docs[node.Doc], docs[spec.Doc], docs[spec.Comment] = true, true, true
					}
				case *ast.ValueSpec:
					for _, name := range spec.Names {
						if name.IsExported() {
							docs[node.Doc], docs[spec.Doc], docs[spec.Comment] = true, true, true
						}
					}
				}
			}
		case *ast.Field:
			names := node.Names
			if len(names) == 0 {
				if name := exportEmbeddedName(node.Type); name != nil {
					names = []*ast.Ident{name}
				}
			}
			for _, name := range names {
				if name.IsExported() {
					docs[node.Doc], docs[node.Comment] = true, true
				}
			}
		}
	}
	kept := make([]*ast.CommentGroup, 0, len(file.Comments))
	for _, group := range file.Comments {
		header := group.End() < file.Package
		legal := false
		for _, comment := range group.List {
			lower := strings.ToLower(comment.Text)
			if strings.Contains(lower, "copyright") || strings.Contains(lower, "license") || strings.Contains(lower, "spdx-") {
				legal = true
				break
			}
		}
		var comments []*ast.Comment
		for _, comment := range group.List {
			text := comment.Text
			// Only leading legacy constraints are tags; misplaced ones may be godoc.
			buildTag := constraint.IsGoBuild(text) ||
				(constraint.IsPlusBuild(text) && tokenFile.Offset(comment.Pos()) < legacyEnd)
			if buildTag {
				if group == file.Doc {
					removedDocLines[tokenFile.Line(comment.Pos())] = true
				}
				continue
			}
			if strings.HasPrefix(text, "//line ") || strings.HasPrefix(text, "/*line ") {
				continue
			}
			if isGoGenerateComment(text) {
				continue
			}
			if header || docs[group] || legal || isGoDirective(text) {
				comments = append(comments, comment)
			}
		}
		if group == file.Doc {
			for _, comment := range comments {
				for line := tokenFile.Line(comment.Pos()); line <= tokenFile.Line(comment.End()); line++ {
					delete(removedDocLines, line)
				}
			}
		}
		if len(comments) > 0 {
			group.List = comments
			kept = append(kept, group)
		}
	}
	file.Comments = kept
	if len(removedDocLines) > 0 {
		// Deleted directives must not leave blank lines that split package godoc.
		lines := make([]int, 0, tokenFile.LineCount())
		for i, offset := range tokenFile.Lines() {
			if !removedDocLines[i+1] || i == 0 {
				lines = append(lines, offset)
			}
		}
		tokenFile.SetLines(lines)
	}
}

// isGoGenerateComment reports whether a comment is a //go:generate tooling
// directive. Unlike compiler directives, it has no effect on the build, so an
// exported source tree drops it with the other implementation comments.
func isGoGenerateComment(comment string) bool {
	dir, ok := ast.ParseDirective(token.NoPos, comment)
	return ok && dir.Tool == "go" && dir.Name == "generate"
}

func exportEmbeddedName(expr ast.Expr) *ast.Ident {
	switch expr := expr.(type) {
	case *ast.Ident:
		return expr
	case *ast.SelectorExpr:
		return expr.Sel
	case *ast.StarExpr:
		return exportEmbeddedName(expr.X)
	case *ast.IndexExpr:
		return exportEmbeddedName(expr.X)
	case *ast.IndexListExpr:
		return exportEmbeddedName(expr.X)
	}
	return nil
}

// Explicit semicolons replace scanner-inserted newlines; retained line comments
// still need their own newline, particularly compiler directives and godoc.
func compactExportSource(src []byte) ([]byte, error) {
	fset := token.NewFileSet()
	file := fset.AddFile("export.go", -1, len(src))
	var scan scanner.Scanner
	var scanErr error
	scan.Init(file, src, func(pos token.Position, msg string) {
		if scanErr == nil {
			scanErr = fmt.Errorf("%s: %s", pos, msg)
		}
	}, scanner.ScanComments)
	var out bytes.Buffer
	out.WriteString("// DO NOT EDIT: code obfuscated by garble\n\n")
	var previous token.Token
	previousEnd := 0
	for {
		pos, tok, lit := scan.Scan()
		if tok == token.EOF {
			break
		}
		if tok == token.SEMICOLON {
			out.WriteString("; ")
			continue
		}
		if lit == "" {
			lit = tok.String()
		}
		if tok == token.COMMENT && out.Len() > 0 && out.Bytes()[out.Len()-1] != '\n' {
			out.WriteByte('\n')
		}
		offset := file.Offset(pos)
		if previous == token.COMMENT && (tok == token.COMMENT || tok == token.PACKAGE) && bytes.Count(src[previousEnd:offset], []byte("\n")) > 1 {
			out.WriteByte('\n')
		}
		previous, previousEnd = tok, offset+len(lit)
		out.WriteString(lit)
		if tok == token.COMMENT {
			out.WriteByte('\n')
		} else {
			out.WriteByte(' ')
		}
	}
	out.WriteByte('\n')
	return out.Bytes(), scanErr
}

func exportCopyFile(from, to string) error {
	info, err := os.Lstat(from)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("export requires a regular file: %s", from)
	}
	data, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o777); err != nil {
		return err
	}
	return os.WriteFile(to, data, 0o666)
}

func exportLicenses(from, to string) error {
	entries, err := os.ReadDir(from)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := strings.ToUpper(entry.Name())
		ext := filepath.Ext(name)
		// A matching basename alone can also select source files or
		// activation keys. Include common license suffixes explicitly.
		if entry.IsDir() {
			continue
		}
		switch ext {
		case "", ".TXT", ".MD", ".RST", ".LESSER", ".LIB", ".APACHE", ".MIT", ".BSD", ".GPL", ".LGPL", ".MPL", ".ISC":
		default:
			continue
		}
		base := strings.TrimSuffix(name, ext)
		legal := false
		for _, prefix := range []string{"LICENSE", "LICENCE", "COPYING", "NOTICE", "AUTHORS", "PATENTS"} {
			if base == prefix || strings.HasPrefix(base, prefix+"-") {
				legal = true
				break
			}
		}
		if !legal {
			continue
		}
		source, target := filepath.Join(from, entry.Name()), filepath.Join(to, entry.Name())
		// Ancestor licenses may be visited repeatedly, but must never replace source or assets.
		if existing, err := os.ReadFile(target); err == nil {
			original, err := os.ReadFile(source)
			if err != nil {
				return err
			}
			if !bytes.Equal(existing, original) {
				return fmt.Errorf("export: license destination collision: %s", target)
			}
			continue
		} else if !os.IsNotExist(err) {
			return err
		}
		if err := exportCopyFile(source, target); err != nil {
			return err
		}
	}
	return nil
}
