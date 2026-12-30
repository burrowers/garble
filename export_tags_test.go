// Copyright (c) 2026, The Garble Authors.
// See LICENSE for licensing information.

package main

import (
	"go/build/constraint"
	"testing"
)

func TestExportConstraintSatisfiable(t *testing.T) {
	t.Parallel()
	tags, err := newExportTags([]string{
		"linux/amd64", "windows/amd64", "android/arm64", "darwin/arm64",
		"ios/arm64", "illumos/amd64", "plan9/amd64", "wasip1/wasm",
	})
	if err != nil {
		t.Fatal(err)
	}
	for expr, want := range map[string]bool{
		"cgo && !cgo": false,
		"ignore && (a || b || c || d || e || f || g || h || i || j || k || l || m || n || o || p || q)": false,
		"race && !race":                           false,
		"msan && !msan":                           false,
		"asan && !asan":                           false,
		"boringcrypto && !boringcrypto":           false,
		"goexperiment.simd && !goexperiment.simd": false,
		"windows && linux":                        false,
		"amd64 && arm64":                          false,
		"linux && !unix":                          false,
		"windows && unix":                         false,
		"plan9 && unix":                           false,
		"android && !linux":                       false,
		"ios && !darwin":                          false,
		"illumos && !solaris":                     false,
		"gc && gccgo":                             false,
		"!gc":                                     false,
		"ignore":                                  false,
		"ignore && cgo":                           false,
		"mytag && !mytag":                         false,
		"cgo || !cgo":                             true,
		"ignore || cgo":                           true,
		"!cgo":                                    true,
		"windows || linux":                        true,
		"linux && unix":                           true,
		"android && linux":                        true,
		"ios && darwin":                           true,
		"illumos && solaris":                      true,
		"linux && mytag":                          true,
		"linux && (mytag || !mytag)":              true,
	} {
		parsed, err := constraint.Parse("//go:build " + expr)
		if err != nil {
			t.Fatalf("parse %q: %v", expr, err)
		}
		if got := tags.constraintSatisfiable(parsed); got != want {
			t.Errorf("constraintSatisfiable(%q) = %v, want %v", expr, got, want)
		}
	}
}
