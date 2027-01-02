package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/printer"
	"go/token"
	"go/types"
	"io/fs"
	"log"
	"maps"
	mathrand "math/rand"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/tools/go/ast/astutil"
	"golang.org/x/tools/go/ssa"
	ah "mvdan.cc/garble/internal/asthelper"
	"mvdan.cc/garble/internal/ctrlflow"
	"mvdan.cc/garble/internal/literals"
)

// cmd/bundle will include a go:generate directive in its output by default.
// Ours specifies a version and doesn't assume bundle is in $PATH, so drop it.

//go:generate go tool bundle -o cmdgo_quoted.go -prefix cmdgoQuoted cmd/internal/quoted
//go:generate sed -i /go:generate/d cmdgo_quoted.go

// forwardedLinkerVariables returns the -X assignments cmd/go passes to every
// compiled package through GOFLAGS and the forwarded build flags.
func forwardedLinkerVariables() ([]string, error) {
	ldflags, err := cmdgoQuotedSplit(flagValue(effectiveBuildFlags(sharedCache.GoEnv.GOFLAGS, sharedCache.ForwardBuildFlags), "-ldflags"))
	if err != nil {
		return nil, err
	}
	return slices.Collect(flagValues(ldflags, "-X")), nil
}

// computeLinkerVariableStrings resolves -X assignments before literal obfuscation.
func computeLinkerVariableStrings(pkg *types.Package, files []*ast.File, isMain bool, renamedPredeclared map[string]string) (map[*types.Var]string, error) {
	values := make(map[*types.Var]string)
	xflags, err := forwardedLinkerVariables()
	if err != nil {
		return nil, err
	}
	pkgPath, _, _ := strings.Cut(pkg.Path(), " [")
	// cmd/link matches -X against symbol names, so the name a variable emits
	// after any //go:linkname directive decides whether the assignment applies.
	symPath := pkgPath
	if isMain {
		symPath = "main"
	}
	linknamed := linknamedVariableTargets(files)
	// Match -X against the symbol each package-level variable emits. A
	// two-argument //go:linkname directive replaces the declaration's symbol
	// with its target, even when no package declares a variable under that
	// target name, so an assignment naming the target still applies. Local
	// names of linknamed declarations no longer name a symbol and stay
	// ignored, as in plain Go.
	bySymbol := make(map[string]*types.Var)
	for _, name := range pkg.Scope().Names() {
		obj, ok := pkg.Scope().Lookup(name).(*types.Var)
		if !ok {
			continue
		}
		if original := renamedPredeclared[name]; original != "" {
			name = original
		}
		symbol := symPath + "." + name
		if target, ok := linknamed[name]; ok {
			symbol = target
		}
		bySymbol[symbol] = obj
	}
	for _, val := range xflags {
		fullName, value, found := strings.Cut(val, "=")
		if !found {
			continue // let cmd/link report malformed flags
		}
		obj := bySymbol[fullName]
		if obj == nil {
			continue // no such variable symbol; let cmd/link decide
		}
		if !types.Identical(obj.Type(), types.Typ[types.String]) {
			return nil, fmt.Errorf("%s: cannot set with -X: not a var of type string (%s)", fullName[strings.LastIndexByte(fullName, '.')+1:], obj.Type())
		}
		values[obj] = value
	}
	return values, nil
}

// linknamedVariableTargets reports the target symbol of every two-argument
// //go:linkname directive in the package's files, keyed by the directive's
// local name. cmd/compile collects these pragmas while scanning comments and
// applies them by name to a declared function or variable, so a directive
// separated from its declaration or placed between tokens still counts.
// Variables without such a directive, or with the one-argument form, keep
// their own symbol name.
func linknamedVariableTargets(files []*ast.File) map[string]string {
	targets := make(map[string]string)
	for _, file := range files {
		for _, group := range file.Comments {
			for _, comment := range group.List {
				fields := ah.LinknameFields(comment.Text)
				if len(fields) != 3 {
					continue
				}
				targets[fields[1]] = fields[2]
			}
		}
	}
	return targets
}

// typecheck type-checks the package, populating only the [types.Info] maps that
// garble actually consumes. Types, Defs, and Uses drive the renaming and literal
// passes; Implicits is read by [types.Info.PkgNameOf]. Selections and Instances
// are only read by the go/ssa builder, so they are requested via withSSAInfo for
// the packages that build SSA (control flow obfuscation and reflect detection).
// Scopes is deliberately omitted, as nothing reads it.
func typecheck(lpkg *listedPackage, files []*ast.File, origImporter importerWithMap, withSSAInfo bool, compilerLang string) (*types.Package, *types.Info, error) {
	info := &types.Info{
		Types:     make(map[ast.Expr]types.TypeAndValue),
		Defs:      make(map[*ast.Ident]types.Object),
		Uses:      make(map[*ast.Ident]types.Object),
		Implicits: make(map[ast.Node]types.Object),
	}
	if withSSAInfo {
		info.Selections = make(map[*ast.SelectorExpr]*types.Selection)
		info.Instances = make(map[*ast.Ident]types.Instance)
		// go/types fills this map with each file's effective language version
		// from GoVersion and file-level //go:build go1.N lines. go/ssa reads it
		// to rebuild loops with the language version the compiler used.
		info.FileVersions = make(map[*ast.File]string)
	}
	// cmd/go passes the compiler's effective -lang, including any matching
	// -gcflags=-lang override appended after the module default. go/ssa needs
	// that version to reproduce the loop variable semantics cmd/compile uses.
	goVersion := compilerLang
	if goVersion == "" {
		goVersion = lpkg.languageVersion()
	}
	origTypesConfig := types.Config{
		// Language version checks themselves are performed by the upfront
		// `go list -json -compiled` call, but go/ssa needs the version to
		// reproduce the loop variable semantics cmd/compile uses.
		GoVersion: goVersion,
		Importer:  origImporter,
		Sizes:     types.SizesFor("gc", sharedCache.GoEnv.GOARCH),
	}
	pkg, err := origTypesConfig.Check(lpkg.ImportPath, fset, files, info)
	if err != nil {
		return nil, nil, fmt.Errorf("typecheck error: %v", err)
	}
	return pkg, info, err
}

// renameShadowedPredeclaredDecls renames package-level declarations whose name
// is a predeclared identifier in packages that carry a controlflow directive.
// Controlflow conversion moves a function into a generated file that is type
// checked before obfuscation, where unqualified predeclared names such as int,
// bool, new, nil or len must resolve in the universe. Such a package-level
// declaration shadows every generated reference to that name, so it gets a
// fresh package-scope spelling and its uses follow. Obfuscation keeps hashing
// the source spelling, so assembly symbol references and //go:linkname targets
// still name the same symbol. It returns the mapping from each fresh spelling
// to the original declaration name.
func renameShadowedPredeclaredDecls(files []*ast.File, pkg *types.Package, info *types.Info) map[string]string {
	scope := pkg.Scope()
	var shadowing []string
	for _, name := range scope.Names() {
		if types.Universe.Lookup(name) != nil {
			shadowing = append(shadowing, name)
		}
	}
	if len(shadowing) == 0 {
		return nil
	}
	used := make(map[string]bool, len(shadowing))
	for _, name := range scope.Names() {
		used[name] = true
	}
	for _, file := range files {
		for node := range ast.Preorder(file) {
			if id, ok := node.(*ast.Ident); ok {
				used[id.Name] = true
			}
		}
	}
	renames := make(map[string]string, len(shadowing))
	originals := make(map[string]string, len(shadowing))
	for next := 0; len(renames) < len(shadowing); next++ {
		candidate := fmt.Sprintf("_s2a_pkg%d", next)
		if used[candidate] {
			continue
		}
		oldName := shadowing[len(renames)]
		renames[oldName] = candidate
		originals[candidate] = oldName
		used[candidate] = true
	}
	for _, file := range files {
		for node := range ast.Preorder(file) {
			id, ok := node.(*ast.Ident)
			if !ok {
				continue
			}
			obj := info.Defs[id]
			if obj == nil {
				obj = info.Uses[id]
			}
			if obj == nil || obj.Pkg() != pkg || obj.Parent() != scope {
				continue
			}
			if renamed := renames[obj.Name()]; renamed != "" {
				id.Name = renamed
			}
		}
	}
	return originals
}

// computeFieldToStruct visits every reachable type after typechecking a package
// to map from a struct field back to its containing struct type.
// We only record uninstantiated or "origin" fields and types,
// given that a generic type and its instance must share names.
//
// Since types can be recursive, we need a map to avoid cycles.
// We only need to track named types as done, as all cycles must use them.
func computeFieldToStruct(info *types.Info) map[*types.Var]*types.Struct {
	done := make(map[*types.Named]bool)
	fieldToStruct := make(map[*types.Var]*types.Struct)

	// Run recordType on all types reachable via [types.Info].
	for _, tv := range info.Types {
		recordFieldToStruct(tv.Type, done, fieldToStruct)
	}
	return fieldToStruct
}

// transformerForListedPackage parses and type-checks an already-listed package,
// returning a transformer primed for [transformer.obfuscatedObjectName]. It is for
// commands like reverse and map which inspect names without compiling, so it skips
// the SSA, literal, and caching setup that transformCompile does.
func transformerForListedPackage(lpkg *listedPackage) (*transformer, []*ast.File, error) {
	files, err := parseFiles(lpkg, lpkg.Dir, lpkg.CompiledGoFiles)
	if err != nil {
		return nil, nil, err
	}
	origImporter := importerForPkg(lpkg)
	pkg, info, err := typecheck(lpkg, files, origImporter, false, "")
	if err != nil {
		return nil, nil, err
	}
	tf := &transformer{
		curPkg:        lpkg,
		pkg:           pkg,
		info:          info,
		origImporter:  origImporter,
		fieldToStruct: computeFieldToStruct(info),
	}
	return tf, files, nil
}

func recordFieldToStruct(typ types.Type, done map[*types.Named]bool, fieldToStruct map[*types.Var]*types.Struct) {
	switch typ := typ.(type) {
	case interface{ Elem() types.Type }:
		recordFieldToStruct(typ.Elem(), done, fieldToStruct)
	case *types.Alias:
		recordFieldToStruct(typ.Rhs(), done, fieldToStruct)
	case *types.Named:
		if done[typ] {
			return
		}
		done[typ] = true
		recordFieldToStruct(typ.Origin().Underlying(), done, fieldToStruct)
	case *types.Struct:
		for field := range typ.Fields() {
			// Field names are salted with the identity of their parent struct,
			// and that salt does not include field types, so an instantiated
			// struct hashes its fields exactly like the declaration it came
			// from. Record the substituted struct against the origin field,
			// because a package which only sees an instantiated signature, as
			// when it calls a generic function in another package, can never
			// reach the struct which declares that field.
			origin := field.Origin()
			prev := fieldToStruct[origin]
			if prev == nil {
				fieldToStruct[origin] = typ
			} else if prev != typ && hashWithStruct(prev, origin) != hashWithStruct(typ, origin) {
				// If this struct field is already done, ensure we got the same result.
				// If we didn't, then this is most likely a bug we need to fix.
				panic(fmt.Sprintf("inconsistent fieldToStruct results: %s vs %s", prev, typ))
			}
			if field.Embedded() {
				recordFieldToStruct(field.Type(), done, fieldToStruct)
			}
		}
	}
}

// isSafeForInstanceType returns true if the passed type is safe for var declaration.
// Unsafe types: generic types, generic type aliases, and non-method interfaces.
func isSafeForInstanceType(t types.Type) bool {
	// A generic alias cannot be used without instantiation,
	// and types.Unalias below would hide its type parameters.
	if alias, ok := t.(*types.Alias); ok && alias.TypeParams().Len() > 0 {
		return false
	}
	switch t := types.Unalias(t).(type) {
	case *types.Basic:
		return t.Kind() != types.Invalid
	case *types.Named:
		if t.TypeParams().Len() > 0 {
			return false
		}
		return isSafeForInstanceType(t.Underlying())
	case *types.Signature:
		return t.TypeParams().Len() == 0
	case *types.Interface:
		return t.IsMethodSet()
	}
	return true
}

// namedType tries to obtain the *types.TypeName behind a type, if there is one.
// This is useful to obtain "testing.T" from "*testing.T", or to obtain the type
// declaration object from an embedded field.
// Note that, for a type alias, this gives the alias name.
func namedType(t types.Type) *types.TypeName {
	switch t := t.(type) {
	case *types.Alias:
		return t.Obj()
	case *types.Named:
		return t.Obj()
	case *types.Pointer:
		return namedType(t.Elem())
	default:
		return nil
	}
}

func splitFlagsFromArgs(all []string, booleans map[string]bool) (flags, args []string) {
	for i := 0; i < len(all); i++ {
		arg := all[i]
		if arg == "--" {
			// Keep the separator for cmd/go, but do not consume its package.
			return all[: i+1 : i+1], all[i+1:]
		}
		if !strings.HasPrefix(arg, "-") {
			return all[:i:i], all[i:]
		}
		if strings.HasPrefix(arg, "--") {
			arg = arg[1:]
		}
		if booleans[arg] || strings.Contains(arg, "=") {
			// Either "-bool" or "-name=value".
			continue
		}
		// "-name value", so the next arg is part of this flag.
		i++
	}
	return all, nil
}

func alterTrimpath(flags []string) []string {
	trimpath := flagValue(flags, "-trimpath")

	// Add our temporary dir to the beginning of -trimpath, so that we don't
	// leak temporary dirs. Needs to be at the beginning, since there may be
	// shorter prefixes later in the list, such as $PWD if TMPDIR=$PWD/tmp.
	return flagSetValue(flags, "-trimpath", sharedTempDir+"=>;"+trimpath)
}

// transformer holds all the information and state necessary to obfuscate a
// single Go package.
type transformer struct {
	compilerMethodNames string

	// coverageNames holds the original generated names; the compiler receives
	// a rewritten -coveragecfg matching the transformed declarations.
	coverageNames struct {
		MetaVar       string
		PkgIdVar      string
		CounterPrefix string
	}
	embeddedValues map[ast.Expr]literals.EmbeddedValue
	// curPkg holds basic information about the package being currently compiled or linked.
	curPkg *listedPackage

	// curPkgCache is the pkgCache for curPkg.
	curPkgCache pkgCache

	// The type-checking results; the package itself, and the Info struct.
	pkg  *types.Package
	info *types.Info

	// renamedPredeclared maps the fresh spelling of a package-level
	// declaration renamed for control-flow conversion back to its source
	// spelling, so obfuscation keeps the symbol name other packages link.
	renamedPredeclared map[string]string

	// linkerVariableStrings records objects for variables used in -ldflags=-X flags,
	// as well as the strings the user wants to inject them with.
	// Used when obfuscating literals, so that we obfuscate the injected value.
	linkerVariableStrings map[*types.Var]string

	literalGlobalInits []literals.GlobalInit
	linknamedGlobals   map[types.Object]bool

	// fieldToStruct helps locate struct types from any of their field
	// objects. Useful when obfuscating field names. See [computeFieldToStruct].
	fieldToStruct map[*types.Var]*types.Struct

	// obfRand is initialized by transformCompile and used during obfuscation.
	// It is left nil at init time, so that we only use it after it has been
	// properly initialized with a deterministic seed.
	// It must only be used for deterministic obfuscation;
	// if it is used for any other purpose, we may lose determinism.
	obfRand *mathrand.Rand

	// origImporter is a go/types importer which uses the original versions
	// of packages, without any obfuscation. This is helpful to make
	// decisions on how to obfuscate our input code.
	origImporter importerWithMap

	// usedAllImportsFiles is used to prevent multiple calls of tf.useAllImports function on one file
	// in case of simultaneously applied control flow and literals obfuscation
	usedAllImportsFiles map[*ast.File]bool

	// hasEmbeddedNames means the compiler must consume embedded field names.
	hasEmbeddedNames bool
}

var transformMethods = map[string]func(*transformer, []string) ([]string, error){
	"asm":     (*transformer).transformAsm,
	"compile": (*transformer).transformCompile,
	"link":    (*transformer).transformLink,
}

func (tf *transformer) transformAsm(args []string) ([]string, error) {
	flags, paths, listed := splitFlagsFromFiles(args, ".s")

	// When assembling, the import path can make its way into the output object file.
	if !tf.curPkg.isPluginMain() {
		flags = flagSetValue(flags, "-p", tf.curPkg.obfuscatedImportPath())
	}

	flags = alterTrimpath(flags)

	// The assembler runs twice; the first with -gensymabis,
	// where we continue below and we obfuscate all the source.
	// The second time, without -gensymabis, we reconstruct the paths to the
	// obfuscated source files and reuse them to avoid work.
	newPaths := make([]string, 0, len(paths))
	if !slices.Contains(args, "-gensymabis") {
		// Replace go_asm.h constant names; see [saveGoAsmNames].
		// This can't be done in the gensymabis pass as the compiler hasn't run by then.
		nameMap := loadGoAsmNames(tf.curPkg)
		pkgDir := filepath.Join(sharedTempDir, tf.curPkg.obfuscatedSourceDir())
		// The first pass archived this package's assembly and its local
		// includes before the go_asm.h names were rewritten, so remember the
		// rewritten text and update those archives below; otherwise the
		// -debugdir tree pairs obfuscated Go sources with plaintext constants.
		var rewritten map[string][]byte
		rewrite := func(path, relPath string) error {
			content, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			new := replaceGoAsmNames(string(content), nameMap)
			if new == string(content) {
				return nil
			}
			if err := os.WriteFile(path, []byte(new), 0o666); err != nil {
				return err
			}
			if flagDebugDir != "" {
				if rewritten == nil {
					rewritten = make(map[string][]byte)
				}
				rewritten[relPath] = []byte(new)
			}
			return nil
		}
		if len(nameMap) > 0 {
			// The first assembler pass also copied local includes into this
			// directory. Their go_asm.h references need the same fixup.
			goFiles := make(map[string]bool)
			for _, path := range tf.curPkg.CompiledGoFiles {
				goFiles[filepath.Base(path)] = true
			}
			// A copy whose name had to differ from "garbled_"+basename is
			// archived under the basename the first pass recorded for it.
			renamed := copiedNames(pkgDir)
			entries, err := os.ReadDir(pkgDir)
			if err != nil {
				return nil, err
			}
			for _, entry := range entries {
				name := entry.Name()
				if name == copiedNameFile {
					continue // not an include
				}
				if !entry.IsDir() && strings.HasPrefix(name, "garbled_") && !goFiles[name] {
					// The debug tree archives an include under its own name.
					relPath, ok := renamed[name]
					if !ok {
						relPath = strings.TrimPrefix(name, "garbled_")
					}
					if err := rewrite(filepath.Join(pkgDir, name), relPath); err != nil {
						return nil, err
					}
				}
			}
		}
		for _, path := range paths {
			basename := listedBasename(listed, path)
			name := hashWithPackage(tf.curPkg, basename) + ".s"
			newPath := filepath.Join(pkgDir, name)
			if len(nameMap) > 0 {
				if err := rewrite(newPath, basename); err != nil {
					return nil, err
				}
			}
			newPaths = append(newPaths, newPath)
		}
		if err := updateDebugArtifactsGarbled(tf.curPkg, rewritten); err != nil {
			return nil, err
		}
		return append(flags, newPaths...), nil
	}

	debugArtifacts := newDebugArtifacts()
	includes := &asmIncludes{
		tf:             tf,
		pkgDir:         filepath.Join(sharedTempDir, tf.curPkg.obfuscatedSourceDir()),
		includeDirs:    asmIncludeDirs(flags),
		names:          make(map[string]string),
		reserved:       make(map[string]bool),
		debugArtifacts: debugArtifacts,
	}
	for _, path := range paths {
		basename := listedBasename(listed, path)
		src, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if err := debugArtifacts.recordSource(tf.curPkg, basename, src); err != nil {
			return nil, err
		}
		// An overlay can put an assembly file in a different directory.
		// Its includes must be resolved relative to that file again.
		if dir := filepath.Dir(path); dir != includes.sourceDir {
			includes.sourceDir = dir
			clear(includes.names)
		}
		content, err := includes.rewrite(src)
		if err != nil {
			return nil, err
		}

		// With assembly files, we obfuscate the filename in the temporary
		// directory, as assembly files do not support `/*line` directives.
		// TODO(mvdan): per cmd/asm/internal/lex, they do support `#line`.
		newName := hashWithPackage(tf.curPkg, basename) + ".s"
		if path, err := tf.writeSourceFile(basename, newName, content); err != nil {
			return nil, err
		} else {
			newPaths = append(newPaths, path)
		}
		if debugArtifacts != nil {
			debugArtifacts.GarbledFiles[basename] = content
		}
	}
	if err := debugArtifacts.save(tf.curPkg, debugCacheKindAsm); err != nil {
		return nil, err
	}

	return append(flags, newPaths...), nil
}

// replaceGoAsmNames updates complete go_asm.h constant identifiers without
// rewriting longer assembly symbol names which happen to share a prefix.
//
// Only code can name a constant. cmd/asm writes the bytes of a $"..." string or
// $'c' rune operand into the object file as program data, and an #include
// argument names a path, so a name spelled inside a quoted span has to keep its
// spelling there; rewriting it would change the data and, since the operand's
// width is fixed, usually fail the assembly. A comment is text for the reader
// and is copied verbatim as well.
func replaceGoAsmNames(content string, nameMap map[string]string) string {
	var out strings.Builder
	inComment := false
	for _, line := range strings.SplitAfter(content, "\n") {
		if line == "" {
			continue
		}
		body := strings.TrimSuffix(line, "\n")
		code, comment := body, ""
		if i := asmCommentStart([]byte(body), inComment); i >= 0 {
			code, comment = body[:i], body[i:]
		}
		rewritten, open := replaceGoAsmNamesInCode(code, nameMap, inComment)
		out.WriteString(rewritten)
		inComment = open
		out.WriteString(comment)
		if len(body) != len(line) {
			out.WriteByte('\n')
		}
	}
	return out.String()
}

// replaceGoAsmNamesInCode rewrites go_asm.h identifiers in the code part of one
// assembly line, keeping any quoted operand's bytes and any /* */ comment
// verbatim, and reports whether a block comment is still open at its end.
func replaceGoAsmNamesInCode(code string, nameMap map[string]string, inComment bool) (string, bool) {
	var out strings.Builder
	out.Grow(len(code))
	for len(code) > 0 {
		if inComment {
			end := strings.Index(code, "*/")
			if end < 0 {
				out.WriteString(code)
				return out.String(), true
			}
			out.WriteString(code[:end+2])
			code = code[end+2:]
			inComment = false
			continue
		}
		if strings.HasPrefix(code, "/*") {
			out.WriteString("/*")
			code = code[2:]
			inComment = true
			continue
		}
		if end, ok := asmQuotedOperandEnd(code); ok {
			out.WriteString(code[:end])
			code = code[end:]
			continue
		}
		r, size := utf8.DecodeRuneInString(code)
		if !unicode.IsLetter(r) && r != '_' {
			out.WriteString(code[:size])
			code = code[size:]
			continue
		}
		end := size
		for end < len(code) {
			r, size = utf8.DecodeRuneInString(code[end:])
			if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
				break
			}
			end += size
		}
		name := code[:end]
		if replacement := nameMap[name]; replacement != "" {
			out.WriteString(replacement)
		} else {
			out.WriteString(name)
		}
		code = code[end:]
	}
	return out.String(), false
}

// asmQuotedOperandEnd reports the index just past a quoted operand which starts
// code, which is a double-quoted string or a rune operand introduced by $. A
// single quote is a rune operand only in the second form, so an apostrophe in
// code is left alone.
func asmQuotedOperandEnd(code string) (int, bool) {
	i := 0
	switch {
	case code[0] == '"':
	case code[0] == '$':
		for i++; i < len(code) && (code[i] == ' ' || code[i] == '	'); i++ {
		}
		if i >= len(code) || (code[i] != '"' && code[i] != '\'') {
			return 0, false
		}
	default:
		return 0, false
	}
	return asmQuoteEnd(code, i), true
}

// asmQuoteEnd returns the index just past the quoted span which opens at
// code[i], or len(code) when the span is unterminated, in which case the caller
// keeps the remaining bytes verbatim. A backslash escapes the byte after it, so
// it cannot close the span.
func asmQuoteEnd[T string | []byte](code T, i int) int {
	quote := code[i]
	for i++; i < len(code); i++ {
		if code[i] == '\\' {
			i++ // an escape cannot close the span
		} else if code[i] == quote {
			return i + 1
		}
	}
	return len(code)
}

// saveGoAsmNames saves go_asm.h constant name mappings to the build cache;
// see https://go.dev/doc/asm#data-offsets.
func (tf *transformer) saveGoAsmNames() error {
	nameMap := make(goAsmNames) // original -> obfuscated
	scope := tf.pkg.Scope()
	for _, name := range scope.Names() {
		// go_asm.h names the declaration's source spelling, which assembly
		// files use, even when a control-flow rename changed the AST name.
		sourceName := tf.predeclaredSourceName(name)
		obj := scope.Lookup(name)
		if _, ok := obj.(*types.Const); ok {
			nameMap["const_"+sourceName] = "const_" + obfuscatedPackageObjectName(tf.curPkg, sourceName)
			continue
		}
		tn, ok := obj.(*types.TypeName)
		if !ok {
			continue
		}
		strct, ok := tn.Type().Underlying().(*types.Struct)
		if !ok {
			continue
		}
		obfTypeName := hashWithPackage(tf.curPkg, sourceName)
		nameMap[sourceName+"__size"] = obfTypeName + "__size"
		for field := range strct.Fields() {
			obfFieldName := obfuscatedFieldName(tf.curPkg, strct, field)
			nameMap[sourceName+"_"+field.Name()] = obfTypeName + "_" + obfFieldName
		}
	}
	if len(nameMap) == 0 {
		return nil
	}
	fsCache, err := openCache()
	if err != nil {
		return err
	}
	// TODO: if we end up with an "obfuscated name map" artifact per package,
	// then use that directly.
	data, err := nameMap.MarshalMsg(nil)
	if err != nil {
		return err
	}
	return fsCache.PutBytes(goAsmCacheID(tf.curPkg.GarbleActionID), data)
}

func goAsmCacheID(garbleActionID [sha256.Size]byte) [sha256.Size]byte {
	hasher := sha256.New()
	hasher.Write(garbleActionID[:])
	hasher.Write([]byte("\x00go-asm-names-v1\x00"))
	var sum [sha256.Size]byte
	hasher.Sum(sum[:0])
	return sum
}

// loadGoAsmNames loads the go_asm.h name mapping saved by [transformer.saveGoAsmNames].
func loadGoAsmNames(lpkg *listedPackage) map[string]string {
	fsCache, err := openCache()
	if err != nil {
		return nil
	}
	filename, _, err := fsCache.GetFile(goAsmCacheID(lpkg.GarbleActionID))
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil
	}
	var nameMap goAsmNames
	if _, err := nameMap.UnmarshalMsg(data); err != nil {
		return nil
	}
	return nameMap
}

// isToolchainNameDependency identifies declarations that still require their
// original spelling. Translated contracts use mappedToolchainSymbols instead;
// runtime metadata can preserve a name independently of its declaration.
func isToolchainNameDependency(path, name string) bool {
	return path == "runtime" && name == "main"
}

// mappedToolchainSymbols names declarations whose semantic identities the
// patched tools recover even though their source names are obfuscated.
var mappedToolchainSymbols = map[string][]string{
	"internal/abi": {"EscapeNonString", "NoEscape", "FuncPCABI0", "FuncPCABIInternal"},
	// The compiler's cpufeatures pass recognizes a guard on internal/cpu.X86
	// by its symbol name; both the package path and the declaration name are
	// hashed, and the pass switches on the X86 feature field names.
	"internal/cpu": {"X86"},
	"reflect":      {"Value", "Method", "rtype", "interfaceType", "callMethod", "callReflect", "makeFuncStub", "methodValueCall", "SliceHeader", "StringHeader"},
	"structs":      {"HostLayout"},
	"embed":        {"FS"},
	// The new inliner's exit-call predicate recognizes os.Exit by its package
	// path and declaration name, so the symbol map has to recover the original
	// spelling for obfuscated builds.
	"os":      {"Exit"},
	"runtime": {"getg"},
	// The compiler instruments calls to strings.EqualFold for libFuzzer.
	"strings": {"EqualFold"},
	// The compiler's b.Loop keep-alive pass recognizes testing.(*B).Loop by
	// its package path and receiver-qualified method symbol, so both halves
	// need their original spelling back.
	"testing": {"B.Loop"},
	// CalcStructSize recognizes the SIMD tag types by name to give the vector
	// types their ABI layout, and an obfuscated comparison never matches.
	"simd/archsimd": {"v128", "v256", "v512"},
	// The inliner discounts an encoding/binary byte-order read, store or
	// append when costing a function for mid-stack inlining, keyed on the
	// callee's package path and a receiver-qualified method name. Both halves
	// are obfuscated, so the patched compiler resolves the declarations the
	// call came from.
	"encoding/binary": {
		"littleEndian.Uint16", "littleEndian.Uint32", "littleEndian.Uint64",
		"bigEndian.Uint16", "bigEndian.Uint32", "bigEndian.Uint64",
		"littleEndian.PutUint16", "littleEndian.PutUint32", "littleEndian.PutUint64",
		"bigEndian.PutUint16", "bigEndian.PutUint32", "bigEndian.PutUint64",
		"littleEndian.AppendUint16", "littleEndian.AppendUint32", "littleEndian.AppendUint64",
		"bigEndian.AppendUint16", "bigEndian.AppendUint32", "bigEndian.AppendUint64",
	},
}

func renameFunctionAtEmission(lpkg *listedPackage, name string) bool {
	return lpkg.Standard && compilerNamedFunctions[lpkg.baseImportPath()][name]
}

// obfuscatedPackageObjectName computes the emitted package-level name.
func obfuscatedPackageObjectName(lpkg *listedPackage, name string) string {
	if !lpkg.toObfuscate() || isToolchainNameDependency(lpkg.baseImportPath(), name) ||
		lpkg.isMainLinknameTarget(name) {
		return name
	}
	newName := hashWithPackage(lpkg, name)
	// encoding/asn1 recognizes SET suffixes on named slices. Preserve only
	// the suffix, not the descriptive pkix identifier.
	if lpkg.baseImportPath() == "crypto/x509/pkix" && strings.HasSuffix(name, "SET") {
		newName += "SET"
	}
	return newName
}

// mainLinknamePredeclared reports whether a main package-level declaration
// pinned by a dependency's //go:linkname is named like a predeclared identifier
// that generated literal or control-flow code references. Its plaintext
// spelling would capture those references in the transformed package.
func (tf *transformer) mainLinknamePredeclared(name string) bool {
	lpkg := tf.curPkg
	if lpkg.Name != "main" || lpkg.ForTest != "" || !lpkg.isMainLinknameTarget(name) {
		return false
	}
	if flagLiterals && literals.GeneratedPredeclared(name) {
		return true
	}
	// A package whose declarations were renamed for control-flow conversion
	// spells many predeclared identifiers in the generated file.
	return flagControlFlow && len(tf.renamedPredeclared) > 0 && types.Universe.Lookup(name) != nil
}

// mainLinknameShadowed reports whether obj is a package-level declaration of the
// package being compiled whose plaintext main linkname target would shadow
// generated literal decoder or control-flow identifiers.
func (tf *transformer) mainLinknameShadowed(obj types.Object) bool {
	if obj == nil || obj.Pkg() != tf.pkg || obj.Parent() != tf.pkg.Scope() {
		return false
	}
	if !tf.mainLinknamePredeclared(tf.predeclaredSourceName(obj.Name())) {
		return false
	}
	// A pinned main type has no single symbol to alias in the generated
	// linkname file, and another package rewriting a method target cannot
	// observe this package's control-flow rename. Keep its literal-pass
	// handling only, which already rewrites those receivers.
	if _, isType := obj.(*types.TypeName); isType && !flagLiterals {
		return false
	}
	return true
}

// predeclaredSourceName returns the source spelling of a package-level
// declaration renamed for control-flow conversion.
func (tf *transformer) predeclaredSourceName(name string) string {
	if orig := tf.renamedPredeclared[name]; orig != "" {
		return orig
	}
	return name
}

// predeclaredFreshName returns the package-scope spelling a control-flow
// rename gave a package-level declaration, or name when it was not renamed.
func (tf *transformer) predeclaredFreshName(name string) string {
	for fresh, orig := range tf.renamedPredeclared {
		if orig == name {
			return fresh
		}
	}
	return name
}

// mainLinknameTypeName gives a pinned main type a build-salted spelling, so a
// dependency compiled without main's action ID can rewrite its method target.
func mainLinknameTypeName(name string) string {
	return hashWithBuildSalt("garble main linkname type", name)
}

// mainLinknameReceiverName maps the receiver part of a //go:linkname target
// naming a main method to the spelling main gives its pinned type declaration.
func mainLinknameReceiverName(recv string) (string, bool) {
	if !flagLiterals {
		return recv, false
	}
	name := recv
	prefix, suffix := "", ""
	if inner, ok := strings.CutPrefix(name, "(*"); ok && strings.HasSuffix(inner, ")") {
		prefix, suffix, name = "(*", ")", inner[:len(inner)-1]
	}
	if !literals.GeneratedPredeclared(name) {
		return recv, false
	}
	return prefix + mainLinknameTypeName(name) + suffix, true
}

func (tf *transformer) validateMappedSymbolNames() {
	symbols := maps.Clone(compilerIntrinsics[tf.curPkg.ImportPath])
	if symbols == nil {
		symbols = make(map[string]bool)
	}
	maps.Copy(symbols, compilerNamedFunctions[tf.curPkg.baseImportPath()])
	for _, name := range builtinSymbols[tf.curPkg.ImportPath] {
		symbols[name] = true
	}
	for _, name := range mappedToolchainSymbols[tf.curPkg.ImportPath] {
		symbols[name] = true
	}
	for name := range symbols {
		obj := tf.pkg.Scope().Lookup(name)
		if obj == nil {
			continue // assembly- or linker-generated symbol
		}
		got, obfuscated := tf.obfuscatedObjectName(obj)
		if !obfuscated {
			got = name
		}
		if want := obfuscatedPackageObjectName(tf.curPkg, name); got != want {
			panic(fmt.Sprintf("mapped symbol naming drift for %s.%s: transformer=%q symbol-map=%q", tf.curPkg.ImportPath, name, got, want))
		}
	}
}

// asmNameDot returns the index in line of the first middle dot which starts a
// symbol reference, or -1. A middle dot inside a quoted span is program data,
// not a name: cmd/asm writes the bytes of a $"..." string or $'c' rune into the
// object file unchanged, and its preprocessor replaces a macro body into such
// an operand, so a literal has to be skipped whole wherever it is written. The
// one exception, the argument of an #include, is read before this scan runs.
// A /* */ comment is skipped whole too, since its text is neither code nor
// data: an unpaired quote in it would otherwise swallow the names behind it.
// The caller says whether the previous line already opened such a comment.
func asmNameDot(line []byte, inComment bool) int {
	for i := 0; i < len(line); {
		if inComment {
			end := bytes.Index(line[i:], []byte("*/"))
			if end < 0 {
				return -1 // the comment continues on a later line
			}
			i += end + 2
			inComment = false
			continue
		}
		r, size := utf8.DecodeRune(line[i:])
		if r == '/' && i+1 < len(line) && line[i+1] == '*' {
			inComment = true
			i += 2
			continue
		}
		if r == '·' {
			return i
		}
		if r == '"' {
			// A double-quoted span is data in every position.
			i = asmQuoteEnd(line, i)
			continue
		}
		if r == '$' {
			// Literal operands are spelled $"text" or $'c'.
			j := i + size
			for j < len(line) && (line[j] == ' ' || line[j] == '	') {
				j++
			}
			if j < len(line) && (line[j] == '"' || line[j] == '\'') {
				i = asmQuoteEnd(line, j)
				continue
			}
		}
		i += size
	}
	return -1
}

// asmCommentStart returns the index in line of the first // which starts a
// comment, or -1. A // inside a quoted operand, an include path or a /* */
// comment is not a comment: cmd/asm writes the bytes of a $"..." string or
// $'c' rune into the object file unchanged, resolves the argument of an
// #include as a path, and skips a /* */ span whole. The quoted span and the
// block comment therefore have to be skipped, or a // inside them would cut the
// line short and leave the rest of it, including the end of the comment, out of
// the rewritten file. The caller says whether the previous line already opened
// such a comment, because only the first line of one carries the opener.
func asmCommentStart(line []byte, inComment bool) int {
	dollar := false // the last non-space byte was $, so 'c' is a rune operand
	for i := 0; i < len(line); {
		if inComment {
			end := bytes.Index(line[i:], []byte("*/"))
			if end < 0 {
				return -1 // the comment continues on a later line
			}
			i += end + 2
			inComment = false
			continue
		}
		c := line[i]
		if c == ' ' || c == '	' {
			i++
			continue
		}
		prevDollar := dollar
		dollar = c == '$'
		switch c {
		case '"', '\'':
			// A double quote only opens a string, while a single quote is a
			// rune operand of $ and may also be an apostrophe in text.
			if c == '\'' && !prevDollar {
				i++
				continue
			}
			i = asmQuoteEnd(line, i)
			continue
		case '/':
			if i+1 < len(line) && line[i+1] == '/' {
				return i
			}
			if i+1 < len(line) && line[i+1] == '*' {
				inComment = true
				i += 2
				continue
			}
		}
		i++
	}
	return -1
}

func (tf *transformer) replaceAsmNames(buf *bytes.Buffer, remaining []byte, inComment bool) {
	// We need to replace all function references with their obfuscated name
	// counterparts.
	// Luckily, all func names in Go assembly files are immediately followed
	// by the unicode "middle dot", like:
	//
	//	TEXT ·privateAdd(SB),$0-24
	//	TEXT runtime∕internal∕sys·Ctz64(SB), NOSPLIT, $0-12
	//
	// Note that import paths in assembly, like `runtime∕internal∕sys` above,
	// use Unicode periods and slashes rather than the ASCII ones used by `go list`.
	// We need to convert to ASCII to find the right package information.
	const (
		asmPeriod = '·'
		goPeriod  = '.'
		asmSlash  = '∕'
		goSlash   = '/'
	)
	asmPeriodLen := utf8.RuneLen(asmPeriod)

	for {
		periodIdx := asmNameDot(remaining, inComment)
		inComment = false // the scan above consumed the line
		if periodIdx < 0 {
			buf.Write(remaining)
			remaining = nil
			break
		}

		// The package name ends at the first rune which cannot be part of a Go
		// import path, such as a comma or space.
		pkgStart := periodIdx
		for pkgStart >= 0 {
			c, size := utf8.DecodeLastRune(remaining[:pkgStart])
			if !unicode.IsLetter(c) && c != '_' && c != asmSlash && !unicode.IsDigit(c) {
				break
			}
			pkgStart -= size
		}
		// The package name might actually be longer, e.g:
		//
		//	JMP test∕with·many·dots∕main∕imported·PublicAdd(SB)
		//
		// We have `test∕with` so far; grab `·many·dots∕main∕imported` as well.
		pkgEnd := periodIdx
		lastAsmPeriod := -1
		for i := pkgEnd + asmPeriodLen; i <= len(remaining); {
			c, size := utf8.DecodeRune(remaining[i:])
			if c == asmPeriod {
				lastAsmPeriod = i
			} else if !unicode.IsLetter(c) && c != '_' && c != asmSlash && !unicode.IsDigit(c) {
				if lastAsmPeriod > 0 {
					pkgEnd = lastAsmPeriod
				}
				break
			}
			i += size
		}
		asmPkgPath := string(remaining[pkgStart:pkgEnd])

		// A middle dot names an assembly symbol only when a Go identifier
		// follows it. Anything else is program text: a block comment may
		// separate words · like this, and the dot there must be kept
		// verbatim rather than hashed with an empty name.
		afterDot := remaining[pkgEnd+asmPeriodLen:]
		nameEnd := 0
		for nameEnd < len(afterDot) {
			c, size := utf8.DecodeRune(afterDot[nameEnd:])
			if !unicode.IsLetter(c) && c != '_' && !unicode.IsDigit(c) {
				break
			}
			nameEnd += size
		}
		if nameEnd == 0 {
			buf.Write(remaining[:pkgEnd+asmPeriodLen])
			remaining = afterDot
			continue
		}
		name := string(afterDot[:nameEnd])

		// Write the bytes before our unqualified `·foo` or qualified `pkg·foo`.
		buf.Write(remaining[:pkgStart])

		// If the name was qualified, fetch the package, and write the
		// obfuscated import path if needed.
		lpkg := tf.curPkg
		if asmPkgPath != "" {
			if asmPkgPath != tf.curPkg.Name {
				goPkgPath := asmPkgPath
				goPkgPath = strings.ReplaceAll(goPkgPath, string(asmPeriod), string(goPeriod))
				goPkgPath = strings.ReplaceAll(goPkgPath, string(asmSlash), string(goSlash))
				var err error
				lpkg, err = listPackage(tf.curPkg, goPkgPath)
				if errors.Is(err, ErrNotFound) {
					// Assembly qualifiers need not name Go packages, as with
					// Arrow's clib·_memcpy. Preserve these custom symbols.
					buf.Write(remaining[pkgStart : pkgEnd+asmPeriodLen])
					remaining = remaining[pkgEnd+asmPeriodLen:]
					continue
				}
				if err != nil {
					panic(err) // shouldn't happen
				}
			}
			if lpkg.toObfuscate() {
				obfuscatedPath := lpkg.obfuscatedImportPath()
				if obfuscatedPath == lpkg.ImportPath {
					// Keep the assembly spelling (Unicode slash/period) when the
					// package path is intentionally preserved.
					buf.WriteString(asmPkgPath)
				} else {
					// Hashed import paths currently contain no slashes.
					buf.WriteString(obfuscatedPath)
				}
			} else {
				buf.WriteString(asmPkgPath)
			}
		}

		// Write the middle dot and advance the remaining slice.
		buf.WriteRune(asmPeriod)
		remaining = afterDot[nameEnd:]

		if lpkg.toObfuscate() && !isToolchainNameDependency(lpkg.baseImportPath(), name) {
			newName := hashWithPackage(lpkg, name)
			if flagDebug { // TODO(mvdan): remove once https://go.dev/issue/53465 if fixed
				log.Printf("asm name %q hashed with %x to %q", name, tf.curPkg.GarbleActionID, newName)
			}
			buf.WriteString(newName)
		} else {
			buf.WriteString(name)
		}
	}
}

// asmIncludes copies the local headers which an assembly file includes into the
// package's garbled source directory, and rewrites the names inside them.
//
// One value is used for the duration of one transformAsm pass, but a package
// has one pass per assembly file, so copies are also detected on disk: a header
// which an earlier assembly file already copied with the same content is reused.
type asmIncludes struct {
	tf             *transformer
	pkgDir         string
	sourceDir      string            // directory of the assembly input
	includeDirs    []string          // assembler -I directories, in search order
	names          map[string]string // include path to copied name, or missingHeader
	reserved       map[string]bool   // copy names chosen for headers being rewritten
	debugArtifacts *cachedDebugArtifacts
}

// asmIncludeDirs returns the assembler's -I include directories in the order
// cmd/asm searches them. cmd/go passes the generated and Go include directories
// first and then the user's -asmflags, so the order of the flag list is the
// search order. As in the assembler's flag package, both -I and --I are
// accepted, with the value joined by "=" or in the next argument.
func asmIncludeDirs(flags []string) []string {
	var dirs []string
	for i := 0; i < len(flags); i++ {
		arg := flags[i]
		var dir string
		switch {
		case arg == "-I" || arg == "--I":
			if i+1 >= len(flags) {
				continue
			}
			i++
			dir = flags[i]
		case strings.HasPrefix(arg, "-I="):
			dir = strings.TrimPrefix(arg, "-I=")
		case strings.HasPrefix(arg, "--I="):
			dir = strings.TrimPrefix(arg, "--I=")
		default:
			continue
		}
		dirs = append(dirs, dir)
	}
	return dirs
}

func isGoIncludeDir(dir string) bool {
	if sharedCache == nil || sharedCache.GoEnv.GOROOT == "" {
		return false
	}
	goDir := filepath.Join(sharedCache.GoEnv.GOROOT, "pkg", "include")
	if filepath.Clean(dir) == goDir {
		return true
	}
	dirInfo, err := os.Stat(dir)
	if err != nil {
		return false
	}
	goInfo, err := os.Stat(goDir)
	if err != nil {
		return false
	}
	return os.SameFile(dirInfo, goInfo)
}

const missingHeader = "missing header path"

// copiedNameFile records the copies whose name is not simply "garbled_" plus the
// header's basename, so the second assembler pass can still archive them under
// their original name. It lives in the package's temporary directory, which both
// passes share, and is not part of the build.
const copiedNameFile = "garbled_include_names.txt"

// copy reads one include, rewrites the names in it and in the headers it
// includes, and copies it into the package's temporary directory. It returns the
// name to use in the #include line. A missing file is reported as missing, so
// the caller can leave a header provided by Go or the system alone.
func (ai *asmIncludes) copy(includePath string) (string, bool, error) {
	content, err := ai.readInclude(includePath)
	if errors.Is(err, fs.ErrNotExist) {
		return "", true, nil
	} else if err != nil {
		return "", false, err
	}

	basename := filepath.Base(includePath)
	if err := ai.debugArtifacts.recordSource(ai.tf.curPkg, basename, content); err != nil {
		return "", false, err
	}

	name, err := ai.planCopyName(includePath)
	if err != nil {
		return "", false, err
	}
	// A guarded header may include itself again before the assembler skips
	// the second include. The recursive include line still has to name this
	// copy, and cmd/asm decides whether the recursion is valid.
	ai.names[includePath] = name

	out, err := ai.rewrite(content)
	if err != nil {
		return "", false, err
	}

	if err := ai.writeCopy(includePath, name, out); err != nil {
		return "", false, err
	}
	if ai.debugArtifacts != nil {
		ai.debugArtifacts.GarbledFiles[basename] = out
	}
	return name, false, nil
}

// readInclude follows cmd/asm's search order for the top-level file and
// all nested includes. Return fs.ErrNotExist to leave generated and Go
// toolchain headers for the assembler to read unchanged.
func (ai *asmIncludes) readInclude(includePath string) ([]byte, error) {
	content, err := os.ReadFile(includePath)
	if err == nil {
		return content, nil
	}
	if ai.sourceDir != "" {
		content, err = os.ReadFile(filepath.Join(ai.sourceDir, includePath))
		if err == nil {
			return content, nil
		}
	}
	// cmd/go's empty placeholder is replaced after the -gensymabis pass.
	if filepath.Clean(includePath) == "go_asm.h" {
		return nil, fs.ErrNotExist
	}
	for _, dir := range ai.includeDirs {
		content, err = os.ReadFile(filepath.Join(dir, includePath))
		if err == nil {
			// A later -I may contain a header with the same name.
			if isGoIncludeDir(dir) {
				return nil, fs.ErrNotExist
			}
			return content, nil
		}
	}
	return nil, err
}

// asmScanPhase is how much of a preprocessor directive the lexer has read when
// the line ends. asmLineState.include continues a directive whose tokens a
// block comment separates, because that comment hides the newline which would
// otherwise end the statement.
type asmScanPhase int

const (
	asmNoDirective asmScanPhase = iota // not inside a preprocessor directive
	asmAfterHash                       // '#' read, the directive word not yet
	asmAfterWord                       // 'include' read, its operand not yet
)

// asmLineState carries the facts which cmd/asm/internal/lex keeps from one
// source line to the next and which decide whether a '#' starts a directive
// and how much of one it has read. The lexer skips whitespace and comments
// before the '#' token, so a directive may follow them; a newline inside a
// /* */ comment is part of the comment and is not returned as a token, so it
// does not begin a new statement, which is why a block comment opened after
// code keeps a '#' on a later line from being a directive.
type asmLineState struct {
	inComment bool         // a /* */ comment is open at the end of the previous line
	codeSeen  bool         // a token other than whitespace or a comment has been read
	phase     asmScanPhase // the directive which the line ends in the middle of
}

// include reports the include directive on this line, if any, as the byte range
// of its quoted operand, and leaves the state at the end of the line. cmd/asm
// reads '#' and then the next token, skipping the comments and whitespace in
// between, so the operand is all that has to be recognized: the caller replaces
// it in place and the directive keeps its spelling and the comments around it.
// Without this a header reached through such a spelling is neither copied nor
// rewritten, and the assembler falls back to the plaintext file in the package
// directory.
func (st *asmLineState) include(line string) (start, end int, ok bool) {
	// A newline which ends the line while a block comment is open is part of
	// the comment, so only a line that ends outside one begins a new statement.
	defer func() {
		if !st.inComment {
			st.codeSeen = false
			st.phase = asmNoDirective
		}
	}()
	dollar := false // the last non-space byte was $, so 'c' is a rune operand
	for i := 0; i < len(line); {
		if st.inComment {
			end := strings.Index(line[i:], "*/")
			if end < 0 {
				return start, end, ok // the comment continues on the next line
			}
			i += end + 2
			st.inComment = false
			continue
		}
		if st.phase != asmNoDirective {
			next, more := st.skipSpaceAndComments(line, i)
			if !more {
				return start, end, ok // the directive continues on the next line
			}
			i = next
			if st.phase == asmAfterHash {
				n := asmDirectiveWordLen(line[i:])
				st.phase = asmNoDirective
				if line[i:i+n] != "include" {
					st.codeSeen = true
				} else {
					st.phase = asmAfterWord
				}
				i += n
				continue
			}
			// asmAfterWord: the quoted file name of the include follows.
			st.phase = asmNoDirective
			st.codeSeen = true
			if line[i] != '"' {
				continue // cmd/asm expects a quoted path and rejects anything else
			}
			start, end, ok = i, asmQuoteEnd(line, i), true
			i = end
			continue
		}
		c := line[i]
		if c == ' ' || c == '	' || c == '\r' {
			i++
			continue
		}
		prevDollar := dollar
		dollar = c == '$'
		switch {
		case strings.HasPrefix(line[i:], "//"):
			return start, end, ok // the rest of the line is a comment
		case strings.HasPrefix(line[i:], "/*"):
			next, more := st.skipSpaceAndComments(line, i)
			if !more {
				return start, end, ok
			}
			i = next
		case c == '#' && !st.codeSeen:
			st.phase = asmAfterHash
			i++
		case c == '"' || (c == '\'' && prevDollar):
			st.codeSeen = true
			i = asmQuoteEnd(line, i)
		default:
			st.codeSeen = true
			i++
		}
	}
	return start, end, ok
}

// skipSpaceAndComments advances past the whitespace and comments which
// cmd/asm/internal/lex drops between the tokens of a directive, and reports
// whether text which is not part of a comment remains on the line. An
// unterminated /* */ comment leaves inComment set, because its newline belongs
// to the comment and the tokens before the newline continue after it.
func (st *asmLineState) skipSpaceAndComments(line string, i int) (next int, more bool) {
	for i < len(line) {
		switch {
		case line[i] == ' ' || line[i] == '\t' || line[i] == '\r':
			i++
		case strings.HasPrefix(line[i:], "//"):
			return len(line), false
		case strings.HasPrefix(line[i:], "/*"):
			end := strings.Index(line[i+2:], "*/")
			if end < 0 {
				st.inComment = true
				return len(line), false
			}
			i += 2 + end + 2
		default:
			return i, true
		}
	}
	return len(line), false
}

// asmDirectiveWordLen returns the length of the identifier which starts s, so
// that "include" is a whole directive word and not the prefix of "includedir" or
// "include_next", which cmd/asm rejects.
func asmDirectiveWordLen(s string) int {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || i > 0 && '0' <= c && c <= '9' {
			continue
		}
		return i
	}
	return len(s)
}

// rewrite copies the headers which src includes, rewrites the names in src and
// in those copies, and returns the result. A header may include another header
// which names package symbols or go_asm.h constants; it has to be copied and
// rewritten too, because the assembler resolves includes against the working
// directory and would otherwise read the plaintext file. A whole-line comment
// is kept, since it may be a directive such as //go:build; any other comment is
// discarded, except the two bytes inside a quoted operand or include path,
// which are program data.
func (ai *asmIncludes) rewrite(src []byte) ([]byte, error) {
	var out bytes.Buffer
	var state asmLineState
	for rest := src; len(rest) > 0; {
		line := rest
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			line, rest = rest[:i], rest[i+1:]
		} else {
			rest = nil
		}
		text := string(line)
		inComment := state.inComment // a block comment open before this line
		// Preprocessor lines to include another file, which cmd/asm accepts
		// behind whitespace or a comment, with or without whitespace between
		// '#' and the directive word, and with a comment between any of those
		// and the quoted name.
		// For example: #include "foo.h", # include "foo.h",
		// /* a note */ #include "foo.h" or #/* a note */include "foo.h"
		if start, end, ok := state.include(text); ok {
			name, found, err := ai.include(text[start:end])
			if err != nil {
				return nil, err
			}
			if !found {
				out.WriteString(text) // a header file provided by Go or the system
			} else {
				// Only the operand is replaced, so the directive keeps its
				// spelling and any comment around it.
				out.WriteString(text[:start])
				out.WriteString(strconv.Quote(name))
				out.WriteString(text[end:])
			}
			out.WriteByte('\n')
			continue
		}
		bare := text
		if i := asmCommentStart(line, inComment); i == 0 {
			// A whole-line comment may be a directive such as //go:build.
			out.WriteString(text)
			out.WriteByte('\n')
			continue
		} else if i > 0 {
			bare = text[:i]
		}
		// Anything else is regular assembly; replace function names.
		ai.tf.replaceAsmNames(&out, []byte(bare), inComment)
		out.WriteByte('\n')
	}
	return out.Bytes(), nil
}

// include resolves the file named by one #include directive and copies it. It
// returns the name to write in the directive, and false when the header does
// not exist, so the caller can leave a path provided by Go or the system
// alone. Each pass sees the same header again in a later file and a header in
// the headers it includes, so the outcome is remembered per include path.
func (ai *asmIncludes) include(quoted string) (string, bool, error) {
	quoted = strings.TrimSpace(quoted)
	includePath, err := strconv.Unquote(quoted)
	if err != nil { // note that strconv.Unquote errors do not include the input string
		return "", false, fmt.Errorf("cannot unquote %q: %v", quoted, err)
	}
	name, ok := ai.names[includePath]
	if !ok {
		var missing bool
		if name, missing, err = ai.copy(includePath); err != nil {
			return "", false, err
		}
		if missing {
			name = missingHeader
		}
		ai.names[includePath] = name
	}
	return name, name != missingHeader, nil
}

// planCopyName chooses the name a rewritten header will use. The different
// name ensures we don't use the unobfuscated file, and a name derived from the
// whole include path is used when another header already took the flat name.
// A name chosen here is fixed before the header is rewritten so a guarded
// recursive include can name the copy while it is still in progress.
func (ai *asmIncludes) planCopyName(includePath string) (string, error) {
	basename := filepath.Base(includePath)
	candidates := []string{
		"garbled_" + basename,
		"garbled_" + hashWithPackage(ai.tf.curPkg, includePath) + "_" + basename,
	}
	for i, name := range candidates {
		if ai.reserved[name] {
			continue
		}
		if i == 0 {
			// A file with the flat name may belong to another header or an
			// earlier pass; reserve the hashed name so this copy's name cannot
			// change after a recursive include has already named it.
			if _, err := os.Stat(filepath.Join(ai.pkgDir, name)); err == nil {
				continue
			} else if !errors.Is(err, fs.ErrNotExist) {
				return "", err
			}
		}
		ai.reserved[name] = true
		return name, nil
	}
	return "", fmt.Errorf("assembly include %q: no free name for %q", includePath, basename)
}

func (ai *asmIncludes) writeCopy(includePath, name string, content []byte) error {
	basename := filepath.Base(includePath)
	// The assembler's first pass runs before the compiler, so the package's
	// directory may not exist yet; [transformer.writeSourceFile] creates it for
	// the assembly file itself and this is the same directory.
	if err := os.MkdirAll(ai.pkgDir, 0o777); err != nil {
		return err
	}
	path := filepath.Join(ai.pkgDir, name)
	switch old, err := os.ReadFile(path); {
	case err == nil && bytes.Equal(old, content):
		return nil // an earlier assembly file of this package copied it
	case err == nil:
		return fmt.Errorf("assembly include %q: copy %q already holds different content", includePath, name)
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	if err := writeFileExclusive(path, content); err != nil {
		return err
	}
	if flagDebugDir != "" {
		// The debug tree archives an include under its basename.
		if err := writeDebugDirFile(debugDirGarbledSubdir, ai.tf.curPkg, basename, content); err != nil {
			return err
		}
	}
	if name != "garbled_"+basename {
		if err := ai.recordCopiedName(name, basename); err != nil {
			return err
		}
	}
	return nil
}

func (ai *asmIncludes) recordCopiedName(name, basename string) error {
	f, err := os.OpenFile(filepath.Join(ai.pkgDir, copiedNameFile), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o666)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "%s\t%s\n", name, basename)
	if err2 := f.Close(); err == nil {
		err = err2
	}
	return err
}

// copiedNames loads the name-to-basename map which [asmIncludes.writeCopy]
// recorded, so a copy with a distinct name is archived under its real basename.
func copiedNames(pkgDir string) map[string]string {
	data, err := os.ReadFile(filepath.Join(pkgDir, copiedNameFile))
	if err != nil {
		return nil
	}
	names := make(map[string]string)
	for _, line := range strings.Split(string(data), "\n") {
		if name, basename, ok := strings.Cut(line, "\t"); ok {
			names[name] = basename
		}
	}
	return names
}

// writeSourceFile is a mix between os.CreateTemp and os.WriteFile, as it writes a
// named source file in sharedTempDir given an input buffer.
//
// Note that the file is created under a directory tree following curPkg's
// import path, mimicking how files are laid out in modules and GOROOT.
func (tf *transformer) writeSourceFile(basename, obfuscated string, content []byte) (string, error) {
	// Uncomment for some quick debugging. Do not delete.
	// fmt.Fprintf(os.Stderr, "\n-- %s/%s --\n%s", curPkg.ImportPath, basename, content)

	if flagDebugDir != "" {
		if err := writeDebugDirFile(debugDirGarbledSubdir, tf.curPkg, basename, content); err != nil {
			return "", err
		}
	}
	// We use the obfuscated import path to hold the temporary files.
	// Assembly files do not support line directives to set positions,
	// so the only way to not leak the import path is to replace it.
	pkgDir := filepath.Join(sharedTempDir, tf.curPkg.obfuscatedSourceDir())
	if err := os.MkdirAll(pkgDir, 0o777); err != nil {
		return "", err
	}
	dstPath := filepath.Join(pkgDir, obfuscated)
	if err := writeFileExclusive(dstPath, content); err != nil {
		return "", err
	}
	return dstPath, nil
}

func (tf *transformer) transformCompile(args []string) ([]string, error) {
	flags, paths, listed := splitFlagsFromFiles(args, ".go")
	flags, err := tf.transformCoverageConfig(flags)
	if err != nil {
		return nil, err
	}
	debugArtifacts := newDebugArtifacts()
	if debugArtifacts != nil {
		for _, path := range paths {
			content, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			if err := debugArtifacts.recordSource(tf.curPkg, listedBasename(listed, path), content); err != nil {
				return nil, err
			}
		}
	}

	// We will force the linker to drop DWARF via -w, so don't spend time
	// generating it.
	flags = append(flags, "-dwarf=false")

	// The Go file paths given to the compiler are always absolute paths.
	files, err := parseFiles(tf.curPkg, "", paths)
	if err != nil {
		return nil, err
	}

	// Literal and control flow obfuscation uses math/rand, so seed it deterministically.
	randSeed := tf.curPkg.GarbleActionID[:]
	if flagSeed.present() {
		randSeed = flagSeed.bytes
	}
	// log.Printf("seeding math/rand with %x\n", randSeed)
	tf.obfRand = mathrand.New(mathrand.NewSource(int64(binary.BigEndian.Uint64(randSeed))))

	// Even if loadPkgCache below finds a direct cache hit,
	// other parts of garble still need type information to obfuscate.
	// We could potentially avoid this by saving the type info we need in the cache,
	// although in general that wouldn't help much, since it's rare for Go's cache
	// to miss on a package and for our cache to hit.
	// The go/ssa builder needs Selections and Instances; we build SSA for control
	// flow obfuscation, reflection, and non-standard packages whose calls may
	// forward values to a reflected interface implementation downstream.
	withSSAInfo := flagControlFlow || flagLiterals || tf.curPkg.hasDep("reflect") || !tf.curPkg.Standard
	compilerLang := flagValue(flags, "-lang")
	if tf.pkg, tf.info, err = typecheck(tf.curPkg, files, tf.origImporter, withSSAInfo, compilerLang); err != nil {
		return nil, err
	}
	if flagLiterals && tf.curPkg.baseImportPath() == "embed" {
		var patched bool
		for i, file := range files {
			if patchedBasename(listedBasename(listed, paths[i])) == "embed.go" {
				if err := patchEmbedPackage(file); err != nil {
					return nil, err
				}
				patched = true
			}
		}
		if !patched {
			return nil, fmt.Errorf("could not patch embed package: embed.go not found")
		}
		if tf.pkg, tf.info, err = typecheck(tf.curPkg, files, tf.origImporter, withSSAInfo, compilerLang); err != nil {
			return nil, err
		}
	}

	var (
		ssaPkg       *ssa.Package
		requiredPkgs []string
	)
	if flagControlFlow {
		if ctrlflow.HasDirective(files) {
			if tf.renamedPredeclared = renameShadowedPredeclaredDecls(files, tf.pkg, tf.info); len(tf.renamedPredeclared) > 0 {
				// The generated file is type checked before obfuscation with
				// the user scope still in place. A package-level declaration
				// named like a predeclared identifier shadows every generated
				// reference to it, so rename it and refresh the type info
				// before SSA and conversion use the names.
				if tf.pkg, tf.info, err = typecheck(tf.curPkg, files, tf.origImporter, withSSAInfo, compilerLang); err != nil {
					return nil, err
				}
			}
		}
		ssaPkg = ssaBuildPkg(tf.pkg, files, tf.info)

		newFileName, newFile, affectedFiles, err := ctrlflow.Obfuscate(fset, ssaPkg, files, paths, tf.obfRand)
		if err != nil {
			return nil, err
		}

		if newFile != nil {
			files = append(files, newFile)
			paths = append(paths, newFileName)
			for _, file := range affectedFiles {
				tf.useAllImports(file)
			}
			if tf.pkg, tf.info, err = typecheck(tf.curPkg, files, tf.origImporter, flagLiterals, compilerLang); err != nil {
				return nil, err
			}

			for _, imp := range newFile.Imports {
				path, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					panic(err) // should never happen
				}
				requiredPkgs = append(requiredPkgs, path)
			}
		}
	}

	if tf.curPkgCache, err = loadPkgCache(tf.curPkg, tf.pkg, files, tf.info, ssaPkg); err != nil {
		return nil, err
	}
	if flagLiterals && tf.curPkg.toObfuscate() {
		if err := tf.obfuscateEmbeds(files, flags); err != nil {
			return nil, err
		}
		flags, err = tf.obfuscateEmbedFiles(flags)
		if err != nil {
			return nil, err
		}
	}

	// These maps are not kept in pkgCache, since they are only needed to obfuscate curPkg.
	// Compute fieldToStruct first so runtime patches can use it.
	tf.fieldToStruct = computeFieldToStruct(tf.info)
	tf.validateMappedSymbolNames()

	if flagLiterals && tf.curPkg.toObfuscate() && !isRuntimePkgPath(tf.curPkg.baseImportPath()) {
		if tf.linkerVariableStrings, err = computeLinkerVariableStrings(tf.pkg, files, flagValue(flags, "-p") == "main", tf.renamedPredeclared); err != nil {
			return nil, err
		}
	}

	if len(tf.curPkg.SFiles) > 0 && tf.curPkg.toObfuscate() {
		if err := tf.saveGoAsmNames(); err != nil {
			return nil, err
		}
	}

	flags = alterTrimpath(flags)
	newImportCfg, err := tf.processImportCfg(flags, requiredPkgs)
	if err != nil {
		return nil, err
	}

	// Keep cmd/go's plugin path in sync with the linker's -pluginpath,
	// including the synthetic path it computes for named source files.
	if !tf.curPkg.isPluginMain() {
		flags = flagSetValue(flags, "-p", tf.curPkg.obfuscatedImportPath())
	}

	newPaths := make([]string, 0, len(files))
	runtimeStrippedByFile := make(map[string]map[string]bool)

	// Every file is transformed before any is printed, so the literal proxy
	// roots of the whole package can be declared in the first file the
	// compiler receives. Initialization runs the earliest declared variable
	// whose dependencies are ready, and Go's dependency analysis follows
	// function bodies, so an initializer in an earlier file that calls a
	// function defined in a later file depends on the root generated there.
	transformed := make([]*ast.File, len(files))
	basenames := make([]string, len(files))
	var literalRoots []ast.Decl
	for i, file := range files {
		basename := listedBasename(listed, paths[i])
		basenames[i] = basename
		// The per-file patches below match the package's own file names, but a
		// covered build compiles '<base>.cover.go' copies, so the rules have to
		// see the name of the file cmd/cover rewrote.
		patchName := patchedBasename(basename)
		log.Printf("obfuscating %s", basename)
		// A package rebuilt for a test binary carries a " [pkg.test]" suffix in
		// its import path, but it is the same package: the runtime-only patches
		// below have to reach that copy as well, or the linker and the runtime
		// disagree about the pclntab it reads at startup.
		switch tf.curPkg.baseImportPath() {
		case "runtime":
			if flagTiny {
				// strip unneeded runtime code
				strippedFunctions, strippedVMAName := stripRuntime(patchName, file)
				runtimeStrippedByFile[patchName] = strippedFunctions
				if patchName == "set_vma_name_linux.go" && sharedCache.GoEnv.GOOS == "linux" && !strippedVMAName {
					panic("runtime stripping rule did not match set_vma_name_linux.go:setVMAName")
				}
				tf.useAllImports(file)
			}
			if patchName == "symtab.go" {
				updateEntryOffset(file, entryOffKey(), tf.info)
			}
		case "internal/abi":
			if patchName == "symtab.go" {
				updateMagicValue(file, magicValue())
			}
		}
		if flagTiny {
			stripFatalMessages(tf.curPkg.baseImportPath(), file)
		}
		if err := tf.transformDirectives(file.Comments); err != nil {
			return nil, err
		}
		var roots []ast.Decl
		file, roots = tf.transformGoFile(file)
		literalRoots = append(literalRoots, roots...)
		file.Name.Name = tf.curPkg.obfuscatedPackageName()
		transformed[i] = file
	}
	if len(transformed) > 0 {
		literals.InsertRoots(transformed[0], literalRoots)
	}
	for i, file := range transformed {
		basename := basenames[i]
		src, err := printFile(tf.curPkg, file)
		if err != nil {
			return nil, err
		}

		// We hide Go source filenames via "//line" directives,
		// so there is no need to use obfuscated filenames here.
		if path, err := tf.writeSourceFile(basename, basename, src); err != nil {
			return nil, err
		} else {
			newPaths = append(newPaths, path)
		}
		if debugArtifacts != nil {
			// printFile prints into a shared buffer which the next file
			// overwrites, so the artifact must own its bytes.
			debugArtifacts.GarbledFiles[basename] = bytes.Clone(src)
		}
	}
	if src := tf.pluginReflectNames(); src != nil {
		basename := "_garble_plugin.go"
		path, err := tf.writeSourceFile(basename, basename, src)
		if err != nil {
			return nil, err
		}
		newPaths = append(newPaths, path)
		if debugArtifacts != nil {
			debugArtifacts.GarbledFiles[basename] = src
		}
	}
	if src := tf.depLinknames(); src != nil {
		// The go command ignores files with this prefix, so it cannot clash.
		basename := "_garble_linkname.go"
		path, err := tf.writeSourceFile(basename, basename, src)
		if err != nil {
			return nil, err
		}
		newPaths = append(newPaths, path)
		if debugArtifacts != nil {
			debugArtifacts.GarbledFiles[basename] = src
		}
	}
	if src, err := tf.depMethodLinknames(transformed); err != nil {
		return nil, err
	} else if src != nil {
		basename := "_garble_linkname_methods.go"
		path, err := tf.writeSourceFile(basename, basename, src)
		if err != nil {
			return nil, err
		}
		newPaths = append(newPaths, path)
		if debugArtifacts != nil {
			debugArtifacts.GarbledFiles[basename] = src
		}
	}
	if src := tf.mainLinknames(); src != nil {
		basename := "_garble_main_linkname.go"
		path, err := tf.writeSourceFile(basename, basename, src)
		if err != nil {
			return nil, err
		}
		newPaths = append(newPaths, path)
		if debugArtifacts != nil {
			debugArtifacts.GarbledFiles[basename] = src
		}
	}
	if tf.curPkg.baseImportPath() == "runtime" && flagTiny {
		validateDirectRuntimeStripping(runtimeStrippedByFile)
	}
	if err := debugArtifacts.save(tf.curPkg, debugCacheKindCompile); err != nil {
		return nil, err
	}
	flags = flagSetValue(flags, "-importcfg", newImportCfg)

	if tf.compilerMethodNames, err = writeCompilerMethodNames(tf.info, tf.curPkgCache.MethodNameConstants); err != nil {
		return nil, err
	}
	return append(flags, newPaths...), nil
}

// transformDirectives rewrites toolchain directives in comments to replace
// local names with their obfuscated versions.
func (tf *transformer) transformDirectives(comments []*ast.CommentGroup) error {
	for _, group := range comments {
		for _, comment := range group.List {
			dir, ok := ast.ParseDirective(token.NoPos, comment.Text)
			if !ok || dir.Tool != "go" {
				continue
			}
			switch dir.Name {
			case "linkname", "linknamestd":
				// We can have either just one argument:
				//
				//	//go:linkname localName
				//
				// Or two arguments, where the second may refer to a name in a
				// different package:
				//
				//	//go:linkname localName newName
				//	//go:linkname localName pkg.newName
				//
				// Go 1.27's //go:linknamestd takes the same arguments;
				// it only differs in relaxing the linker's checklinkname
				// restriction for references to standard library symbols.
				fields := ah.LinknameFields(comment.Text)
				if len(fields) < 2 {
					continue
				}
				localName := fields[1]
				scopeName := tf.predeclaredFreshName(localName)
				if obj := tf.pkg.Scope().Lookup(scopeName); obj != nil {
					if tf.linknamedGlobals == nil {
						tf.linknamedGlobals = make(map[types.Object]bool)
					}
					tf.linknamedGlobals[obj] = true
				}
				if len(fields) == 2 && tf.curPkg.linknamedByDep(localName) {
					fields = append(fields, tf.curPkg.baseImportPath()+"."+localName)
				}
				newName := ""
				if len(fields) == 3 {
					newName = fields[2]
				}
				switch newName {
				case "runtime.lastmoduledatap", "runtime.moduledataverify1":
					// Linknaming to the var and function above is used by github.com/bytedance/sonic/loader
					// to inject functions into the runtime, but that breaks as garble patches
					// the runtime to change the function header magic number.
					//
					// Given that Go is locking down access to runtime internals via go:linkname,
					// and what sonic does was never supported and is a hack,
					// refuse to build before the user sees confusing run-time panics.
					return fmt.Errorf("garble does not support packages with a //go:linkname to %s", newName)
				}

				localName, newName = tf.transformLinkname(localName, newName)
				fields[1] = localName
				if len(fields) == 3 {
					fields[2] = newName
				}

				if flagDebug { // TODO(mvdan): remove once https://go.dev/issue/53465 if fixed
					log.Printf("linkname %q changed to %q", comment.Text, strings.Join(fields, " "))
				}
				comment.Text = strings.Join(fields, " ")
			case "cgo_import_dynamic", "cgo_import_static":
				fields := strings.Fields(comment.Text)
				if len(fields) < 2 {
					continue
				}
				if localNamePart, ok := strings.CutPrefix(fields[1], tf.curPkg.baseImportPath()+"."); ok {
					fields[1] = tf.curPkg.obfuscatedImportPath() + "." + obfuscatedPackageObjectName(tf.curPkg, localNamePart)
				}
				comment.Text = strings.Join(fields, " ")
			}
		}
	}
	return nil
}

// pluginReflectNames returns a Go file for a plugin's main package that merges
// the plugin's reflection name table into the host's name replacer when the
// plugin loads, or nil for every other package.
//
// The host and the plugin are separate links, so the host's reflection name
// table never contains the plugin's own types. The linker writes the plugin's
// table into the symbol named here rather than into internal/abi's variable,
// which the host defines first and which the plugin's reads would otherwise
// resolve to.
func (tf *transformer) pluginReflectNames() []byte {
	if !tf.curPkg.isPluginMain() {
		return nil
	}
	abiPkg, err := listPackage(tf.curPkg, "internal/abi")
	if err != nil {
		return nil
	}
	tableSym := "go:garbleReflectNames." + tf.curPkg.ImportPath
	addSym := abiPkg.obfuscatedImportPath() + "." + obfuscatedPackageObjectName(abiPkg, "_originalNamesAdd")
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "package %s\n\nimport _ \"unsafe\"\n\n", tf.curPkg.obfuscatedPackageName())
	fmt.Fprintf(&buf, "//go:linkname _garblePluginNames %s\nvar _garblePluginNames string\n\n", tableSym)
	fmt.Fprintf(&buf, "//go:linkname _garbleAddReflectNames %s\nfunc _garbleAddReflectNames(string)\n\n", addSym)
	fmt.Fprintf(&buf, "func init() { _garbleAddReflectNames(_garblePluginNames) }\n")
	return buf.Bytes()
}

// depLinknames returns a Go file which emits the symbols linknamed by our
// dependencies under their original names, or nil if there are none.
// Symbols with a directive of their own are left to transformDirectives.
func (tf *transformer) depLinknames() []byte {
	var buf bytes.Buffer
	scope := tf.pkg.Scope()
	for _, name := range scope.Names() {
		obj := scope.Lookup(name)
		switch obj.(type) {
		case *types.Var, *types.Func:
		default:
			continue
		}
		sourceName := tf.predeclaredSourceName(name)
		if tf.linknamedGlobals[obj] || !tf.curPkg.linknamedByDep(sourceName) {
			continue
		}
		if tf.linknamedGlobals == nil {
			tf.linknamedGlobals = make(map[types.Object]bool)
		}
		tf.linknamedGlobals[obj] = true
		if buf.Len() == 0 {
			fmt.Fprintf(&buf, "package %s\n\nimport _ \"unsafe\"\n", tf.curPkg.obfuscatedPackageName())
		}
		fmt.Fprintf(&buf, "\n//go:linkname %s %s.%s\n", obfuscatedPackageObjectName(tf.curPkg, sourceName), tf.curPkg.baseImportPath(), sourceName)
	}
	return buf.Bytes()
}

// mainLinknames returns a Go file which keeps the pinned main-package linker
// names of declarations renamed to avoid shadowing generated literal decoder
// identifiers. Each declaration is renamed with the package identity, so the
// alias names it as the main package's local declaration and targets the
// original symbol other packages linkname.
func (tf *transformer) mainLinknames() []byte {
	if !(flagLiterals || flagControlFlow) || tf.curPkg.Name != "main" || tf.curPkg.ForTest != "" {
		return nil
	}
	var buf bytes.Buffer
	scope := tf.pkg.Scope()
	for _, name := range scope.Names() {
		obj := scope.Lookup(name)
		switch obj.(type) {
		case *types.Var, *types.Func:
		default:
			continue
		}
		if tf.linknamedGlobals[obj] || !tf.mainLinknamePredeclared(tf.predeclaredSourceName(name)) {
			continue
		}
		if buf.Len() == 0 {
			fmt.Fprintf(&buf, "package %s\n\nimport _ \"unsafe\"\n", tf.curPkg.obfuscatedPackageName())
		}
		sourceName := tf.predeclaredSourceName(name)
		fmt.Fprintf(&buf, "\n//go:linkname %s main.%s\n", hashWithPackage(tf.curPkg, sourceName), sourceName)
	}
	return buf.Bytes()
}

// parseLinknameMethodName splits "T.M" or "(*T).M" into its receiver name,
// pointer-receiver bit and method name.
func parseLinknameMethodName(name string) (recv string, pointer bool, method string) {
	if rest, ok := strings.CutPrefix(name, "(*"); ok {
		recv, method, _ = strings.Cut(rest, ").")
		return recv, true, method
	}
	recv, method, _ = strings.Cut(name, ".")
	return recv, false, method
}

// depMethodLinknames returns a Go file which defines the methods linknamed by
// our dependencies under their original symbols. A method declaration cannot
// carry a //go:linkname directive, so each such method gets a package-level
// wrapper whose linker symbol is the original method name. The wrappers call
// the obfuscated methods in the same package.
func (tf *transformer) depMethodLinknames(files []*ast.File) ([]byte, error) {
	pkg := tf.curPkg
	if !pkg.toObfuscate() || pkg.Name == "main" && pkg.ForTest == "" || len(pkg.SFiles) > 0 {
		return nil, nil
	}
	prefix := pkg.baseImportPath() + "."
	var targets []string
	for target, referrers := range sharedCache.LinknameReferrers {
		suffix, ok := strings.CutPrefix(target, prefix)
		if !ok || !isLinknameMethodName(suffix) || len(referrers) == 0 {
			continue
		}
		if slices.ContainsFunc(referrers, pkg.hasDep) {
			targets = append(targets, target)
		}
	}
	if len(targets) == 0 {
		return nil, nil
	}
	slices.Sort(targets)

	// Package-scope names and identifiers used in signatures must not collide
	// with the generated wrapper and parameter names.
	scopeNames := make(map[string]bool)
	for _, file := range files {
		for _, decl := range file.Decls {
			switch decl := decl.(type) {
			case *ast.FuncDecl:
				if decl.Recv == nil {
					scopeNames[decl.Name.Name] = true
				}
			case *ast.GenDecl:
				for _, spec := range decl.Specs {
					switch spec := spec.(type) {
					case *ast.ValueSpec:
						for _, name := range spec.Names {
							scopeNames[name.Name] = true
						}
					case *ast.TypeSpec:
						scopeNames[spec.Name.Name] = true
					}
				}
			}
		}
	}

	printExpr := func(expr ast.Expr, localAliases map[string]string) (string, error) {
		type rename struct {
			id  *ast.Ident
			old string
		}
		var renames []rename
		if len(localAliases) > 0 {
			ast.Inspect(expr, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				id, ok := sel.X.(*ast.Ident)
				if !ok {
					return true
				}
				if alias, ok := localAliases[id.Name]; ok && alias != id.Name {
					renames = append(renames, rename{id, id.Name})
					id.Name = alias
				}
				return true
			})
		}
		var buf bytes.Buffer
		cfg := printer.Config{Mode: printer.RawFormat}
		err := cfg.Fprint(&buf, fset, expr)
		for _, r := range renames {
			r.id.Name = r.old
		}
		if err != nil {
			return "", err
		}
		return buf.String(), nil
	}

	type importSpec struct {
		local string
		path  string
	}
	var (
		importLines []string
		seenImports = make(map[importSpec]bool)
		seenLines   = make(map[string]bool)
		wrappers    strings.Builder
		nextName    = 0
		pathAlias   = make(map[string]string)
		usedAlias   = make(map[string]bool)
		aliasSeq    = 0
	)
	// Each generated import gets its own alias, because two source files of
	// the package can import different packages under the same local name.
	aliasFor := func(path string) string {
		if alias, ok := pathAlias[path]; ok {
			return alias
		}
		for {
			alias := "gximport" + strconv.Itoa(aliasSeq)
			aliasSeq++
			if !usedAlias[alias] && !scopeNames[alias] {
				usedAlias[alias] = true
				pathAlias[path] = alias
				return alias
			}
		}
	}
	addImport := func(local, path string) {
		key := importSpec{local, path}
		if seenImports[key] {
			return
		}
		seenImports[key] = true
		line := path
		if local != "" {
			line = local + " " + path
		}
		if seenLines[line] {
			return
		}
		seenLines[line] = true
		importLines = append(importLines, line)
	}

	for _, target := range targets {
		suffix := strings.TrimPrefix(target, prefix)
		origRecv, pointer, origMethod := parseLinknameMethodName(suffix)
		obfRecv := obfuscatedPackageObjectName(pkg, origRecv)
		obfMethod := methodName(pkg, origMethod)

		var (
			declFile *ast.File
			declFunc *ast.FuncDecl
		)
		for _, file := range files {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Recv == nil || len(fn.Recv.List) != 1 || fn.Name.Name != obfMethod {
					continue
				}
				if fn.Type.TypeParams != nil && len(fn.Type.TypeParams.List) > 0 {
					continue // generic methods need type arguments in the symbol
				}
				recvType := fn.Recv.List[0].Type
				isPtr := false
				if star, ok := recvType.(*ast.StarExpr); ok {
					isPtr = true
					recvType = star.X
				}
				ident, ok := recvType.(*ast.Ident)
				if !ok || ident.Name != obfRecv || isPtr != pointer {
					continue
				}
				declFile, declFunc = file, fn
				break
			}
			if declFunc != nil {
				break
			}
		}
		if declFunc == nil {
			// A promoted, generic or interface method has no declaration of
			// its own in this package; leave it to the linker diagnostic.
			continue
		}

		localImports := make(map[string]string)
		type dotImport struct {
			path string
			orig string
		}
		var dotImports []dotImport
		for _, imp := range declFile.Imports {
			local := ""
			if imp.Name != nil {
				local = imp.Name.Name
			}
			switch local {
			case "_":
			case ".":
				orig := ""
				if pn := tf.info.PkgNameOf(imp); pn != nil {
					orig = pn.Imported().Path()
				}
				dotImports = append(dotImports, dotImport{path: imp.Path.Value, orig: orig})
			default:
				if local != "" {
					localImports[local] = imp.Path.Value
				}
			}
		}

		usedLocals := make(map[string]bool)
		usedDot := make(map[int]bool)
		usedIdents := make(map[string]bool)
		inspectType := func(expr ast.Expr) {
			ast.Inspect(expr, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.SelectorExpr:
					if ident, ok := n.X.(*ast.Ident); ok {
						if _, ok := localImports[ident.Name]; ok {
							usedLocals[ident.Name] = true
						}
					}
				case *ast.Ident:
					usedIdents[n.Name] = true
					obj := tf.info.ObjectOf(n)
					if obj == nil || obj.Pkg() == nil || obj.Pkg() == tf.pkg {
						return true
					}
					if _, ok := obj.(*types.PkgName); ok {
						return true
					}
					for i, imp := range dotImports {
						if imp.orig != "" && obj.Pkg().Path() == imp.orig {
							usedDot[i] = true
						}
					}
				}
				return true
			})
		}
		inspectType(declFunc.Recv.List[0].Type)
		for _, field := range declFunc.Type.Params.List {
			inspectType(field.Type)
		}
		if declFunc.Type.Results != nil {
			for _, field := range declFunc.Type.Results.List {
				inspectType(field.Type)
			}
		}

		avoids := make(map[string]bool, len(scopeNames)+len(usedIdents)+len(localImports))
		for name := range scopeNames {
			avoids[name] = true
		}
		for name := range usedIdents {
			avoids[name] = true
		}
		for name := range localImports {
			avoids[name] = true
		}
		for _, alias := range pathAlias {
			avoids[alias] = true
		}
		freshName := func(prefix string) string {
			for {
				name := prefix + strconv.Itoa(nextName)
				nextName++
				if !avoids[name] {
					avoids[name] = true
					return name
				}
			}
		}

		localAliases := make(map[string]string, len(usedLocals))
		for _, name := range slices.Sorted(maps.Keys(usedLocals)) {
			alias := aliasFor(localImports[name])
			localAliases[name] = alias
			addImport(alias, localImports[name])
		}
		for i := range usedDot {
			addImport(".", dotImports[i].path)
		}
		hasUnsafe := false
		for _, line := range importLines {
			if line == `"unsafe"` || strings.HasPrefix(line, `_ "unsafe"`) || strings.HasPrefix(line, `unsafe "unsafe"`) {
				hasUnsafe = true
				break
			}
		}
		if !hasUnsafe {
			addImport("_", `"unsafe"`)
		}

		recvTypeText, err := printExpr(declFunc.Recv.List[0].Type, localAliases)
		if err != nil {
			return nil, err
		}
		var (
			params []string
			args   []string
		)
		recvIdent := freshName("gx")
		params = append(params, recvIdent+" "+recvTypeText)
		for i, field := range declFunc.Type.Params.List {
			typeText, err := printExpr(field.Type, localAliases)
			if err != nil {
				return nil, err
			}
			isVariadic := false
			if _, ok := field.Type.(*ast.Ellipsis); ok {
				if count := len(field.Names); count > 1 || i != len(declFunc.Type.Params.List)-1 {
					// Not a call the wrapper can forward as one variadic argument.
					params = nil
					break
				}
				isVariadic = true
			}
			count := len(field.Names)
			if count == 0 {
				count = 1
			}
			for j := 0; j < count; j++ {
				name := freshName("gx")
				params = append(params, name+" "+typeText)
				if isVariadic {
					args = append(args, name+"...")
				} else {
					args = append(args, name)
				}
			}
		}
		if params == nil {
			continue
		}
		var results []string
		if declFunc.Type.Results != nil {
			for _, field := range declFunc.Type.Results.List {
				typeText, err := printExpr(field.Type, localAliases)
				if err != nil {
					return nil, err
				}
				count := len(field.Names)
				if count == 0 {
					count = 1
				}
				for j := 0; j < count; j++ {
					results = append(results, typeText)
				}
			}
		}

		wrapperName := freshName("garbleLinkname")
		fmt.Fprintf(&wrappers, "\n//go:linkname %s %s\nfunc %s(%s)", wrapperName, target, wrapperName, strings.Join(params, ", "))
		switch len(results) {
		case 0:
		case 1:
			wrappers.WriteString(" " + results[0])
		default:
			wrappers.WriteString(" (" + strings.Join(results, ", ") + ")")
		}
		wrappers.WriteString(" {\n")
		call := recvIdent + "." + declFunc.Name.Name + "(" + strings.Join(args, ", ") + ")"
		if len(results) > 0 {
			fmt.Fprintf(&wrappers, "	return %s\n", call)
		} else {
			fmt.Fprintf(&wrappers, "	%s\n", call)
		}
		wrappers.WriteString("}\n")
	}

	if wrappers.Len() == 0 {
		return nil, nil
	}
	slices.Sort(importLines)
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "package %s\n\n", pkg.obfuscatedPackageName())
	if len(importLines) > 0 {
		buf.WriteString("import (\n")
		for _, line := range importLines {
			fmt.Fprintf(&buf, "	%s\n", line)
		}
		buf.WriteString(")\n")
	}
	buf.WriteString(wrappers.String())
	return buf.Bytes(), nil
}

// listedTestVariant returns the listed external test package whose plain
// import path is path, or nil when the build contains no such package. Its
// test files live in the directory of the package under test, so it is never
// listed under its own import path, only as a variant of the tested package.
func listedTestVariant(path string) *listedPackage {
	if sharedCache == nil || sharedCache.ListedPackages == nil {
		return nil
	}
	for _, pkg := range sharedCache.ListedPackages.all() {
		if pkg.ForTest != "" && pkg.baseImportPath() == path {
			return pkg
		}
	}
	return nil
}

func (tf *transformer) transformLinkname(localName, newName string) (string, string) {
	originalLocal := localName
	localName = obfuscatedPackageObjectName(tf.curPkg, localName)
	if obj := tf.pkg.Scope().Lookup(tf.predeclaredFreshName(originalLocal)); obj != nil && tf.mainLinknameShadowed(obj) {
		switch obj.(type) {
		case *types.Var, *types.Func:
			localName = hashWithPackage(tf.curPkg, originalLocal)
		}
	}
	if newName == "" {
		return localName, ""
	}
	// Frozen snapshots keep the same runtime ABI. Resolve it against the
	// selected implementation, not an absent unversioned package listing.
	switch newName {
	case "crypto/internal/fips140.fatal", "crypto/internal/fips140.getIndicator", "crypto/internal/fips140.setIndicator":
		if pkg := fips140Package(); pkg != nil {
			name := strings.TrimPrefix(newName, "crypto/internal/fips140.")
			return localName, pkg.obfuscatedImportPath() + "." + hashWithPackage(pkg, name)
		}
		return localName, newName
	}
	// If the new name is of the form "pkgpath.Name", and we've obfuscated
	// "Name" in that package, rewrite the directive to use the obfuscated name.
	dotCnt := strings.Count(newName, ".")
	if dotCnt < 1 {
		// cgo-generated code uses linknames to made up symbol names,
		// which do not have a package path at all.
		// Replace the comment in case the local name was obfuscated.
		return localName, newName
	}
	switch newName {
	case "main.main", "main..inittask", "runtime..inittask":
		// The runtime uses some special symbols with "..".
		// We aren't touching those at the moment.
		return localName, newName
	}

	// The dot separating the package path from the name always comes after
	// the last slash, as the name cannot contain slashes. Skip any earlier
	// dots, which are part of the path itself, such as the domain name in
	// "golang.org/x/net/internal/http3_test.protocolSetHTTP3".
	pkgSplit := max(strings.LastIndex(newName, "/"), 0)
	var foreignName string
	var lpkg *listedPackage
	for {
		i := strings.Index(newName[pkgSplit:], ".")
		if i < 0 {
			// We couldn't find a prefix that matched a known package.
			// The linker's main path need not be in the listing. The receiver
			// stays plaintext, but exported methods must match interfaces in
			// other packages and use a hash that doesn't depend on main.
			// A pinned receiver type named like a predeclared identifier gets
			// the build-salted spelling main gives its declaration.
			if target, ok := strings.CutPrefix(newName, "main."); ok {
				if recv, name, ok := strings.Cut(target, "."); ok {
					renamedRecv, renamed := mainLinknameReceiverName(recv)
					if token.IsIdentifier(name) && token.IsExported(name) {
						return localName, "main." + renamedRecv + "." + obfuscatedMethodName(name)
					}
					if renamed {
						return localName, "main." + renamedRecv + "." + name
					}
				}
			}
			// Probably a made up name like above, but with a dot.
			return localName, newName
		}
		pkgSplit += i
		pkgPath := newName[:pkgSplit]
		pkgSplit++ // skip over the dot

		if strings.HasSuffix(pkgPath, "_test") {
			// runtime uses a go:linkname to metrics_test, which an ordinary
			// build does not contain, so that directive is left alone. A test
			// build does contain the external test package under this name,
			// listed as a variant of the package it tests, and garble
			// obfuscates that variant's symbols like any other package's.
			if lpkg = listedTestVariant(pkgPath); lpkg != nil {
				foreignName = newName[pkgSplit:]
				break
			}
			// A standard package names other standard packages freely, so a
			// test-only package which this build does not contain stays inert.
			// Any other package may exist in its own right under such a name,
			// so fall through to the ordinary lookup, which leaves made up
			// names alone.
			if tf.curPkg.Standard {
				continue
			}
		}

		var err error
		lpkg, err = listPackage(tf.curPkg, pkgPath)
		if err == nil {
			foreignName = newName[pkgSplit:]
			break
		}
		if errors.Is(err, ErrNotFound) {
			// No match; find the next dot.
			continue
		}
		if errors.Is(err, ErrNotDependency) {
			// Importing a package which already imports us would be a cycle;
			// it declares the symbol under its original name instead.
			importer, _ := sharedCache.ListedPackages.get(pkgPath)
			if importer != nil && importer.linknamedByDep(newName[pkgSplit:]) {
				return localName, newName
			}
			if importer != nil && importer.hasDep(tf.curPkg.baseImportPath()) &&
				(token.IsIdentifier(newName[pkgSplit:]) || isLinknameMethodName(newName[pkgSplit:])) {
				// An assembly-bearing target is excluded from linknamedByDep
				// because its own assembly keeps using the obfuscated symbol.
				// Rewrite the directive to that symbol as for a direct import.
				lpkg = importer
				foreignName = newName[pkgSplit:]
				break
			}
			fmt.Fprintf(os.Stderr,
				"//go:linkname refers to %s - add `import _ %q` for garble to find the package",
				newName, pkgPath)
			return localName, newName
		}
		panic(err) // shouldn't happen
	}

	if !lpkg.toObfuscate() || lpkg.linknamedByDep(foreignName) {
		// We're not obfuscating that package or name.
		return localName, newName
	}
	if isToolchainNameDependency(lpkg.baseImportPath(), foreignName) {
		// The declaration keeps its name, but the package path is obfuscated
		// like any other reference to it. Leaving the original path here emits
		// a directive pointing at a package which the build no longer contains,
		// which only shows up once the shim is reachable, such as the runtime's
		// sync/atomic wrappers under -race.
		return localName, lpkg.obfuscatedImportPath() + "." + foreignName
	}

	var newForeignName string
	if receiver, name, ok := strings.Cut(foreignName, "."); ok {
		// Handle both pkg/path.Receiver.method and pkg/path.(*Receiver).method.
		receiver, pointer := strings.CutPrefix(receiver, "(*")
		if pointer {
			receiver, _ = strings.CutSuffix(receiver, ")")
		}
		receiver = obfuscatedPackageObjectName(lpkg, receiver)
		if pointer {
			receiver = "(*" + receiver + ")"
		}
		name = methodName(lpkg, name)
		newForeignName = receiver + "." + name
	} else {
		// pkg/path.function
		newForeignName = hashWithPackage(lpkg, foreignName)
	}

	newName = lpkg.obfuscatedImportPath() + "." + newForeignName
	return localName, newName
}

// processImportCfg parses the importcfg file passed to a compile or link step.
// It also builds a new importcfg file to account for obfuscated import paths.
func (tf *transformer) processImportCfg(flags []string, requiredPkgs []string) (newImportCfg string, _ error) {
	importCfg := flagValue(flags, "-importcfg")
	if importCfg == "" {
		return "", fmt.Errorf("could not find -importcfg argument")
	}
	data, err := os.ReadFile(importCfg)
	if err != nil {
		return "", err
	}

	var packagefiles, importmaps [][2]string

	// using for track required but not imported packages
	var newIndirectImports map[string]bool
	if requiredPkgs != nil {
		newIndirectImports = make(map[string]bool)
		for _, pkg := range requiredPkgs {
			// unsafe is a special case, it's not a real dependency
			if pkg == "unsafe" {
				continue
			}

			newIndirectImports[pkg] = true
		}
	}

	for line := range strings.SplitSeq(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		verb, args, found := strings.Cut(line, " ")
		if !found {
			continue
		}
		key, value, found := strings.Cut(args, "=")
		if !found {
			continue
		}
		switch verb {
		case "importmap":
			importmaps = append(importmaps, [2]string{key, value})
		case "packagefile":
			packagefiles = append(packagefiles, [2]string{key, value})
			delete(newIndirectImports, key)
		}
	}

	// Produce the modified importcfg file.
	// This is mainly replacing the obfuscated paths.
	// Note that we range over maps, so this is non-deterministic, but that
	// should not matter as the file is treated like a lookup table.
	newCfg, err := os.CreateTemp(sharedTempDir, "importcfg")
	if err != nil {
		return "", err
	}
	for _, pair := range importmaps {
		beforePath, afterPath := pair[0], pair[1]
		lpkg, err := listPackage(tf.curPkg, beforePath)
		if err != nil {
			return "", err
		}
		if lpkg.toObfuscate() {
			// Note that beforePath is not the canonical path.
			// For beforePath="vendor/foo", afterPath and
			// lpkg.ImportPath can be just "foo".
			// Don't use obfuscatedImportPath here.
			beforePath = hashWithPackage(lpkg, beforePath)

			afterPath = lpkg.obfuscatedImportPath()
		}
		fmt.Fprintf(newCfg, "importmap %s=%s\n", beforePath, afterPath)
	}

	if len(newIndirectImports) > 0 {
		f, err := os.Open(filepath.Join(sharedTempDir, actionGraphFileName))
		if err != nil {
			return "", fmt.Errorf("cannot open action graph file: %v", err)
		}
		defer f.Close()

		var actions []struct {
			Mode    string
			Package string
			Objdir  string
		}
		if err := json.NewDecoder(f).Decode(&actions); err != nil {
			return "", fmt.Errorf("cannot parse action graph file: %v", err)
		}

		// theoretically action graph can be long, to optimise it process it in one pass
		// with an early exit when all the required imports are found
		for _, action := range actions {
			if action.Mode != "build" {
				continue
			}
			if ok := newIndirectImports[action.Package]; !ok {
				continue
			}

			packagefiles = append(packagefiles, [2]string{action.Package, filepath.Join(action.Objdir, "_pkg_.a")}) // file name hardcoded in compiler
			delete(newIndirectImports, action.Package)
			if len(newIndirectImports) == 0 {
				break
			}
		}

		if len(newIndirectImports) > 0 {
			return "", fmt.Errorf("cannot resolve required packages from action graph file: %v", requiredPkgs)
		}
	}

	for _, pair := range packagefiles {
		impPath, pkgfile := pair[0], pair[1]
		lpkg, err := listPackage(tf.curPkg, impPath)
		if err != nil {
			// TODO: it's unclear why an importcfg can include an import path
			// that's not a dependency in an edge case with "go test ./...".
			// See exporttest/*.go in testdata/scripts/test.txt.
			// For now, spot the pattern and avoid the unnecessary error;
			// the dependency is unused, so the packagefile line is redundant.
			// This still triggers as of go1.24.
			if strings.HasSuffix(tf.curPkg.ImportPath, ".test]") && strings.HasPrefix(tf.curPkg.ImportPath, impPath) {
				continue
			}
			return "", err
		}
		impPath = lpkg.obfuscatedImportPath()
		fmt.Fprintf(newCfg, "packagefile %s=%s\n", impPath, pkgfile)
	}

	// Uncomment to debug the transformed importcfg. Do not delete.
	// newCfg.Seek(0, 0)
	// io.Copy(os.Stderr, newCfg)

	if err := newCfg.Close(); err != nil {
		return "", err
	}
	return newCfg.Name(), nil
}

func (tf *transformer) useAllImports(file *ast.File) {
	if tf.usedAllImportsFiles == nil {
		tf.usedAllImportsFiles = make(map[*ast.File]bool)
	} else if ok := tf.usedAllImportsFiles[file]; ok {
		return
	}
	tf.usedAllImportsFiles[file] = true

	for _, imp := range file.Imports {
		if imp.Name != nil && imp.Name.Name == "_" {
			continue
		}

		pkgName := tf.info.PkgNameOf(imp)
		pkgScope := pkgName.Imported().Scope()
		var nameObj types.Object
		for _, name := range pkgScope.Names() {
			if obj := pkgScope.Lookup(name); obj.Exported() && isSafeForInstanceType(obj.Type()) {
				nameObj = obj
				break
			}
		}
		if nameObj == nil {
			// A package exporting only generic declarations cannot provide a
			// stand-alone reference here. Keep its initialization without
			// leaving an unused named import after the function moves.
			// The original type information identifies surviving uses after
			// control-flow conversion removed the annotated function body.
			used := false
			ast.Inspect(file, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				obj := tf.info.Uses[id]
				if obj == pkgName || (imp.Name != nil && imp.Name.Name == "." && obj != nil && obj.Pkg() == pkgName.Imported()) {
					used = true
				}
				return true
			})
			if !used {
				imp.Name = ast.NewIdent("_")
			}
			continue
		}
		spec := &ast.ValueSpec{Names: []*ast.Ident{ast.NewIdent("_")}}
		decl := &ast.GenDecl{Specs: []ast.Spec{spec}}

		nameIdent := ast.NewIdent(nameObj.Name())
		var nameExpr ast.Expr = nameIdent
		// PkgNameOf keeps the original package name, while literal obfuscation
		// may have given a shadowing binding a fresh explicit alias.
		localName := pkgName.Name()
		if imp.Name != nil {
			localName = imp.Name.Name
		}
		if localName != "." {
			nameExpr = &ast.SelectorExpr{
				X:   ast.NewIdent(localName),
				Sel: nameIdent,
			}
		}

		switch nameObj.(type) {
		case *types.Const:
			// const _ = <value>
			decl.Tok = token.CONST
			spec.Values = []ast.Expr{nameExpr}
		case *types.Var, *types.Func:
			// var _ = <value>
			decl.Tok = token.VAR
			spec.Values = []ast.Expr{nameExpr}
		case *types.TypeName:
			// var _ <type>
			decl.Tok = token.VAR
			spec.Type = nameExpr
		default:
			continue // skip *types.Builtin and others
		}

		// Ensure that types.Info.Uses is up to date.
		tf.info.Uses[nameIdent] = nameObj
		file.Decls = append(file.Decls, decl)
	}
}

// hiddenMethod looks up the method that would be promoted without the
// field's name. Keep the embedding itself, since it can promote a method
// named after its own type. The pointer lookup also covers pointer receivers.
func hiddenMethod(strct *types.Struct, field *types.Var) *types.Func {
	var embedded []*types.Var
	for f := range strct.Fields() {
		if !f.Embedded() {
			continue
		}
		if f.Name() == field.Name() {
			f = types.NewField(f.Pos(), f.Pkg(), "_", f.Type(), true)
		}
		embedded = append(embedded, f)
	}
	if len(embedded) == 0 {
		return nil
	}
	typ := types.NewPointer(types.NewStruct(embedded, nil))
	obj, _, _ := types.LookupFieldOrMethod(typ, true, field.Pkg(), field.Name())
	fn, _ := obj.(*types.Func)
	return fn
}

// A field hiding a promoted method must keep the method's spelling, or
// renaming it changes the method set. All other fields follow the embedded
// type or alias, or the struct hash for an ordinary named field.
func obfuscatedFieldName(from *listedPackage, strct *types.Struct, field *types.Var) string {
	if fn := hiddenMethod(strct, field); fn != nil {
		if fn.Pkg() == nil {
			return fn.Name() // the predeclared error interface
		}
		return methodName(listedPackageFor(from, fn.Pkg().Path()), fn.Name())
	}
	if field.Embedded() {
		return embeddedTypeName(from, field)
	}
	return hashWithStruct(strct, field)
}

func embeddedTypeName(from *listedPackage, field *types.Var) string {
	tname := namedType(field.Type())
	if tname == nil || tname.Pkg() == nil {
		return field.Name()
	}
	return obfuscatedPackageObjectName(listedPackageFor(from, tname.Pkg().Path()), tname.Name())
}

// listedPackageFor resolves the listed package of path from the package being
// transformed, which may name the same package under a test variant path.
func listedPackageFor(from *listedPackage, path string) *listedPackage {
	lpkg, err := listPackage(from, path)
	if err != nil {
		panic(err)
	}
	return lpkg
}

// obfuscatedObjectName returns obj's obfuscated name and whether it is obfuscated
// at all. It is the single source of truth for garble's name obfuscation, used by
// transformGoFile to rewrite identifiers and by "garble map" to report names.
//
// obj may belong to curPkg or any dependency, found via [listPackage]. tf.fieldToStruct
// must be populated when obj may be a struct field.
func (tf *transformer) obfuscatedObjectName(obj types.Object) (string, bool) {
	return tf.objectName(obj, false)
}

func (tf *transformer) objectName(obj types.Object, forSource bool) (string, bool) {
	pkg := obj.Pkg()
	if pkg == nil {
		return "", false // universe scope
	}
	name := obj.Name()
	if orig := tf.renamedPredeclared[name]; orig != "" && pkg == tf.pkg && obj.Parent() == pkg.Scope() {
		// Keep the obfuscated name the source spelling produces, because
		// other packages' linkname targets hash that spelling.
		name = orig
	}
	if fn, ok := obj.(*types.Func); ok && fn.Signature().Recv() != nil {
		lpkg, err := listPackage(tf.curPkg, pkg.Path())
		if err != nil {
			panic(err)
		}
		newName := methodName(lpkg, name)
		return newName, newName != name
	}

	path := pkg.Path()

	lpkg, err := listPackage(tf.curPkg, path)
	if err != nil {
		panic(err) // shouldn't happen
	}
	if !lpkg.toObfuscate() {
		return "", false // we're not obfuscating this package
	}
	if isToolchainNameDependency(path, name) {
		return "", false
	}
	// plugin.Lookup resolves exported functions and variables by name.
	if obj.Exported() && obj.Parent() == pkg.Scope() && lpkg.isPluginMain() {
		switch obj.(type) {
		case *types.Func, *types.Var:
			return "", false
		}
	}
	debugName := "variable"

	// log.Printf("%s: %#v %T", fset.Position(node.Pos()), node, obj)
	switch obj := obj.(type) {
	case *types.Var:
		if obj.IsField() {
			debugName = "field"
			// From this point on, we deal with struct fields.

			// Fields don't get hashed with the package's action ID.
			// They get hashed with the type of their parent struct.
			// This is because one struct can be converted to another,
			// as long as the underlying types are identical,
			// even if the structs are defined in different packages.
			//
			// TODO: Consider only doing this for structs where all
			// fields are exported. We only need this special case
			// for cross-package conversions, which can't work if
			// any field is unexported. If that is done, add a test
			// that ensures unexported fields from different
			// packages result in different obfuscated names.
			originObj := obj.Origin()
			strct := tf.fieldToStruct[originObj]
			if strct == nil {
				panic("could not find struct for field " + name)
			}
			newName := obfuscatedFieldName(tf.curPkg, strct, originObj)
			if flagDebug { // TODO(mvdan): remove once https://go.dev/issue/53465 if fixed
				log.Printf("%s %q hashed with struct fields to %q", debugName, name, newName)
			}
			return newName, newName != name
		}
		if tf.mainLinknameShadowed(obj) {
			return hashWithPackage(tf.curPkg, name), true
		}
		if pkg == tf.pkg && obj.Parent() == pkg.Scope() &&
			name != tf.coverageNames.MetaVar && name != tf.coverageNames.PkgIdVar {
			if mapped := tf.coverageCounterName(name); mapped != "" {
				return mapped, true
			}
		}
		// A non-field variable is always obfuscated; fall through to hashing.

	case *types.Const:
		debugName = "constant"
		if tf.mainLinknameShadowed(obj) {
			return hashWithPackage(tf.curPkg, name), true
		}
	case *types.TypeName:
		debugName = "type"
		if tf.mainLinknameShadowed(obj) {
			return mainLinknameTypeName(name), true
		}
	case *types.Func:
		debugName = "func"
		if forSource && renameFunctionAtEmission(lpkg, name) {
			return "", false
		}
		if tf.mainLinknameShadowed(obj) {
			return hashWithPackage(tf.curPkg, name), true
		}
		// The compiler and linker recognize package initialization and the
		// executable entry point. Test discovery has already happened in
		// cmd/go; its generated references are transformed along with tests.
		if name == "init" || name == "main" && pkg.Name() == "main" {
			return "", false
		}
	default:
		return "", false // we only want to rename the above
	}

	newName := obfuscatedPackageObjectName(lpkg, name)
	// TODO: probably move the debugf lines inside the hash funcs
	if flagDebug { // TODO(mvdan): remove once https://go.dev/issue/53465 if fixed
		log.Printf("%s %q hashed with %x… to %q", debugName, name, lpkg.GarbleActionID[:4], newName)
	}
	return newName, true
}

// staticLiteralInits returns the package-scope variables whose initializer must
// keep its compile-time constant value. The compiler names the coverage
// metadata variable in the -coveragecfg file, marks it read-only, and hands its
// address to runtime.addCovMeta, so decoding that array at initialization time
// would store into read-only data.
func (tf *transformer) staticLiteralInits() map[*types.Var]bool {
	name := tf.coverageNames.MetaVar
	if name == "" {
		return nil
	}
	obj, ok := tf.pkg.Scope().Lookup(name).(*types.Var)
	if !ok {
		return nil
	}
	return map[*types.Var]bool{obj: true}
}

// The patched compiler consumes this prefix before checking struct identity
// or writing export data. Keep the original type expression in its scope,
// even when it mentions a local type or an enclosing type parameter.
const embeddedNamePrefix = "\x00garble:embed:"

func (tf *transformer) markEmbeddedFields(node *ast.StructType) {
	typ := tf.info.TypeOf(node)
	if typ == nil {
		return // generated after type checking
	}
	strct := typ.Underlying().(*types.Struct)
	index := 0
	for _, decl := range node.Fields.List {
		if len(decl.Names) > 0 {
			index += len(decl.Names)
			continue
		}
		field := strct.Field(index)
		tag := strct.Tag(index)
		index++
		name := obfuscatedFieldName(tf.curPkg, strct, field)
		// Escape a real tag starting with the prefix by wrapping it once.
		if name == embeddedTypeName(tf.curPkg, field) && !strings.HasPrefix(tag, embeddedNamePrefix) {
			continue
		}
		tf.hasEmbeddedNames = true
		decl.Tag = &ast.BasicLit{
			ValuePos: decl.Type.End(),
			Kind:     token.STRING,
			Value:    strconv.Quote(embeddedNamePrefix + name + "\x00" + tag),
		}
	}
}

// transformGoFile obfuscates the provided Go syntax file and returns the
// generated literal proxy roots which still need a declaration site.
func (tf *transformer) transformGoFile(file *ast.File) (*ast.File, []ast.Decl) {
	var literalRoots []ast.Decl
	// Only obfuscate the literals here if the flag is on
	// and if the package in question is to be obfuscated.
	//
	// We can't obfuscate literals in the runtime and its dependencies,
	// because obfuscated literals sometimes escape to heap,
	// and that's not allowed in the runtime itself.
	if flagLiterals && tf.curPkg.toObfuscate() && !isRuntimePkgPath(tf.curPkg.baseImportPath()) {
		var original map[ast.Decl]bool
		path := tf.curPkg.baseImportPath()
		if path == "crypto/internal/fips140" || strings.HasPrefix(path, "crypto/internal/fips140/") {
			original = make(map[ast.Decl]bool, len(file.Decls))
			for _, decl := range file.Decls {
				original[decl] = true
			}
		}
		var inits []literals.GlobalInit
		file, literalRoots, inits = literals.ObfuscateWithGlobalInits(tf.obfRand, file, tf.info, tf.linkerVariableStrings, tf.embeddedValues, tf.staticLiteralInits(), randomName, tf.curPkgCache.PureConstructors)
		if original != nil {
			// FIPS packages initialize before the integrity check, so their
			// roots become on-demand factories rather than package variables
			// and nothing remains whose declaration order matters.
			literals.InsertRoots(file, literalRoots)
			localizeFIPSProxies(file, original)
			literalRoots = nil
		}
		tf.literalGlobalInits = append(tf.literalGlobalInits, inits...)

		// some imported constants might not be needed anymore, remove unnecessary imports
		tf.useAllImports(file)
	}

	pre := func(cursor *astutil.Cursor) bool {
		if st, ok := cursor.Node().(*ast.StructType); ok {
			tf.markEmbeddedFields(st)
			return true
		}
		node, ok := cursor.Node().(*ast.Ident)
		if !ok {
			return true
		}
		name := node.Name
		if name == "_" {
			return true // unnamed remains unnamed
		}
		obj := tf.info.ObjectOf(node)
		if obj == nil {
			_, isImplicit := tf.info.Defs[node]
			_, parentIsFile := cursor.Parent().(*ast.File)
			if !isImplicit || parentIsFile {
				// We only care about nil objects in the switch scenario below.
				return true
			}
			// In a type switch like "switch foo := bar.(type) {",
			// "foo" is being declared as a symbolic variable,
			// as it is only actually declared in each "case SomeType:".
			//
			// As such, the symbolic "foo" in the syntax tree has no object,
			// but it is still recorded under Defs with a nil value.
			// We still want to obfuscate that syntax tree identifier,
			// so if we detect the case, create a dummy types.Var for it.
			//
			// Note that "package mypkg" also denotes a nil object in Defs,
			// and we don't want to treat that "mypkg" as a variable,
			// so avoid that case by checking the type of cursor.Parent.
			obj = types.NewVar(node.Pos(), tf.pkg, name, nil)
		}
		if vr, ok := obj.(*types.Var); ok && vr.Embedded() && tf.info.Defs[node] == vr {
			// The declaration spells the type. Selectors and keyed literals
			// use the field name, which can differ when it hides a method.
			tname := namedType(obj.Type())
			if tname == nil {
				return true // unnamed type (probably a basic type, e.g. int)
			}
			obj = tname
		}

		if newName, ok := tf.objectName(obj, true); ok {
			node.Name = newName
		}
		return true
	}
	post := func(cursor *astutil.Cursor) bool {
		imp, ok := cursor.Node().(*ast.ImportSpec)
		if !ok {
			return true
		}
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			panic(err) // should never happen
		}
		// We're importing an obfuscated package.
		// Replace the import path with its obfuscated version.
		lpkg, err := listPackage(tf.curPkg, path)
		if err != nil {
			panic(err) // should never happen
		}
		// Note that a main package is imported via its original import path.
		imp.Path.Value = strconv.Quote(lpkg.obfuscatedImportPath())
		// If the import was unnamed, give it the name of the
		// original package name, to keep references working.
		if imp.Name == nil {
			imp.Name = &ast.Ident{
				NamePos: imp.Path.ValuePos, // ensure it ends up on the same line
				Name:    lpkg.Name,
			}
		}
		return true
	}

	return astutil.Apply(file, pre, post).(*ast.File), literalRoots
}

func (tf *transformer) transformLink(args []string) ([]string, error) {
	// We can't split by the ".a" extension, because cached object files
	// lack any extension.
	flags, args := splitFlagsFromArgs(args, linkerBooleanFlags)

	newImportCfg, err := tf.processImportCfg(flags, nil)
	if err != nil {
		return nil, err
	}

	// Make sure -X works with obfuscated identifiers. With -literals,
	// ordinary packages receive forwarded assignments during compilation
	// instead; assignments cmd/go adds only to the link invocation keep their
	// retargeted flag.
	var forwardedXTargets map[string]bool
	if flagLiterals {
		xvals, err := forwardedLinkerVariables()
		if err != nil {
			return nil, err
		}
		forwardedXTargets = make(map[string]bool, len(xvals))
		for _, val := range xvals {
			if fullName, _, found := strings.Cut(val, "="); found {
				forwardedXTargets[fullName] = true
			}
		}
	}
	xflags := slices.Collect(flagValues(flags, "-X"))
	var keptFlags []string
	for i := 0; i < len(flags); i++ {
		if flags[i] == "-X" && i+1 < len(flags) {
			i++
			continue
		}
		if strings.HasPrefix(flags[i], "-X=") {
			continue
		}
		keptFlags = append(keptFlags, flags[i])
	}
	flags = keptFlags
	for _, val := range xflags {
		flags = append(flags, "-X="+val)
		// val is in the form of "foo.com/bar.name=value".
		fullName, stringValue, found := strings.Cut(val, "=")
		if !found {
			continue // invalid
		}

		// fullName is "foo.com/bar.name"
		i := strings.LastIndexByte(fullName, '.')
		if i < 0 {
			continue // invalid; let cmd/link report it
		}
		path, name := fullName[:i], fullName[i+1:]

		// If the package path is "main", it's the current top-level
		// package we are linking. Otherwise, resolve the package through
		// listPackage, which prefers the test variant of a package that the
		// test binary actually depends on. A direct map lookup would pick
		// the non-variant entry, whose obfuscated names do not exist in the
		// binary, so the -X assignment would be silently ignored by cmd/link.
		lpkg := tf.curPkg
		if path != "main" {
			var err error
			lpkg, err = listPackage(tf.curPkg, path)
			if err != nil {
				// Perhaps a typo, perhaps not part of the build.
				// cmd/link ignores those, so we should too.
				continue
			}
		}
		if flagLiterals && lpkg.toObfuscate() && !isRuntimePkgPath(lpkg.baseImportPath()) && forwardedXTargets[fullName] {
			// Compilation already injected the value. Leaving either spelling
			// here would add a plaintext string to the binary. cmd/go adds
			// some assignments, such as testing.testBinary=1, only to the
			// test main's link flags, so keep the retargeted flag when the
			// compiler never saw the assignment.
			flags = flags[:len(flags)-1]
			continue
		}
		newName := hashWithPackage(lpkg, name)
		flags = append(flags, fmt.Sprintf("-X=%s.%s=%s", lpkg.obfuscatedImportPath(), newName, stringValue))
	}

	// Starting in Go 1.17, Go's version is implicitly injected by the linker.
	// It's the same method as -X, so we can override it with an extra flag.
	flags = append(flags, "-X=runtime.buildVersion=unknown")

	// Ensure we strip the -buildid flag, to not leak any build IDs for the
	// link operation or the main package's compilation.
	flags = flagSetValue(flags, "-buildid", "")

	// Clearing Go's build ID is not enough when linking externally,
	// as the C toolchain adds one of its own, such as ELF's
	// .note.gnu.build-id. -B=none asks cmd/link for no native build ID.
	// macOS is the exception, as its dynamic linker refuses to load
	// binaries which lack an LC_UUID load command.
	if sharedCache.GoEnv.GOOS != "darwin" {
		flags = append(flags, "-B=none")
	}

	// Strip debug information and symbol tables.
	flags = append(flags, "-w", "-s")

	flags = flagSetValue(flags, "-importcfg", newImportCfg)

	return append(flags, args...), nil
}
