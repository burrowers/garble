package main

import (
	"go/ast"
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

// restoreOnCleanup restores *ptr when the test finishes.
func restoreOnCleanup[T any](tb testing.TB, ptr *T) {
	old := *ptr
	tb.Cleanup(func() { *ptr = old })
}

// writeTestFile writes data to path, failing the test on error.
func writeTestFile(t *testing.T, path string, data []byte, perm os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, perm); err != nil {
		t.Fatal(err)
	}
}
