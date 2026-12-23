// Copyright (c) 2026, The Garble Authors.
// See LICENSE for licensing information.

package main

import (
	"path"
	"strings"
	"testing"
)

func TestExportInternalPaths(t *testing.T) {
	const module = "example.com/internal/lib"
	const root = module + "/pkg/internal/"
	names := []string{
		"a", "a-b", "a.b", "a.b/internal/api", "a/internal", "a/internal/deep/internal/leaf",
		"a0", "internal", "internal-b", "internal/child", "z",
	}
	selected := map[string]bool{module: true, module + "/pkg": true}
	for _, name := range names {
		selected[root+name] = true
	}
	paths := exportPackagePaths(module, selected)
	if paths[module] != module || paths[module+"/pkg"] != module+"/pkg" {
		t.Fatalf("renamed public paths: %v", paths)
	}
	prev := ""
	for _, name := range names {
		got := paths[root+name]
		if !strings.HasPrefix(got, root) || got <= prev {
			t.Fatalf("order changed at %s: %q follows %q", name, got, prev)
		}
		prev = got
		parent := root[:len(root)-1]
		for _, part := range strings.Split(name, "/") {
			child := parent + "/" + part
			dir, base := path.Split(paths[child])
			if dir != paths[parent]+"/" || (base == "internal") != (part == "internal") || (part != "internal" && part == base) {
				t.Fatalf("bad mapping for %s: %s", child, paths[child])
			}
			parent = child
		}
	}
}
