// Copyright (c) 2020, The Garble Authors.
// See LICENSE for licensing information.

package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/scanner"
	"go/token"
	"path/filepath"
	"strings"
)

var printBuf1, printBuf2 bytes.Buffer

// origPosition is an original source position and the file name its marker
// carries when the position belongs to a file other than the one being printed.
type origPosition struct {
	pos  token.Position
	file string
	// logical reports that the position of a file whose whole-file "//line"
	// directive names another file, such as the copy cmd/cover compiles. Its
	// byte offsets belong to that copy, so the marker keys on the logical line
	// instead, which the original source can reproduce.
	logical bool
}

// selectorDotOrigin returns the original position of the last token of the
// selector's receiver, which the original selector dot immediately follows.
// go/ast keeps no dot position, so printFile marks the printed dot with this
// position; newReverser registers it as well. Stored token positions are used
// instead of Expr.End because a renamed identifier's End is computed from its
// obfuscated spelling and can reach the following source line.
func selectorDotOrigin(sel *ast.SelectorExpr) token.Pos {
	if sel == nil || sel.X == nil || sel.Sel == nil {
		return token.NoPos
	}
	return exprLastTokenPos(sel.X)
}

// exprLastTokenPos returns the position of the last token of expr using its
// stored token positions rather than name lengths.
func exprLastTokenPos(expr ast.Expr) token.Pos {
	switch x := expr.(type) {
	case *ast.Ident:
		return x.Pos()
	case *ast.SelectorExpr:
		if x.Sel != nil {
			return x.Sel.Pos()
		}
	case *ast.CallExpr:
		return x.Rparen
	case *ast.IndexExpr:
		return x.Rbrack
	case *ast.IndexListExpr:
		return x.Rbrack
	case *ast.SliceExpr:
		return x.Rbrack
	case *ast.ParenExpr:
		return x.Rparen
	case *ast.CompositeLit:
		return x.Rbrace
	case *ast.TypeAssertExpr:
		return x.Rparen
	case *ast.StarExpr:
		return exprLastTokenPos(x.X)
	case *ast.UnaryExpr:
		return exprLastTokenPos(x.X)
	case *ast.BinaryExpr:
		return exprLastTokenPos(x.Y)
	case *ast.FuncLit:
		if x.Body != nil {
			return x.Body.Rbrace
		}
	case *ast.BasicLit:
		return x.ValuePos
	}
	return token.NoPos
}

// selectorDotPosition locates the printed dot between the receiver and the
// field identifier. The compiler positions a selector at this token, which
// go/ast does not expose.
func selectorDotPosition(file *token.File, src []byte, sel *ast.SelectorExpr) token.Pos {
	if sel.X == nil || sel.Sel == nil || !sel.X.End().IsValid() || !sel.Sel.Pos().IsValid() {
		return token.NoPos
	}
	start := file.Offset(sel.X.End())
	end := file.Offset(sel.Sel.Pos())
	if start < 0 || end <= start || end > len(src) {
		return token.NoPos
	}
	if i := bytes.IndexByte(src[start:end], '.'); i >= 0 {
		return file.Pos(start + i)
	}
	return token.NoPos
}

// appendExprPositions appends the tokens of an expression or send statement
// that can carry a runtime-raised panic site. Besides the expression start, a
// multi-line expression can place its operator or delimiter on a later line,
// and the compiler positions a send at its arrow token; when printing
// compresses those lines, as a decoded multi-line string literal does, that
// token needs a marker of its own.
func appendExprPositions(dst []token.Pos, node ast.Node) []token.Pos {
	switch expr := node.(type) {
	case *ast.SendStmt:
		return append(dst, expr.Arrow)
	case *ast.CallExpr:
		return append(dst, expr.Pos())
	case *ast.BinaryExpr:
		return append(dst, expr.Pos(), expr.OpPos)
	case *ast.UnaryExpr:
		return append(dst, expr.Pos())
	case *ast.StarExpr:
		return append(dst, expr.Pos())
	case *ast.SelectorExpr:
		return append(dst, expr.Pos(), expr.Sel.Pos())
	case *ast.IndexExpr:
		return append(dst, expr.Pos(), expr.Lbrack)
	case *ast.IndexListExpr:
		return append(dst, expr.Pos(), expr.Lbrack)
	case *ast.SliceExpr:
		return append(dst, expr.Pos(), expr.Lbrack)
	case *ast.TypeAssertExpr:
		// The compiler positions a failed assertion at the dot, which has no
		// field of its own in go/ast. The dot directly follows the receiver's
		// final token, so anchor it there: Lparen-1 drifts to the opening
		// parenthesis's line when a newline or comment separates the two, and
		// a renamed receiver's End is computed from its longer spelling.
		dot := exprLastTokenPos(expr.X)
		if !dot.IsValid() && expr.Lparen.IsValid() && expr.Lparen > 1 {
			dot = expr.Lparen - 1
		}
		return append(dst, expr.Pos(), dot)
	}
	return dst
}

// printFile prints a Go file to a buffer, while also removing non-directive
// comments and adding extra compiler directives to obfuscate position information.
func printFile(lpkg *listedPackage, file *ast.File) ([]byte, error) {
	if lpkg.toObfuscate() {
		// Omit comments from the final Go code.
		// Keep directives, as they affect the build.
		// We do this before printing to print fewer bytes below.
		var newComments []*ast.CommentGroup
		for _, group := range file.Comments {
			var newGroup ast.CommentGroup
			for _, comment := range group.List {
				if isGoDirective(comment.Text) {
					newGroup.List = append(newGroup.List, comment)
				}
			}
			if len(newGroup.List) > 0 {
				newComments = append(newComments, &newGroup)
			}
		}
		file.Comments = newComments
	}

	printBuf1.Reset()
	printConfig := printer.Config{Mode: printer.RawFormat}
	if err := printConfig.Fprint(&printBuf1, fset, file); err != nil {
		return nil, err
	}
	src := printBuf1.Bytes()

	if !lpkg.toObfuscate() {
		// We lightly transform packages which shouldn't be obfuscated,
		// such as when rewriting go:linkname directives to obfuscated packages.
		// We still need to print the files, but without obfuscating positions.
		return src, nil
	}
	// Tiny mode strips source positions in the linker, so directives are unnecessary.
	// Don't obfuscate positions in runtime - the //line directives confuse
	// the compiler's linkname verification
	if flagTiny || lpkg.baseImportPath() == "runtime" {
		return src, nil
	}

	fsetFile := fset.File(file.Pos())
	filename := filepath.Base(fsetFile.Name())
	newPrefix := ""
	if strings.HasPrefix(filename, "_cgo_") {
		newPrefix = "_cgo_"
	}
	// cmd/cover compiles a "<base>.cover.go" copy of a file instead of the file
	// itself, and the copy starts with a whole-file "//line" directive naming
	// the source file. The copy's byte offsets are not those of the source, so
	// its markers are keyed by the logical position, which garble reverse can
	// recompute from the source file alone.
	logicalPositions := fset.Position(file.Pos()).Filename != fset.PositionFor(file.Pos(), false).Filename

	// Many parts of garble, notably the literal obfuscator, modify the AST.
	// Unfortunately, comments are free-floating in File.Comments,
	// and those are the only source of truth that go/printer uses.
	// So the positions of the comments in the given file are wrong.
	// Parse the printed source to locate call parentheses, then tokenize it
	// below to remove comments and insert position directives.

	// We want to use the original positions for the hashed positions.
	// Since later we'll iterate on tokens rather than walking an AST,
	// we match call expressions between the original and printed ASTs.
	// Positionless top-level functions are generated, not original source.
	// Their printed line numbers carry no reversible source information.
	generatedIdents := make(map[*ast.Ident]bool)
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || fn.Pos().IsValid() || fn.Name.Pos().IsValid() {
			continue
		}
		positionless := true
		for node := range ast.Preorder(fn) {
			if node.Pos().IsValid() {
				positionless = false
				break
			}
		}
		if !positionless {
			continue
		}
		for node := range ast.Preorder(fn) {
			if id, ok := node.(*ast.Ident); ok {
				generatedIdents[id] = true
			}
		}
	}
	// Match calls and statements in AST order before and after printing.
	// Re-parsing identifies their actual parentheses even for nested or
	// generated callee expressions.
	var origCallPositions []token.Pos
	var generatedIdent []bool
	var origStmtPositions []token.Pos
	// The compiler positions a selector at its dot token, while go/ast keeps
	// only the receiver and the field identifier. Track the dot separately so
	// a compressed receiver still marks it.
	var origSelectorDots []token.Pos
	// Package-level variable initializers run before any function body, and a
	// panic they raise is reported at the initializer expression. Such an
	// expression is neither a statement nor a call, so it needs positions of
	// its own, or its frame names no file and reports the printed line.
	var origValuePositions []token.Pos
	// An expression can raise a runtime panic at its start or at an operator
	// or delimiter token. Keep both positions so that a compressed multi-line
	// literal does not shift the panic site's line.
	var origExprPositions []token.Pos
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			values, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, value := range values.Values {
				// A generated declaration pins all of its positions to one
				// site between the imports and the first declaration, so its
				// name and value share a position. Such a declaration holds
				// no source information, and its marker's line would mask the
				// first real initializer behind it.
				pos := value.Pos()
				if len(values.Names) == 0 || !values.Names[0].Pos().IsValid() || values.Names[0].Pos() >= pos {
					pos = token.NoPos
				}
				origValuePositions = append(origValuePositions, pos)
			}
		}
	}
	// A block's closing brace is its own position in the runtime: the
	// compiler places the return instruction and a deferred call's return
	// site there. It is not a statement, so it needs its own positions.
	var origBlockEnds []token.Pos
	// A converted expression can materialize a type it cannot name, and
	// go/printer spreads such a type over one printed line per field. The
	// compiler attributes a nil check inside the expression to the type's
	// closing brace, which the statement marker does not cover, so the frame
	// reports a line that has drifted by the number of printed lines the type
	// added. Generated types therefore keep the position of their statement.
	var origTypeEnds []token.Pos
	for node := range ast.Preorder(file) {
		if block, ok := node.(*ast.BlockStmt); ok {
			origBlockEnds = append(origBlockEnds, block.Rbrace)
		}
		switch node := node.(type) {
		case *ast.StructType:
			if node.Fields != nil {
				origTypeEnds = append(origTypeEnds, node.Fields.Closing)
			}
		case *ast.InterfaceType:
			if node.Methods != nil {
				origTypeEnds = append(origTypeEnds, node.Methods.Closing)
			}
		case *ast.CallExpr:
			// A converted function can carry positions from the file it was
			// moved out of, so resolve them through the whole file set rather
			// than through the one file being printed.
			origCallPositions = append(origCallPositions, node.Lparen)
		case ast.Stmt:
			// Statement positions are user visible: a panic that the runtime
			// raises at a statement without a call expression, and a
			// goroutine's creation site, are both reported at the statement
			// itself. Keep them so that below we can both correct line drift
			// and mark the first statement of a file.
			origStmtPositions = append(origStmtPositions, node.Pos())
		case *ast.Ident:
			generatedIdent = append(generatedIdent, generatedIdents[node])
		}
		if sel, ok := node.(*ast.SelectorExpr); ok {
			origSelectorDots = append(origSelectorDots, selectorDotOrigin(sel))
		}
		origExprPositions = appendExprPositions(origExprPositions, node)
	}
	printed, err := parser.ParseFile(fset, "", src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	printedFile := fset.File(printed.Pos())
	callPositions := make(map[int]origPosition, len(origCallPositions))
	stmtPositions := make(map[int]origPosition, len(origStmtPositions))
	// record maps the printed position of the node visited at index back to
	// its original position, when both are known.
	record := func(dst map[int]origPosition, orig []token.Pos, index int, printedPos token.Pos) {
		if index >= len(orig) || !printedPos.IsValid() {
			return
		}
		origPos := orig[index]
		if !origPos.IsValid() {
			return
		}
		pos := fset.Position(origPos)
		file := ""
		if physical := fset.PositionFor(origPos, false).Filename; filepath.Base(physical) != filename {
			// The control-flow output moves functions into a generated file,
			// so their statements keep positions of the file they came from.
			// Name their markers after that file to keep the positions of
			// different source files apart.
			file = filepath.Base(physical)
		}
		dst[printedFile.Offset(printedPos)] = origPosition{pos: pos, file: file, logical: logicalPositions}
	}
	callIndex, stmtIndex, blockIndex := 0, 0, 0
	typeEnds := make(map[int]token.Pos, len(origTypeEnds))
	typeEndIndex := 0
	var printedExprPositions []token.Pos
	var printedSelectorDots []token.Pos
	for node := range ast.Preorder(printed) {
		switch node := node.(type) {
		case *ast.SelectorExpr:
			printedSelectorDots = append(printedSelectorDots, selectorDotPosition(printedFile, src, node))
		case *ast.StructType:
			if node.Fields != nil && node.Fields.Closing.IsValid() && typeEndIndex < len(origTypeEnds) {
				typeEnds[printedFile.Offset(node.Fields.Closing)] = origTypeEnds[typeEndIndex]
			}
			typeEndIndex++
		case *ast.InterfaceType:
			if node.Methods != nil && node.Methods.Closing.IsValid() && typeEndIndex < len(origTypeEnds) {
				typeEnds[printedFile.Offset(node.Methods.Closing)] = origTypeEnds[typeEndIndex]
			}
			typeEndIndex++
		case *ast.CallExpr:
			record(callPositions, origCallPositions, callIndex, node.Lparen)
			callIndex++
		case ast.Stmt:
			record(stmtPositions, origStmtPositions, stmtIndex, node.Pos())
			stmtIndex++
			// A block's closing brace belongs to the block's own statement
			// visit, so it keeps its own index alongside the statement one.
			if block, ok := node.(*ast.BlockStmt); ok {
				record(stmtPositions, origBlockEnds, blockIndex, block.Rbrace)
				blockIndex++
			}
		}
		printedExprPositions = appendExprPositions(printedExprPositions, node)
	}
	exprPositions := make(map[int]origPosition, len(origExprPositions))
	// The printed tree keeps the expressions of the transformed file, so the
	// anchor lists line up. If a future printer change breaks that, skip the
	// extra markers rather than shifting every later position.
	if len(origExprPositions) == len(printedExprPositions) {
		for i, printedPos := range printedExprPositions {
			if printedPos.IsValid() {
				record(exprPositions, origExprPositions, i, printedPos)
			}
		}
	}

	selectorDotPositions := make(map[int]origPosition, len(origSelectorDots))
	if len(origSelectorDots) == len(printedSelectorDots) {
		for i, printedPos := range printedSelectorDots {
			record(selectorDotPositions, origSelectorDots, i, printedPos)
		}
	}

	valuePositions := make(map[int]origPosition, len(origValuePositions))
	valueIndex := 0
	for _, decl := range printed.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			values, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, value := range values.Values {
				record(valuePositions, origValuePositions, valueIndex, value.Pos())
				valueIndex++
			}
		}
	}

	copied := 0
	printBuf2.Reset()

	// Make sure the entire file gets a zero filename by default,
	// in case we miss any positions below.
	// We use a //-style comment, because there might be build tags.
	fmt.Fprintf(&printBuf2, "//line %s:1\n", newPrefix)

	// We use an empty filename when tokenizing below.
	// We use a nil go/scanner.ErrorHandler because src comes from go/printer.
	// Syntax errors should be rare, and when they do happen,
	// we don't want to point to the original source file on disk.
	// That would be confusing, as we've changed the source in memory.
	var s scanner.Scanner
	fsetFile = fset.AddFile("", fset.Base(), len(src))
	s.Init(fsetFile, src, nil, scanner.ScanComments)

	identIndex := 0
	braceDepth, parenDepth := 0, 0

	// Markers carry the original line rather than resetting to line 1, so that
	// positions after a marker keep a meaningful line. markerLine and
	// markerAtLine remember the last marker so that we can tell when the
	// printed lines have drifted from the original ones.
	markerLine, markerAtLine := 0, 0
	haveMarker := false

	// hashedMarkerName returns the filename used to obfuscate the source
	// position origPos, shared by the call and statement markers.
	hashedMarkerName := func(orig origPosition) string {
		if flagTiny {
			return ""
		}
		if orig.logical {
			return hashWithPackage(lpkg, fmt.Sprintf("%s:%d", filepath.Base(orig.pos.Filename), orig.pos.Line)) + ".go"
		}
		name := filename
		if orig.file != "" {
			name = orig.file
		}
		return hashWithPackage(lpkg, fmt.Sprintf("%s:%d", name, orig.pos.Offset)) + ".go"
	}
	// writeMarker inserts a //line directive for the original position origPos
	// before the token at offset, which was found at printed line printedLine.
	writeMarker := func(offset, printedLine int, orig origPosition) {
		printBuf2.Write(src[copied:offset])
		copied = offset

		// We use the "/*text*/" form, since we can use multiple of them
		// on a single line, and they don't require extra newlines.
		// Make sure there is whitespace at either side of a comment.
		// Otherwise, we could change the syntax of the program.
		// Inserting "/*text*/" in "a/b" // must be "a/ /*text*/ b",
		// as "a//*text*/b" is tokenized as a "//" comment.
		fmt.Fprintf(&printBuf2, " /*line %s%s:%d*/ ", newPrefix, hashedMarkerName(orig), orig.pos.Line)
		markerAtLine, markerLine = printedLine, orig.pos.Line
		haveMarker = true
	}
	generated := false
	generatedLine := 0
	// The statement whose tokens are being printed, and the printed line it
	// started on, so that a generated type inside it can restore its position.
	var stmtPosition origPosition
	stmtAtLine := 0
	for {
		pos, tok, lit := s.Scan()
		if tok == token.FUNC && braceDepth == 0 && identIndex < len(generatedIdent) {
			generated = generatedIdent[identIndex]
			generatedLine = 0
		}
		line := fsetFile.Position(pos).Line
		if generated && line != generatedLine && tok != token.SEMICOLON && tok != token.COMMENT && tok != token.EOF {
			generatedLine = line
			offset := fsetFile.Position(pos).Offset
			printBuf2.Write(src[copied:offset])
			copied = offset
			fmt.Fprintf(&printBuf2, " /*line %s:1*/ ", newPrefix)
			markerAtLine, markerLine = line, 1
			haveMarker = true
		}
		if origPos, ok := stmtPositions[fsetFile.Offset(pos)]; ok && !generated {
			stmtPosition, stmtAtLine = origPos, line
			// The first statement of a file gets a marker so that positions
			// before any call are reversible at all. Later statements and
			// block ends only need one when go/printer changed the line
			// spacing or a transform moved code, as their line would
			// otherwise drift.
			if want := markerLine + (line - markerAtLine); !haveMarker || want != origPos.pos.Line {
				writeMarker(fsetFile.Position(pos).Offset, line, origPos)
			}
		}
		if origPos, ok := valuePositions[fsetFile.Offset(pos)]; ok && !generated {
			// A package-level initializer runs before any statement, so the
			// file's name reaches the runtime only through one of its own
			// markers. Like a statement, it needs one on drift.
			if want := markerLine + (line - markerAtLine); !haveMarker || want != origPos.pos.Line {
				writeMarker(fsetFile.Position(pos).Offset, line, origPos)
			}
		}
		if origPos, ok := exprPositions[fsetFile.Offset(pos)]; ok && !generated {
			// A decoded multi-line literal shrinks to a shorter call, so a
			// later expression in the same statement, or a send arrow, drifts
			// unless it marks its own line. Write a marker only when the line
			// changed.
			if want := markerLine + (line - markerAtLine); !haveMarker || want != origPos.pos.Line {
				writeMarker(fsetFile.Position(pos).Offset, line, origPos)
			}
		}
		if origPos, ok := selectorDotPositions[fsetFile.Offset(pos)]; ok && !generated {
			// The compiler attributes a selector to its dot token, which the
			// receiver-start and field-identifier markers leave uncovered when
			// a decoded literal compresses the receiver.
			if want := markerLine + (line - markerAtLine); !haveMarker || want != origPos.pos.Line {
				writeMarker(fsetFile.Position(pos).Offset, line, origPos)
			}
		}
		// A package-level type declaration closes its own brace at depth one,
		// so only a type inside a function body can belong to a statement.
		if typePos, ok := typeEnds[fsetFile.Offset(pos)]; ok && !typePos.IsValid() && !generated && braceDepth >= 2 {
			// A generated type carries no position of its own and prints over
			// several lines, so the tokens after its closing brace have
			// drifted from the statement they belong to. Anchor them back to
			// the statement, which is the position the compiler reports for a
			// nil check inside the materialized expression.
			if stmtAtLine != 0 && line != stmtAtLine {
				writeMarker(fsetFile.Position(pos).Offset, line, stmtPosition)
			}
		}
		switch tok {
		case token.LPAREN:
			parenDepth++
		case token.RPAREN:
			parenDepth--
		case token.LBRACE:
			braceDepth++
		case token.RBRACE:
			braceDepth--
			if braceDepth == 0 && parenDepth == 0 {
				generated = false
			}
		}
		switch tok {
		case token.EOF:
			// Copy the rest and return.
			printBuf2.Write(src[copied:])
			return printBuf2.Bytes(), nil
		case token.COMMENT:
			// Omit comments from the final Go code, again.
			// Before we removed the comments from file.Comments,
			// but go/printer also grabs comments from some Doc ast.Node fields.
			// TODO: is there an easy way to filter all comments at once?
			if isGoDirective(lit) {
				continue // directives are kept
			}
			offset := fsetFile.Position(pos).Offset
			printBuf2.Write(src[copied:offset])
			copied = offset + len(lit)
		case token.IDENT:
			identIndex++
		case token.LPAREN:
			origPos, ok := callPositions[fsetFile.Offset(pos)]
			if !ok || generated {
				continue
			}
			writeMarker(fsetFile.Position(pos).Offset, line, origPos)
		}
	}
}

// isGoDirective reports whether a comment is a Go toolchain directive,
// such as "//go:linkname" or "//go:build".
func isGoDirective(comment string) bool {
	dir, ok := ast.ParseDirective(token.NoPos, comment)
	return ok && dir.Tool == "go"
}
