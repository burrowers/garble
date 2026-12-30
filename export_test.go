// Copyright (c) 2026, The Garble Authors.
// See LICENSE for licensing information.

package main

import (
	"crypto/sha256"
	"go/ast"
	"go/doc"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-quicktest/qt"
)

func TestExportHeaderDocs(t *testing.T) {
	t.Parallel()
	for name, prefix := range map[string]string{
		"undocumented": "",
		"package":      "// Package library provides an API.\n// Its package documentation stays intact.\n",
		"license":      "// SPDX-License-Identifier: MIT\n\n// Package library provides an API.\n",
		"block":        "/* Package library provides an API. */\n",
	} {
		t.Run(name, func(t *testing.T) {
			source := prefix + "package library\n\n// Public provides an API.\nfunc Public() {}\n"
			readDocs := func(source []byte) *doc.Package {
				t.Helper()
				fset := token.NewFileSet()
				file := parseTestFile(t, fset, "library.go", source, parser.ParseComments)
				pkg, err := doc.NewFromFiles(fset, []*ast.File{file}, "example.com/library")
				if err != nil {
					t.Fatal(err)
				}
				return pkg
			}
			before := readDocs([]byte(source))
			output, err := compactExportSource([]byte(source))
			if err != nil {
				t.Fatal(err)
			}
			after := readDocs(output)
			if after.Doc != before.Doc || len(after.Funcs) != 1 || after.Funcs[0].Doc != before.Funcs[0].Doc {
				t.Fatalf("export header changed godoc: package %q -> %q, functions %#v -> %#v", before.Doc, after.Doc, before.Funcs, after.Funcs)
			}
			const marker = "// DO NOT EDIT: code obfuscated by garble"
			if !strings.HasPrefix(string(output), marker+"\n\n") || strings.Count(string(output), marker) != 1 {
				t.Fatalf("missing standalone export header:\n%s", output)
			}
		})
	}
}

func TestExportLicenseCollision(t *testing.T) {
	t.Parallel()
	from, to := t.TempDir(), t.TempDir()
	for name, content := range map[string]string{
		filepath.Join(from, "LICENSE"): "license document",
		filepath.Join(to, "LICENSE"):   "existing asset",
	} {
		writeTestFile(t, name, []byte(content), 0o666)
	}
	if err := exportLicenses(from, to); err == nil || !strings.Contains(err.Error(), "license destination collision") {
		t.Fatalf("expected license destination collision, got %v", err)
	}
	data, err := os.ReadFile(filepath.Join(to, "LICENSE"))
	if err != nil || string(data) != "existing asset" {
		t.Fatalf("collision changed destination: %q, %v", data, err)
	}
}

func TestExportLicenseExtensions(t *testing.T) {
	t.Parallel()
	from, to := t.TempDir(), t.TempDir()
	files := map[string]string{
		"LICENSE":            "license document",
		"license.key":        "private activation key",
		"notice.c":           "source file",
		"COPYING.LESSER":     "lesser license",
		"COPYING.LIB":        "library license",
		"LICENSE.APACHE":     "apache license",
		"Copying.MIT":        "case preserved",
		"NOTICE.GO":          "package library",
		"license.go":         "package library",
		"COPYING.go":         "package library",
		"README.md":          "readme",
		"COPYING-LESSER.TXT": "hyphenated text",
		"LICENSE-MIT.md":     "mit license",
	}
	for name, content := range files {
		writeTestFile(t, filepath.Join(from, name), []byte(content), 0o666)
	}
	if err := os.Mkdir(filepath.Join(from, "LICENSE.d"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := exportLicenses(from, to); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"LICENSE", "COPYING.LESSER", "COPYING.LIB", "LICENSE.APACHE",
		"Copying.MIT", "COPYING-LESSER.TXT", "LICENSE-MIT.md",
	} {
		data, err := os.ReadFile(filepath.Join(to, name))
		if err != nil || string(data) != files[name] {
			t.Fatalf("%s: got %q, %v; want %q", name, data, err, files[name])
		}
	}
	for _, name := range []string{"NOTICE.GO", "license.go", "COPYING.go", "README.md", "LICENSE.d", "license.key", "notice.c"} {
		if _, err := os.Lstat(filepath.Join(to, name)); !os.IsNotExist(err) {
			t.Fatalf("%s should not be copied, got %v", name, err)
		}
	}
}

func TestExportReproducible(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	export := func(goos, arch, level string) map[string][32]byte {
		t.Helper()
		root := t.TempDir()
		src, out := filepath.Join(root, "src"), filepath.Join(root, "out")
		for name, data := range map[string]string{
			"go.mod":                  "module example.com/m\n\ngo 1.27\n",
			"LICENSE":                 "test license\n",
			"api.go":                  "package m\nimport \"example.com/m/internal/helper\"\nfunc Value() string { return helper.Text() }\n",
			"internal/helper/text.go": "package helper\nfunc Text() string { return \"private literal payload\" }\n",
			"feature.go":              "//go:build feature\n\npackage m\nconst Feature = true\n",
			"os_windows.go":           "package m\nconst Windows = true\n",
			"baseline.go":             "//go:build amd64.v1\n\npackage m\nconst Baseline = true\n",
		} {
			writeTestFileIn(t, src, name, data)
		}
		cmd := exec.Command(exe, "-seed=AAAAAAAAAAA", "-literals", "export", out, "./...")
		cmd.Dir = src
		// Cross both host settings so each OS sees both word sizes.
		// TestDiscoverExportBuilds checks the full platform list.
		cmd.Env = append(os.Environ(), "RUN_GARBLE_MAIN=true", "GOFLAGS=",
			"GARBLE_TEST_EXPORT_PLATFORMS=linux/amd64 linux/386 windows/amd64 windows/386",
			"GOOS="+goos, "GOARCH="+arch, "GOAMD64="+level)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("export: %v\n%s", err, output)
		}
		files := make(map[string][32]byte)
		tree := os.DirFS(out)
		err := fs.WalkDir(tree, ".", func(name string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			data, err := fs.ReadFile(tree, name)
			if err != nil {
				return err
			}
			files[name] = sha256.Sum256(data)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"api.go", "baseline.go", "feature.go", "os_windows.go", "LICENSE", "go.mod"} {
			if _, ok := files["example.com/m/"+name]; !ok {
				t.Fatalf("missing exported file %s", name)
			}
		}
		return files
	}
	a := export("linux", "amd64", "v1")
	b := export("windows", "386", "v3")
	qt.Assert(t, qt.DeepEquals(a, b))
}
