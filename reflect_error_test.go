package main

import "testing"

func TestErrorWrappingFormats(t *testing.T) {
	for format, want := range map[string]bool{
		"%w":    true,
		"%v":    false,
		"%[1]w": false, // TODO: recognize indexed verbs.
		"%%w":   true,  // TODO: skip escaped percent signs.
	} {
		if got := wrapsErrorFormat(format); got != want {
			t.Errorf("wrapsErrorFormat(%q) = %t, want %t", format, got, want)
		}
	}
}
