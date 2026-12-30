// Copyright (c) 2019, The Garble Authors.
// See LICENSE for licensing information.

package main

import (
	"bufio"
	"bytes"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// commandReverse implements "garble reverse".
func commandReverse(args []string) error {
	flags, args := splitFlagsFromArgs(args, booleanFlags)
	if hasHelpFlag(flags) || len(args) == 0 {
		fmt.Fprint(os.Stderr, `
usage: garble [garble flags] reverse [build flags] [-test] package [files]

For example, after building an obfuscated program as follows:

	garble -literals build -tags=mytag ./cmd/mycmd

One can reverse a captured panic stack trace as follows:

	garble -literals reverse -tags=mytag ./cmd/mycmd panic-output.txt

Use -test to reverse frames from a binary built with "garble test":

	garble reverse -test ./pkg test-output.txt
`[1:])
		return errJustExit(2)
	}

	pkg, args := args[0], args[1:]
	// We don't actually run `go list -toolexec=garble`; we only use toolexecCmd
	// to ensure that sharedCache.ListedPackages is filled.
	_, err := toolexecCmd("list", append(flags, pkg))
	defer os.RemoveAll(sharedTempDir)
	if err != nil {
		return err
	}

	if err := rejectUnknownBuildFlags(flags); err != nil {
		return err
	}

	repl, positions, err := newReverser()
	if err != nil {
		return err
	}
	if len(args) == 0 {
		modified, err := reverseContent(os.Stdout, os.Stdin, repl, positions)
		if err != nil {
			return err
		}
		if !modified {
			return errJustExit(1)
		}
		return nil
	}
	// TODO: cover this code in the tests too
	anyModified := false
	for _, path := range args {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		modified, err := reverseContent(os.Stdout, f, repl, positions)
		if err != nil {
			return err
		}
		anyModified = anyModified || modified
		f.Close() // since we're in a loop
	}
	if !anyModified {
		return errJustExit(1)
	}
	return nil
}

// cgoGeneratedFiles are the file names cmd/cgo gives the generated files which
// the compiler builds for a cgo package. A copy of one of them without a
// whole-file "//line" directive carries markers of its own; the "<name>.cgo1.go"
// copies do not, as cmd/cgo starts them with a directive naming the source file.
var cgoGeneratedFiles = []string{"_cgo_gotypes.go", "_cgo_import.go"}

// newReverser uses the existing listing, without starting another Go command.
func newReverser() (*strings.Replacer, map[string]string, error) {
	// A package's names are generally hashed with the action ID of its
	// obfuscated build. We recorded those action IDs above.
	// Note that we parse Go files directly to obtain the names, since the
	// export data only exposes exported names. Parsing Go files is cheap,
	// so it's unnecessary to try to avoid this cost.
	var replaces []string
	positions := make(map[string]string)

	for _, lpkg := range sharedCache.ListedPackages.all() {
		if !lpkg.toObfuscate() {
			continue
		}
		addHashedWithPackage := func(str string) {
			replaces = append(replaces, hashWithPackage(lpkg, str), str)
		}

		// Assembly filenames are obfuscated in a simple way.
		// Mirroring [transformer.transformAsm]; note the lack of a test
		// as so far this has only mattered for build errors with positions.
		for _, name := range lpkg.SFiles {
			newName := hashWithPackage(lpkg, name) + ".s"
			replaces = append(replaces, newName, name)
		}

		tf, files, err := transformerForListedPackage(lpkg)
		if err != nil {
			return nil, nil, err
		}
		for i, file := range files {
			goFile := lpkg.CompiledGoFiles[i]
			addPosition := func(nodePos token.Pos) {
				pos := fset.Position(nodePos)
				originalFile := goFile
				physicalFile := fset.PositionFor(nodePos, false).Filename
				logicalFile := pos.Filename != physicalFile
				if logicalFile {
					if relative, err := filepath.Rel(filepath.Dir(physicalFile), pos.Filename); err == nil && filepath.IsLocal(relative) {
						originalFile = filepath.ToSlash(relative)
					} else {
						originalFile = pos.Filename
					}
				}
				if base, _, variant := strings.Cut(lpkg.ImportPath, " ["); variant && strings.HasPrefix(originalFile, lpkg.ImportPath+"/") {
					// Test variants prefix compiled filenames with " [pkg.test]".
					originalFile = base + strings.TrimPrefix(originalFile, lpkg.ImportPath)
				}
				// Markers carry the original line, and every line after them
				// keeps counting from there, so only the filename needs
				// replacing; the reported line is already the original one.
				registerMarker := func(newFilename string) {
					positions[newFilename] = originalFile
					if filepath.IsAbs(originalFile) {
						// The directory prefix is the package's source directory,
						// which keeps the listing identity of a test variant.
						obfuscatedPath := hashWithListingIdentity(lpkg, lpkg.ImportPath) + "/" + newFilename
						positions[obfuscatedPath] = originalFile
						replaces = append(replaces, obfuscatedPath, originalFile)
					} else if dir := lpkg.trimpathDir(); dir != "" && !logicalFile {
						// A dependency outside the main module is trimmed to
						// "module@version/path", which is not the import path the
						// package path replacement above produces, so replace the
						// whole file name rather than only its last element.
						obfuscatedPath := hashWithListingIdentity(lpkg, lpkg.ImportPath) + "/" + newFilename
						positions[obfuscatedPath] = dir + "/" + originalFile
					}

					// A relative filename in a "//line" directive is recorded
					// relative to the package's import path, so positions read
					// as "obfuscatedpkg/obfuscated.go". We only replace the
					// filename, as the import path before it is replaced above.
					replaces = append(replaces, newFilename, originalFile)
				}
				origPos := fmt.Sprintf("%s:%d", goFile, pos.Offset)
				registerMarker(hashWithPackage(lpkg, origPos) + ".go")
				// cmd/cgo compiles a package's generated files out of the
				// build cache, so the listing names them after their cache
				// entries while the compiler sees names such as
				// "_cgo_gotypes.go". Their markers key on that name and the
				// byte offset, and the listing cannot provide the name, so
				// register every offset under each name cmd/cgo generates.
				// The marker keys on the name, so a wrong guess only adds an
				// entry which no emitted marker uses.
				if !strings.HasSuffix(goFile, ".go") {
					for _, name := range cgoGeneratedFiles {
						marker := "_cgo_" + hashWithPackage(lpkg, fmt.Sprintf("%s:%d", name, pos.Offset)) + ".go"
						positions[marker] = name
						// The frame names the package's build directory in
						// front of the file, as with an absolute source name.
						positions[hashWithListingIdentity(lpkg, lpkg.ImportPath)+"/"+marker] = name
					}
				}
				// A generated copy of a file, such as the one cmd/cover compiles
				// instead of a package's source, has byte offsets of its own, so
				// its markers key on the logical position instead.
				linePos := fmt.Sprintf("%s:%d", filepath.Base(pos.Filename), pos.Line)
				registerMarker(hashWithPackage(lpkg, linePos) + ".go")
			}
			if flagTiny {
				// Tiny mode prints a token instead of a panic message.
				for token, msg := range tinyPanicMessages(tf, file) {
					replaces = append(replaces, token, msg)
				}
			}
			// A control-flow converted function is rebuilt from SSA and moved
			// into a generated file, so each of its statements is positioned at
			// the instruction it was built from. That instruction sits at the
			// operator token of the expression it computes, which is not the
			// start of any statement, so its marker needs a position of its own
			// to be reversible. Only a file declaring the directive can carry
			// such markers, so every other file keeps the smaller position set.
			converted := false
			for _, group := range file.Comments {
				for _, comment := range group.List {
					if dir, ok := ast.ParseDirective(token.NoPos, comment.Text); ok && dir.Tool == "garble" && dir.Name == "controlflow" {
						converted = true
					}
				}
			}
			for node := range ast.Preorder(file) {
				if sel, ok := node.(*ast.SelectorExpr); ok {
					// A selector dot is marked with the receiver's last
					// token, split selectors included.
					if pos := selectorDotOrigin(sel); pos.IsValid() {
						addPosition(pos)
					}
				}
				if converted {
					switch node := node.(type) {
					case *ast.BinaryExpr:
						addPosition(node.OpPos)
					case *ast.UnaryExpr:
						addPosition(node.OpPos)
					case *ast.StarExpr:
						addPosition(node.Star)
					case *ast.ParenExpr:
						addPosition(node.Lparen)
					case *ast.IndexExpr:
						addPosition(node.Lbrack)
					case *ast.IndexListExpr:
						addPosition(node.Lbrack)
					case *ast.SliceExpr:
						addPosition(node.Lbrack)
					case *ast.TypeAssertExpr:
						addPosition(node.Lparen)
					case *ast.CompositeLit:
						addPosition(node.Lbrace)
					case *ast.KeyValueExpr:
						addPosition(node.Colon)
					case *ast.Ellipsis:
						addPosition(node.Ellipsis)
					case *ast.SelectorExpr:
						// A field read in converted code is positioned at its
						// selector, which is not the start of any statement.
						addPosition(node.Sel.Pos())
					}
				}
				// A runtime-raised panic can sit at an expression start,
				// at its operator or delimiter token, or at a send's arrow.
				// Literal decoding compresses a multi-line string to a
				// shorter call, so a later expression in the same statement
				// needs its own marker.
				for _, pos := range appendExprPositions(nil, node) {
					if pos.IsValid() {
						addPosition(pos)
					}
				}
				switch node := node.(type) {

				// Replace names.
				case *ast.FuncDecl:
					if node.Recv != nil {
						replaces = append(replaces, methodName(lpkg, node.Name.Name), node.Name.Name)
					} else {
						addHashedWithPackage(node.Name.Name)
					}
				case *ast.TypeSpec:
					addHashedWithPackage(node.Name.Name)
				case *ast.ValueSpec:
					// Package-level variables and constants are named by
					// linker diagnostics, such as a failed -X assignment.
					for _, name := range node.Names {
						if name.Name != "_" {
							addHashedWithPackage(name.Name)
						}
					}
				case *ast.Field:
					for _, name := range node.Names {
						obj, _ := tf.info.ObjectOf(name).(*types.Var)
						if obj == nil || !obj.IsField() {
							continue
						}
						originObj := obj.Origin()
						strct := tf.fieldToStruct[originObj]
						if strct == nil {
							panic("could not find struct for field " + name.Name)
						}
						replaces = append(replaces, obfuscatedFieldName(tf.curPkg, strct, originObj), name.Name)
					}

				case *ast.CallExpr:
					// Calls use their opening parenthesis; keep old callee positions reversible.
					addPosition(node.Lparen)
					addPosition(node.Pos())
				case *ast.GenDecl:
					// A package-level variable initializer runs before any
					// function and can panic at an expression which is
					// neither a statement nor a call.
					if node.Tok == token.VAR {
						for _, spec := range node.Specs {
							values, ok := spec.(*ast.ValueSpec)
							if !ok {
								continue
							}
							for _, value := range values.Values {
								addPosition(value.Pos())
							}
						}
					}
				case *ast.BlockStmt:
					// A block's closing brace is the position of the return
					// instruction and of a deferred call's return site.
					addPosition(node.Pos())
					if node.Rbrace.IsValid() {
						addPosition(node.Rbrace)
					}
				case ast.Stmt:
					// A goroutine's creation site and a runtime-raised panic are
					// both reported at the statement itself, so printFile marks
					// statement positions.
					addPosition(node.Pos())
				case ast.Expr:
					// Literal obfuscation turns a string constant expression into
					// a decoder call at the expression's position. That call can
					// set the position of a following call on the same line.
					tv := tf.info.Types[node]
					if flagLiterals && tv.Value != nil && tv.Value.Kind() == constant.String {
						addPosition(node.Pos())
					}
				}
			}
		}
		// Add the package path after any full-path replacements for logical
		// absolute filenames, so the latter take precedence.
		if plainPath, _, variant := strings.Cut(lpkg.ImportPath, " ["); variant {
			// A test variant's symbols are named after the plain import path
			// of the package it builds, which is the synthetic "<pkg>_test"
			// path for an external test package. The plain entry can be absent
			// from the listing, or carry no compiled files when every source
			// file of the package is a test file, so register the prefix here.
			addHashedWithPackage(plainPath)
			// Only an external test package has a synthetic "_test" path;
			// an ordinary package may itself end in "_test".
			dirPath := plainPath
			if dirPath == lpkg.ForTest+"_test" {
				dirPath = lpkg.ForTest
			}
			// The obfuscated source directory keeps the listing identity of a
			// test variant, while its symbols use the plain package identity.
			replaces = append(replaces, hashWithListingIdentity(lpkg, lpkg.ImportPath), dirPath)
		} else {
			addHashedWithPackage(lpkg.ImportPath)
		}
	}
	return strings.NewReplacer(replaces...), positions, nil
}

var obfuscatedPosition = regexp.MustCompile(`[A-Za-z0-9_]+(?:/[A-Za-z0-9_]+)?\.go:[1-9][0-9]*`)

// runTool keeps diagnostics live and adds original names only on failure.
// It must not wrap commands which execute the user's program.
func runTool(cmd *exec.Cmd) error {
	// Compiler diagnostics can use stdout as well as stderr.
	var stdout, stderr bytes.Buffer
	out := cmd.Stderr
	cmd.Stdout = io.MultiWriter(cmd.Stdout, &stdout)
	cmd.Stderr = io.MultiWriter(cmd.Stderr, &stderr)
	err := cmd.Run()
	if err != nil && stdout.Len()+stderr.Len() > 0 {
		if reverseErr := reverseBuildErrors(out, io.MultiReader(&stdout, &stderr)); reverseErr != nil {
			log.Printf("could not reverse build errors: %v", reverseErr)
		}
	}
	return err
}

func reverseBuildErrors(w io.Writer, r io.Reader) error {
	repl, positions, err := newReverser()
	if err != nil {
		return err
	}
	var reversed bytes.Buffer
	modified, err := reverseContent(&reversed, r, repl, positions)
	if err != nil || !modified {
		return err
	}
	if _, err := fmt.Fprintln(w, "\ngarble: build errors with original names:"); err != nil {
		return err
	}
	_, err = reversed.WriteTo(w)
	return err
}

func reverseContent(w io.Writer, r io.Reader, repl *strings.Replacer, positions map[string]string) (bool, error) {
	// Read line by line.
	// Reading the entire content at once wouldn't be interactive,
	// nor would it support large files well.
	// Reading entire lines ensures we don't cut words in half.
	// We use bufio.Reader instead of bufio.Scanner,
	// to also obtain the newline characters themselves.
	br := bufio.NewReader(r)
	modified := false
	for {
		// Note that ReadString can return a line as well as an error if
		// we hit EOF without a newline.
		// In that case, we still want to process the string.
		line, readErr := br.ReadString('\n')
		originalLine := line
		if len(positions) > 0 {
			// Markers carry the original line, so the reported line after a
			// marker is already correct; only the hashed filename, which
			// encodes the original position, needs replacing.
			line = obfuscatedPosition.ReplaceAllStringFunc(line, func(pos string) string {
				name, num, _ := strings.Cut(pos, ":")
				if original, ok := positions[name]; ok {
					return original + ":" + num
				}
				if slash := strings.LastIndexByte(name, '/'); slash >= 0 {
					if original, ok := positions[name[slash+1:]]; ok {
						return name[:slash+1] + original + ":" + num
					}
				}
				return pos
			})
		}
		newLine := repl.Replace(line)
		if newLine != originalLine {
			modified = true
		}
		if _, err := io.WriteString(w, newLine); err != nil {
			return modified, err
		}
		if readErr == io.EOF {
			return modified, nil
		}
		if readErr != nil {
			return modified, readErr
		}
	}
}
