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

func TestCompilerListedNames(t *testing.T) {
	dir := t.TempDir()
	// add.go exists only in the overlay, and q lists other.go for the same
	// backing file that p lists lib.go for.
	pkg := &listedPackage{
		Dir:             dir,
		ImportPath:      "p",
		CompiledGoFiles: []string{"lib.go", "add.go"},
		SFiles:          []string{"asm.s"},
	}
	otherPkg := &listedPackage{Dir: dir, ImportPath: "q", CompiledGoFiles: []string{"other.go"}}
	restoreOnCleanup(t, &sourceOverlay)
	sourceOverlay = func() map[string]string { return nil }
	if names := compilerListedNames(pkg); names != nil {
		t.Errorf("without an overlay: got %v, want nil", names)
	}
	if got := listedBasename(nil, filepath.Join(dir, "lib.go")); got != "lib.go" {
		t.Errorf("without an overlay: got %s, want lib.go", got)
	}

	sourceOverlay = func() map[string]string {
		return map[string]string{
			filepath.Join(dir, "lib.go"):   filepath.Join(dir, "backing.txt"),
			filepath.Join(dir, "add.go"):   filepath.Join(dir, "added.txt"),
			filepath.Join(dir, "asm.s"):    filepath.Join(dir, "asm.txt"),
			filepath.Join(dir, "other.go"): filepath.Join(dir, "backing.txt"),
		}
	}
	names := compilerListedNames(pkg)
	for path, want := range map[string]string{
		filepath.Join(dir, "backing.txt"):  "lib.go",
		filepath.Join(dir, "added.txt"):    "add.go",
		filepath.Join(dir, "asm.txt"):      "asm.s",
		filepath.Join(dir, "unrelated.go"): "unrelated.go",
	} {
		if got := listedBasename(names, path); got != want {
			t.Errorf("listedBasename(%s): got %s, want %s", path, got, want)
		}
	}
	if got := listedBasename(compilerListedNames(otherPkg), filepath.Join(dir, "backing.txt")); got != "other.go" {
		t.Errorf("shared backing file: got %s, want other.go", got)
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
	// TODO: hash the listed name even if the overlay is unavailable.
	want := hashWithPackage(pkg, "backing.txt") + ".s"
	if got := filepath.Base(args[len(args)-1]); got != want {
		t.Fatalf("assembly file name = %q, want %q", got, want)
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
