// Copyright (c) 2026, The Garble Authors.
// See LICENSE for licensing information.

//go:build !windows

package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckThirdParty(t *testing.T) {
	bin := t.TempDir()
	for name, body := range map[string]string{
		"go":     `[ "$1" != build ] || [ "$FAIL_BUILD" != yes ]`,
		"garble": `echo "ran garble $*"`,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, failBuild := range []string{"no", "yes"} {
		t.Run("fail_build_"+failBuild, func(t *testing.T) {
			t.Setenv("FAIL_BUILD", failBuild)
			cmd := exec.Command("bash", "check-third-party.sh")
			out, err := cmd.CombinedOutput()
			if strings.Count(string(out), "ran garble -tiny build") < 2 {
				t.Fatalf("expected builds for multiple modules:\n%s", out)
			}
			wantStatus := 0
			// TODO: return a failing status when the baseline build fails.
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != wantStatus {
				t.Fatalf("wanted exit status %d, got %v:\n%s", wantStatus, err, out)
			}
		})
	}
}
