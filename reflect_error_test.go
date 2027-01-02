package main

import "testing"

func TestErrorWrappingFormats(t *testing.T) {
	for format, want := range map[string]bool{
		"%w":              true,
		"%v":              false,
		"%[1]w":           true,
		"%+[2]*.[3]*[1]w": true,
		"%%w":             false,
		"%%%w":            true,
		"%v with text":    false,
	} {
		if got := wrapsErrorFormat(format); got != want {
			t.Errorf("wrapsErrorFormat(%q) = %t, want %t", format, got, want)
		}
	}
}
