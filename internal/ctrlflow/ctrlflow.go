package ctrlflow

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"log"
	"math"
	mathrand "math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/tools/go/ast/astutil"
	"golang.org/x/tools/go/ssa"
	ah "mvdan.cc/garble/internal/asthelper"
	"mvdan.cc/garble/internal/ssa2ast"
)

const (
	mergedFileName = "GARBLE_controlflow.go"
	importPrefix   = "___garble_import"

	defaultBlockSplits   = 0
	defaultJunkJumps     = 0
	defaultFlattenPasses = 1
	defaultTrashBlocks   = 0

	maxBlockSplits   = math.MaxInt32
	maxJunkJumps     = 256
	maxFlattenPasses = 4
	maxTrashBlocks   = 1024

	minTrashBlockStmts = 1
	maxTrashBlockStmts = 32
)

type directiveParamMap map[string]string

func (m directiveParamMap) GetInt(name string, def, max int) (int, error) {
	rawVal, ok := m[name]
	if !ok {
		return def, nil
	}

	if rawVal == "max" {
		return max, nil
	}

	val, err := strconv.Atoi(rawVal)
	if err != nil {
		return 0, fmt.Errorf("invalid flag %q format: %v", name, err)
	}
	if val > max {
		return 0, fmt.Errorf("too big flag %q value: %d (max: %d)", name, val, max)
	}
	return val, nil
}

func (m directiveParamMap) StringSlice(name string) []string {
	rawVal, ok := m[name]
	if !ok {
		return nil
	}

	return strings.Split(rawVal, ",")
}

// parseDirective parses a "//garble:controlflow" comment and returns a map of directive parameters.
// Each parameter should be in the form "key=value" or "key"
func parseDirective(comment string) (directiveParamMap, bool) {
	dir, ok := ast.ParseDirective(token.NoPos, comment)
	if !ok || dir.Tool != "garble" || dir.Name != "controlflow" {
		return nil, false
	}

	fields := strings.Fields(dir.Args)
	if len(fields) == 0 {
		return nil, true
	}
	m := make(map[string]string)
	for _, v := range fields {
		key, value, _ := strings.Cut(v, "=")
		m[key] = value
	}
	return m, true
}

// HasDirective reports whether any declaration carries a controlflow
// directive. Preparing a package before SSA construction uses it to decide
// whether generated references can be affected at all.
func HasDirective(files []*ast.File) bool {
	for _, file := range files {
		for _, decl := range file.Decls {
			funcDecl, ok := decl.(*ast.FuncDecl)
			if !ok || funcDecl.Doc == nil || funcDecl.Body == nil {
				continue
			}
			for _, comment := range funcDecl.Doc.List {
				if _, hasDirective := parseDirective(comment.Text); hasDirective {
					return true
				}
			}
		}
	}
	return false
}

// unsupportedRange reports why fn or a nested function needs native range
// semantics. go/ssa lowers a range-over-func loop with a defer using a synthetic
// ssa:deferstack() call in the enclosing function and attaches the load of that
// cell to the deferred call as its DeferStack operand, because the loop body runs
// in a synthesized function. Neither the intrinsic call nor the operand has a
// source spelling, and writing the defer back into the body would attach it to
// that synthesized function instead of the enclosing frame, so the converted
// program would run the deferred calls at the wrong time.
func unsupportedRange(fn *ssa.Function) string {
	const deferReason = "a defer inside a range-over-func loop body cannot be converted back to source"
	pending := []*ssa.Function{fn}
	for len(pending) > 0 {
		fn := pending[len(pending)-1]
		pending = append(pending[:len(pending)-1], fn.AnonFuncs...)
		for _, block := range fn.Blocks {
			for _, instr := range block.Instrs {
				switch instr := instr.(type) {
				case *ssa.Range:
					if m, ok := ssa2ast.RangeType(instr.X.Type()).(*types.Map); ok && mayContainNaN(m.Key()) {
						return "map keys may contain NaN and cannot reliably be looked up"
					}
				case *ssa.Defer:
					// An ordinary defer's stack cell is lifted into registers and
					// its operand cleared; a cell that escaped keeps the operand.
					if instr.DeferStack != nil {
						return deferReason
					}
				case *ssa.Call:
					if builtin, ok := instr.Call.Value.(*ssa.Builtin); ok && strings.HasPrefix(builtin.Name(), "ssa:") {
						return deferReason
					}
				}
			}
		}
	}
	return ""
}

// The map iterator looks each key up again to detect deletion. A key
// containing NaN never compares equal to itself, even before deletion.
func mayContainNaN(t types.Type) bool {
	switch t := t.Underlying().(type) {
	case *types.Basic:
		return t.Info()&(types.IsFloat|types.IsComplex) != 0
	case *types.Interface:
		return true
	case *types.Array:
		return t.Len() > 0 && mayContainNaN(t.Elem())
	case *types.Struct:
		for field := range t.Fields() {
			if field.Name() != "_" && mayContainNaN(field.Type()) {
				return true
			}
		}
	}
	return false
}

// freshPrefixes extends each generated prefix past the longest run of
// underscores that follows it in a user identifier. This keeps local names,
// labels and import aliases distinct from the original declarations and uses.
func freshPrefixes(files []*ast.File, pkg *types.Package, local, imp string) (string, string) {
	avoid := func(name string) {
		for _, prefix := range []*string{&local, &imp} {
			if rest, ok := strings.CutPrefix(name, *prefix); ok {
				n := len(rest) - len(strings.TrimLeft(rest, "_"))
				*prefix += strings.Repeat("_", n+1)
			}
		}
	}
	for _, name := range pkg.Scope().Names() {
		avoid(name)
	}
	for _, file := range files {
		for node := range ast.Preorder(file) {
			if id, ok := node.(*ast.Ident); ok {
				avoid(id.Name)
			}
		}
	}
	return local, imp
}

// generatedFileName returns the basename for the file which holds the converted
// declarations. The original source files and the generated one are written
// into the same temporary directory, so the generated name must not collide
// with any source file basename of the package. The default name is kept unless
// a source file already uses it.
func generatedFileName(fset *token.FileSet, files []*ast.File, paths []string) string {
	used := make(map[string]bool, len(files))
	for _, file := range files {
		if f := fset.File(file.Pos()); f != nil {
			used[strings.ToLower(filepath.Base(f.Name()))] = true
		}
	}
	// An overlay can give a compiler input a different basename from
	// the one recorded for source positions. Reserve both on every OS.
	for _, path := range paths {
		used[strings.ToLower(filepath.Base(path))] = true
	}
	name := mergedFileName
	for suffix := 1; used[strings.ToLower(name)]; suffix++ {
		name = fmt.Sprintf("%s_%d.go", strings.TrimSuffix(mergedFileName, ".go"), suffix)
	}
	return name
}

// Obfuscate obfuscates control flow of all functions with directive using control flattening.
// All obfuscated functions are removed from the original file and moved to the new one.
// Obfuscation can be customized by passing parameters from the directive, example:
//
// //garble:controlflow flatten_passes=1 junk_jumps=0 block_splits=0
// func someMethod() {}
//
// flatten_passes - controls number of passes of control flow flattening. Have exponential complexity and more than 3 passes are not recommended in most cases.
// junk_jumps - controls how many junk jumps are added. It does not affect final binary by itself, but together with flattening linearly increases complexity.
// block_splits - controls number of times largest block must be splitted. Together with flattening improves obfuscation of long blocks without branches.
func Obfuscate(fset *token.FileSet, ssaPkg *ssa.Package, files []*ast.File, paths []string, obfRand *mathrand.Rand) (newFileName string, newFile *ast.File, affectedFiles []*ast.File, err error) {
	var ssaFuncs []*ssa.Function
	var ssaParams []directiveParamMap
	var ssaDirectives [][]string
	initDecls := make(map[*ssa.Function]*ast.FuncDecl)
	funcConfig := ssa2ast.DefaultConfig()
	var importNamePrefix string

	for _, file := range files {
		affected := false
		for _, decl := range file.Decls {
			funcDecl, ok := decl.(*ast.FuncDecl)
			if !ok || funcDecl.Doc == nil {
				continue
			}
			// A declaration without a body is implemented elsewhere, such as in
			// assembly. It has no statements to convert, and it has to keep its
			// signature and its missing body for that implementation to be used.
			if funcDecl.Body == nil {
				continue
			}

			for _, comment := range funcDecl.Doc.List {
				params, hasDirective := parseDirective(comment.Text)
				if !hasDirective {
					continue
				}

				path, _ := astutil.PathEnclosingInterval(file, funcDecl.Pos(), funcDecl.Pos())
				ssaFunc := ssa.EnclosingFunction(ssaPkg, path)
				if ssaFunc == nil {
					panic("function exists in ast but not found in ssa")
				}
				if reason := unsupportedRange(ssaFunc); reason != "" {
					fmt.Fprintf(os.Stderr, "control flow obfuscation for %q is skipped: %s\n", ssaFunc, reason)
					continue
				}

				// Scan once before removing any parameters, results or captures.
				if len(ssaFuncs) == 0 {
					funcConfig.NamePrefix, importNamePrefix = freshPrefixes(files, ssaPkg.Pkg, funcConfig.NamePrefix, importPrefix)
				}
				ssaFuncs = append(ssaFuncs, ssaFunc)
				ssaParams = append(ssaParams, params)
				if funcDecl.Recv == nil && funcDecl.Name.Name == "init" {
					initDecls[ssaFunc] = funcDecl
				}

				// Compiler directives attach to the declaration they precede,
				// so they belong on the converted function. Keeping them on
				// the blanked stub drops their effect, such as the wasm export
				// or the escape contract, without any diagnostic. A linkname
				// stays on the blanked declaration: transformLinkname rewrites
				// its local name there to the converted function's spelling.
				var directives []string
				kept := funcDecl.Doc.List[:0]
				for _, comment := range funcDecl.Doc.List {
					dir, ok := ast.ParseDirective(token.NoPos, comment.Text)
					if ok && dir.Tool == "go" && dir.Name != "linkname" && dir.Name != "linknamestd" {
						directives = append(directives, comment.Text)
						continue
					}
					kept = append(kept, comment)
				}

				// cmd/compile attaches a pragma written between the func keyword
				// and the declared name or receiver opening parenthesis to the
				// declaration, but go/ast leaves that comment in File.Comments
				// outside Doc. Collect it with the doc directives so the
				// converted declaration keeps it, and remove it from the file so
				// printing cannot attach it to the following declaration.
				headerEnd := funcDecl.Name.Pos()
				if funcDecl.Recv != nil && funcDecl.Recv.Opening.IsValid() && funcDecl.Recv.Opening < headerEnd {
					headerEnd = funcDecl.Recv.Opening
				}
				for gi := 0; gi < len(file.Comments); gi++ {
					group := file.Comments[gi]
					remaining := group.List[:0]
					for _, comment := range group.List {
						if !(funcDecl.Pos() < comment.Pos() && comment.Pos() < headerEnd) {
							remaining = append(remaining, comment)
							continue
						}
						dir, ok := ast.ParseDirective(token.NoPos, comment.Text)
						if !ok || dir.Tool != "go" {
							remaining = append(remaining, comment)
							continue
						}
						if dir.Name == "linkname" || dir.Name == "linknamestd" {
							kept = append(kept, comment)
						} else {
							directives = append(directives, comment.Text)
						}
					}
					group.List = remaining
					if len(group.List) == 0 {
						file.Comments = append(file.Comments[:gi], file.Comments[gi+1:]...)
						gi--
					}
				}

				funcDecl.Doc.List = kept
				if len(kept) == 0 {
					funcDecl.Doc = nil
				}
				ssaDirectives = append(ssaDirectives, directives)

				log.Printf("detected function for controlflow %s (params: %v)", funcDecl.Name.Name, params)

				// Remove inplace function from original file
				// TODO: implement a complete function removal
				funcDecl.Name = ast.NewIdent("_")
				funcDecl.Body = ah.BlockStmt()
				funcDecl.Recv = nil
				funcDecl.Type = &ast.FuncType{Params: &ast.FieldList{}}
				affected = true

				break
			}
		}

		if affected {
			affectedFiles = append(affectedFiles, file)
		}
	}

	if len(ssaFuncs) == 0 {
		return
	}

	newFileName = generatedFileName(fset, files, paths)
	newFile = &ast.File{
		Package: token.Pos(fset.Base()),
		Name:    ast.NewIdent(files[0].Name.Name),
	}
	fset.AddFile(newFileName, int(newFile.Package), 1) // required for correct printer output

	imports := make(map[string]string)
	funcConfig.ImportNameResolver = func(pkg *types.Package) *ast.Ident {
		if pkg == nil || pkg.Path() == ssaPkg.Pkg.Path() {
			return nil
		}

		name, ok := imports[pkg.Path()]
		if !ok {
			name = importNamePrefix + strconv.Itoa(len(imports))
			imports[pkg.Path()] = name
			astutil.AddNamedImport(fset, newFile, name, pkg.Path())
		}
		return ast.NewIdent(name)
	}

	var trashGen *trashGenerator

	for idx, ssaFunc := range ssaFuncs {
		params := ssaParams[idx]

		split, err := params.GetInt("block_splits", defaultBlockSplits, maxBlockSplits)
		if err != nil {
			return "", nil, nil, fmt.Errorf("controlflow directive on %s: %w", ssaFunc, err)
		}
		junkCount, err := params.GetInt("junk_jumps", defaultJunkJumps, maxJunkJumps)
		if err != nil {
			return "", nil, nil, fmt.Errorf("controlflow directive on %s: %w", ssaFunc, err)
		}
		passes, err := params.GetInt("flatten_passes", defaultFlattenPasses, maxFlattenPasses)
		if err != nil {
			return "", nil, nil, fmt.Errorf("controlflow directive on %s: %w", ssaFunc, err)
		}
		if passes == 0 {
			fmt.Fprintf(os.Stderr, "control flow obfuscation for %q function has no effect on the resulting binary, to fix this flatten_passes must be greater than zero", ssaFunc)
		}
		flattenHardening := params.StringSlice("flatten_hardening")

		trashBlockCount, err := params.GetInt("trash_blocks", defaultTrashBlocks, maxTrashBlocks)
		if err != nil {
			return "", nil, nil, fmt.Errorf("controlflow directive on %s: %w", ssaFunc, err)
		}
		if trashBlockCount > 0 && trashGen == nil {
			trashGen = newTrashGenerator(ssaPkg, funcConfig.ImportNameResolver, obfRand)
		}

		applyObfuscation := func(ssaFunc *ssa.Function) []dispatcherInfo {
			if trashBlockCount > 0 {
				addTrashBlockMarkers(ssaFunc, trashBlockCount, obfRand)
			}
			for range split {
				if !applySplitting(ssaFunc, obfRand) {
					break // no more candidates for splitting
				}
			}
			if junkCount > 0 {
				addJunkBlocks(ssaFunc, junkCount, obfRand)
			}
			var dispatchers []dispatcherInfo
			for range passes {
				if info := applyFlattening(ssaFunc, obfRand); info != nil {
					dispatchers = append(dispatchers, info)
				}
			}
			fixBlockIndexes(ssaFunc)
			return dispatchers
		}

		dispatchers := applyObfuscation(ssaFunc)
		for _, anonFunc := range ssaFunc.AnonFuncs {
			dispatchers = append(dispatchers, applyObfuscation(anonFunc)...)
		}

		// Because of ssa package api limitations, implementation of hardening for control flow flattening dispatcher
		// is implemented during converting by replacing key values with obfuscated ast expressions
		var prologues []ast.Stmt
		if len(flattenHardening) > 0 && len(dispatchers) > 0 {
			hardening := newDispatcherHardening(flattenHardening)

			ssaRemap := make(map[ssa.Value]ast.Expr)
			for _, dispatcher := range dispatchers {
				decl, stmt := hardening.Apply(dispatcher, ssaRemap, obfRand)
				if decl != nil {
					newFile.Decls = append(newFile.Decls, decl)
				}
				if stmt != nil {
					prologues = append(prologues, stmt)
				}
			}
			funcConfig.SsaValueRemap = ssaRemap
		} else {
			funcConfig.SsaValueRemap = nil
		}

		funcConfig.MarkerInstrCallback = nil
		if trashBlockCount > 0 {
			funcConfig.MarkerInstrCallback = func(m map[string]types.Type) []ast.Stmt {
				return trashGen.Generate(minTrashBlockStmts+obfRand.Intn(maxTrashBlockStmts-minTrashBlockStmts), m)
			}
		}

		astFunc, err := ssa2ast.Convert(ssaFunc, funcConfig)
		if err != nil {
			return "", nil, nil, fmt.Errorf("controlflow directive on %s: %w", ssaFunc, err)
		}
		if directives := ssaDirectives[idx]; len(directives) > 0 {
			doc := &ast.CommentGroup{}
			for _, text := range directives {
				doc.List = append(doc.List, &ast.Comment{Text: text})
			}
			astFunc.Doc = doc
		}
		if len(prologues) > 0 {
			astFunc.Body.List = append(prologues, astFunc.Body.List...)
		}
		if orig := initDecls[ssaFunc]; orig != nil {
			// SSA names like init#1 are invalid Go identifiers. Use a fresh
			// name even when GOGARBLE excludes this package from hashing.
			astFunc.Name.Name = funcConfig.NamePrefix + "init" + strconv.Itoa(idx)

			// The compiler runs only package-level declarations named init, so
			// the blanked declaration stays an init that calls the converted
			// function. Keeping the call at the original declaration's position
			// preserves the initializer's place in the package initialization
			// order instead of moving it into the generated file.
			orig.Name = ast.NewIdent("init")
			orig.Body = ah.BlockStmt(&ast.ExprStmt{
				X: &ast.CallExpr{Fun: ast.NewIdent(astFunc.Name.Name)},
			})
		}
		newFile.Decls = append(newFile.Decls, astFunc)
	}

	return
}
