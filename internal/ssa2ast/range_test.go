package ssa2ast

import (
	"go/types"
	"testing"
)

func TestRangeType(t *testing.T) {
	_, _, _, pkg := mustParseAndTypeCheckFile(`package main
type counts map[string]int
type keys interface { ~map[float64]int | ~map[string]int }
func loop[M interface { keys; counts | map[string]int }, S ~string](m M, s S) {
	for range m {}
	for range s {}
}
`)
	params := pkg.Scope().Lookup("loop").(*types.Func).Signature().TypeParams()
	m := params.At(0)
	want := pkg.Scope().Lookup("counts").Type().Underlying()
	if got := RangeType(m); !types.Identical(got, want) || !types.AssignableTo(m, got) {
		t.Fatalf("map iterator type = %v, want %v", got, want)
	}
	if got := RangeType(params.At(1)); got != types.Typ[types.String] {
		t.Fatalf("string iterator type = %v, want string", got)
	}
}
