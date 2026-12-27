// Copyright (c) 2026, The Garble Authors.
// See LICENSE for licensing information.

package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"strconv"
	"strings"

	"mvdan.cc/garble/internal/literals"
)

// The compiler's embedcfg resolves each pattern to filenames and filenames to
// absolute paths. Read that same manifest rather than expanding globs ourselves.
type embedConfig struct {
	Patterns map[string][]string
	Files    map[string]string
}

func (tf *transformer) obfuscateEmbeds(files []*ast.File, flags []string) error {
	var cfg embedConfig
	cfgPath := flagValue(flags, "-embedcfg")
	if cfgPath == "" {
		for _, f := range files {
			for _, group := range f.Comments {
				for _, c := range group.List {
					if strings.HasPrefix(c.Text, "//go:embed ") {
						return fmt.Errorf("//go:embed without -embedcfg")
					}
				}
			}
		}
		return nil
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("invalid embedcfg: %w", err)
	}
	used := make(map[string]bool)
	for _, f := range files {
		groups := make(map[*ast.Comment]*ast.CommentGroup)
		for _, group := range f.Comments {
			for _, comment := range group.List {
				groups[comment] = group
			}
		}
		prevEnd := f.Name.End()
		for _, decl := range f.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.VAR {
				prevEnd = decl.End()
				continue
			}
			for i, raw := range gen.Specs {
				spec := raw.(*ast.ValueSpec)
				// Go attaches //go:embed directives to the next declaration
				// even across blank lines and //-line comments, while go/ast
				// only records a comment group in Doc when it ends immediately
				// before the declaration. A non-parenthesized var declaration
				// also takes a directive written between its var keyword and
				// its name, where cmd/compile reads the pragma. Take the whole
				// leading region.
				lower, upper := prevEnd, spec.Pos()
				if gen.Lparen.IsValid() {
					lower = gen.Pos()
					if i > 0 {
						lower = gen.Specs[i-1].End()
					}
				}
				var comments []*ast.Comment
				for _, group := range f.Comments {
					if len(group.List) == 0 || group.End() <= lower || group.Pos() >= upper {
						continue
					}
					for _, comment := range group.List {
						if comment.Pos() > lower && comment.Pos() < upper {
							comments = append(comments, comment)
						}
					}
				}
				if len(comments) == 0 {
					continue
				}
				var patterns []string
				var consumed []*ast.Comment
				for _, comment := range comments {
					if !strings.HasPrefix(comment.Text, "//go:embed ") {
						// cmd/go collects the patterns of a directive with any
						// Unicode space after the name, while cmd/compile only
						// reads "//go:embed" and "//go:embed ". A directive
						// separated by a tab or a no-break space therefore
						// reaches the embedcfg although the compiler ignores it
						// and leaves the variable at its zero value, so account
						// for its files without rewriting the declaration.
						for _, pattern := range ignoredEmbedPatterns(comment.Text) {
							for _, name := range cfg.Patterns[pattern] {
								used[name] = true
							}
						}
						continue
					}
					directive, ok := ast.ParseDirective(comment.Slash, comment.Text)
					if !ok {
						return fmt.Errorf("invalid //go:embed directive")
					}
					args, err := directive.ParseArgs()
					if err != nil {
						return fmt.Errorf("invalid //go:embed: %w", err)
					}
					if len(args) == 0 {
						return fmt.Errorf("empty //go:embed directive")
					}
					for _, arg := range args {
						patterns = append(patterns, arg.Arg)
					}
					consumed = append(consumed, comment)
				}
				if len(patterns) == 0 {
					continue
				}
				if len(spec.Names) != 1 || len(spec.Values) != 0 {
					return fmt.Errorf("unsupported //go:embed declaration")
				}
				obj := tf.info.Defs[spec.Names[0]]
				if obj == nil {
					return fmt.Errorf("missing type for embedded variable %s", spec.Names[0].Name)
				}
				typ := obj.Type().Underlying()
				isString := false
				switch t := typ.(type) {
				case *types.Basic:
					isString = t.Info()&types.IsString != 0
					if !isString {
						return fmt.Errorf("embed does not support %s (%s)", spec.Names[0].Name, obj.Type())
					}
				case *types.Slice:
					elem, ok := t.Elem().Underlying().(*types.Basic)
					if !ok || elem.Kind() != types.Byte {
						return fmt.Errorf("embed does not support %s (%s)", spec.Names[0].Name, obj.Type())
					}
				default:
					if !isEmbedFS(obj.Type()) {
						return fmt.Errorf("embed does not support %s (%s)", spec.Names[0].Name, obj.Type())
					}
					for _, pattern := range patterns {
						matches, ok := cfg.Patterns[pattern]
						if !ok || len(matches) == 0 {
							return fmt.Errorf("embed: no files for pattern %q", pattern)
						}
						for _, name := range matches {
							used[name] = true
						}
					}
					continue
				}
				var names []string
				seen := make(map[string]bool)
				for _, pattern := range patterns {
					matches, ok := cfg.Patterns[pattern]
					if !ok || len(matches) == 0 {
						return fmt.Errorf("embed: no files for pattern %q", pattern)
					}
					// cmd/compile deduplicates resolved files across all
					// patterns of a variable before checking the count, so
					// repeated patterns naming one file stay valid.
					for _, name := range matches {
						if !seen[name] {
							seen[name] = true
							names = append(names, name)
						}
					}
				}
				if len(names) != 1 {
					return fmt.Errorf("embed: %s matches %d files; string and []byte require one", spec.Names[0].Name, len(names))
				}
				name := names[0]
				path, ok := cfg.Files[name]
				if !ok {
					return fmt.Errorf("embed: no file path for %q", name)
				}
				plain, err := os.ReadFile(path)
				if err != nil {
					return fmt.Errorf("embed: %q: %w", name, err)
				}
				// Defer decoder generation to the literal pass, which owns its proxy declarations.
				var expr ast.Expr = &ast.BasicLit{Kind: token.STRING, Value: `""`, ValuePos: spec.Names[0].Pos()}
				if tf.embeddedValues == nil {
					tf.embeddedValues = make(map[ast.Expr]literals.EmbeddedValue)
				}
				declared := types.Unalias(obj.Type())
				// A slice of a defined byte type cannot be converted from a []byte,
				// because Go's slice conversions need identical element types. A
				// string converts to either spelling, so decode those values as one
				// and convert the result to the declared type.
				fromString := false
				if !isString {
					if slice, ok := declared.Underlying().(*types.Slice); ok &&
						!types.Identical(slice.Elem(), types.Typ[types.Byte]) {
						fromString = true
					}
				}
				tf.embeddedValues[expr] = literals.EmbeddedValue{Data: plain, String: isString || fromString}
				if _, named := declared.(*types.Named); named || fromString {
					conv := &ast.CallExpr{Fun: spec.Type, Args: []ast.Expr{expr}, Lparen: expr.Pos()}
					expr = conv
				}
				if fromString {
					// An embedded slice has len == cap in plain Go, while a string
					// conversion may leave a larger capacity, so cap it at the
					// statically known plaintext length.
					size := &ast.BasicLit{Kind: token.INT, Value: strconv.Itoa(len(plain)), ValuePos: expr.Pos()}
					expr = &ast.SliceExpr{X: expr, High: size, Max: size, Lbrack: expr.Pos(), Rbrack: size.Pos()}
				}
				spec.Values = []ast.Expr{expr}
				// Keep comments attached to the AST, but remove only consumed directives.
				// The compiler must not attempt to embed plaintext beside our initializer.
				for _, comment := range consumed {
					group := groups[comment]
					if group == nil {
						continue
					}
					filtered := group.List[:0]
					for _, c := range group.List {
						if c != comment {
							filtered = append(filtered, c)
						}
					}
					group.List = filtered
				}
				kept := f.Comments[:0]
				for _, group := range f.Comments {
					if len(group.List) > 0 {
						kept = append(kept, group)
					}
				}
				f.Comments = kept
				if spec.Doc != nil && len(spec.Doc.List) == 0 {
					spec.Doc = nil
				}
				if gen.Doc != nil && len(gen.Doc.List) == 0 {
					gen.Doc = nil
				}
				used[name] = true
			}
			prevEnd = gen.End()
		}
	}
	for name := range cfg.Files {
		if !used[name] {
			return fmt.Errorf("embed: unhandled embedded file %q", name)
		}
	}
	return nil
}

// ignoredEmbedPatterns returns the patterns of a comment that cmd/go read as a
// //go:embed directive but cmd/compile does not, because its separator is not
// the single space the compiler requires.
func ignoredEmbedPatterns(text string) []string {
	directive, ok := ast.ParseDirective(token.NoPos, text)
	if !ok || directive.Tool != "go" || directive.Name != "embed" {
		return nil
	}
	args, err := directive.ParseArgs()
	if err != nil {
		// cmd/go ignores a malformed directive, and the compiler never reads it.
		return nil
	}
	patterns := make([]string, 0, len(args))
	for _, arg := range args {
		patterns = append(patterns, arg.Arg)
	}
	return patterns
}
