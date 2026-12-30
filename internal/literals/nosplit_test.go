package literals

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"math/rand"
	"strings"
	"testing"
)

func printedFunc(t *testing.T, fset *token.FileSet, file *ast.File, name string) string {
	t.Helper()
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == name {
			return printNode(t, fset, fn)
		}
	}
	t.Fatalf("function %s not found", name)
	return ""
}

// cmd/compile attaches a //go:nosplit pragma written between the func keyword
// and the declared name or receiver to the function, while go/ast leaves that
// comment out of FuncDecl.Doc. The literal pass must still skip the function.
func TestNoSplitDirectivePlacement(t *testing.T) {
	const source = `package main

type T struct{}

func
//go:nosplit
Between() string { return "between placement literal" }

func
//go:nosplit
(t *T) Method() string { return "method placement literal" }

//go:nosplit
func Doc() string { return "doc placement literal" }

func Plain() string { return "plain function literal" }
`
	for _, obf := range Obfuscators {
		t.Run(fmt.Sprintf("%T", obf), func(t *testing.T) {
			info := &types.Info{
				Types: make(map[ast.Expr]types.TypeAndValue),
				Defs:  make(map[*ast.Ident]types.Object),
				Uses:  make(map[*ast.Ident]types.Object),
			}
			file, fset := CheckSource(t, "nosplit", "nosplit.go", source, parser.ParseComments|parser.SkipObjectResolution, info)
			useObfuscator(t, file.Name.Name, obf)
			Obfuscate(rand.New(rand.NewSource(1)), file, info, nil, nil, nil, func(r *rand.Rand, base string) string {
				return fmt.Sprintf("%s%d", base, r.Uint64())
			})
			if _, err := new(types.Config).Check("nosplit", fset, []*ast.File{file}, nil); err != nil {
				t.Fatal(err)
			}
			for name, kept := range map[string]string{
				"Between": "between placement literal",
				"Method":  "method placement literal",
				"Doc":     "doc placement literal",
			} {
				if got := printedFunc(t, fset, file, name); !strings.Contains(got, kept) {
					t.Errorf("%s was obfuscated inside a //go:nosplit function:\n%s", name, got)
				}
			}
			if got := printedFunc(t, fset, file, "Plain"); strings.Contains(got, "plain function literal") {
				t.Errorf("Plain was not obfuscated:\n%s", got)
			}
		})
	}
}
