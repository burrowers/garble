package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"testing"
)

func TestParseOverlayPaths(t *testing.T) {
	dir := t.TempDir()
	listed := filepath.Join(dir, "lib.go")
	backing := filepath.Join(dir, "backing.go")
	other := filepath.Join(dir, "other.go")
	for path, name := range map[string]string{backing: "Backing", other: "Other"} {
		writeTestFile(t, path, []byte("package p; func "+name+"() {}"), 0600)
	}
	// The backing file is itself replaced when named as a source file.
	// cmd/go applies just one replacement for each input.
	restoreOnCleanup(t, &sourceOverlay)
	sourceOverlay = func() map[string]string {
		return map[string]string{listed: backing, backing: other}
	}
	pkg := &listedPackage{Dir: dir, ImportPath: "p", CompiledGoFiles: []string{"lib.go", "backing.go"}}
	for _, tc := range []struct {
		dir, path, wantName, wantFile string
	}{
		{dir, "lib.go", "Backing", listed},
		{dir, "backing.go", "Other", backing},
		{"", backing, "Backing", listed},
		{"", other, "Other", backing},
	} {
		files, err := parseFiles(pkg, tc.dir, []string{tc.path})
		if err != nil {
			t.Fatal(err)
		}
		fn := files[0].Decls[0].(*ast.FuncDecl)
		pos := fset.Position(fn.Pos())
		if fn.Name.Name != tc.wantName || pos.Filename != tc.wantFile {
			t.Errorf("%s: got %s in %s, want %s in %s", tc.path, fn.Name.Name, pos.Filename, tc.wantName, tc.wantFile)
		}
	}
}

func TestCompilerListedNames(t *testing.T) {
	// A backing file may be shared by different packages. Only the
	// current invocation's mapping should determine the listed name.
	dir := t.TempDir()
	backing := filepath.Join(dir, "backing.go")
	for _, name := range []string{"lib.go", "other.go"} {
		args := []string{"-trimpath", backing + "=>pkg/" + name + ";", "-trimpath", dir + "=>", backing}
		_, _, listed := splitFlagsFromFiles(args, ".go")
		if got := listedBasename(listed, backing); got != name {
			t.Errorf("listed name = %q, want %q", got, name)
		}
	}
}

func TestAsmOverlayBasename(t *testing.T) {
	// cmd/go runs the assembler in the imported package directory. The
	// build's relative overlay file cannot be read there.
	restoreOnCleanup(t, &sourceOverlay)
	sourceOverlay = func() map[string]string { return nil }
	restoreOnCleanup(t, &sharedCache)
	sharedCache = &sharedCacheType{ListedPackages: newListedPackages()}
	restoreOnCleanup(t, &sharedTempDir)
	sharedTempDir = t.TempDir()
	backing := filepath.Join(t.TempDir(), "backing.txt")
	writeTestFile(t, backing, []byte("// overlaid assembly\n"), 0600)
	pkg := &listedPackage{ImportPath: "example.com/sub", Name: "sub", SFiles: []string{"original.s"}}
	tf := transformer{curPkg: pkg}
	args, err := tf.transformAsm([]string{"-p", pkg.ImportPath, "-trimpath", backing + "=>example.com/sub/original.s;", "-gensymabis", backing})
	if err != nil {
		t.Fatal(err)
	}
	want := hashWithPackage(pkg, "original.s") + ".s"
	if got := filepath.Base(args[len(args)-1]); got != want {
		t.Fatalf("assembly file name = %q, want %q", got, want)
	}
}

// restoreOnCleanup restores *ptr when the test finishes.
func restoreOnCleanup[T any](tb testing.TB, ptr *T) {
	old := *ptr
	tb.Cleanup(func() { *ptr = old })
}

// parseTestFile parses src with fset, failing the test on a syntax error.
func parseTestFile(tb testing.TB, fset *token.FileSet, filename string, src any, mode parser.Mode) *ast.File {
	tb.Helper()
	file, err := parser.ParseFile(fset, filename, src, mode)
	if err != nil {
		tb.Fatal(err)
	}
	return file
}

// writeTestFile writes data to path, failing the test on error.
func writeTestFile(t *testing.T, path string, data []byte, perm os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, perm); err != nil {
		t.Fatal(err)
	}
}

// writeTestFileIn writes data to name under dir, creating parent directories.
func writeTestFileIn(t *testing.T, dir, name, data string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, []byte(data), 0o644)
	return path
}
