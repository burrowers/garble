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
		"go":     `[ "$1" != build ] || [ "$2" != -trimpath ] || [ "$3" != "$FAIL_MODULE/..." ]`,
		"garble": `echo "ran garble $*"`,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, tc := range []struct{ jobs, failModule string }{
		{"1", ""},
		{"1", "google.golang.org/protobuf"},
		{"2", ""},
		{"2", "golang.zx2c4.com/wireguard"},
		{"2", "github.com/andybalholm/brotli"},
	} {
		t.Run(tc.jobs+"/"+tc.failModule, func(t *testing.T) {
			t.Setenv("THIRD_PARTY_JOBS", tc.jobs)
			t.Setenv("FAIL_MODULE", tc.failModule)
			cmd := exec.Command("bash", "check-third-party.sh")
			out, err := cmd.CombinedOutput()
			if strings.Count(string(out), "ran garble -tiny build") < 3 {
				t.Fatalf("expected builds for multiple modules:\n%s", out)
			}
			wantStatus := 0
			if tc.failModule != "" {
				wantStatus = 1
			}
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != wantStatus {
				t.Fatalf("wanted exit status %d, got %v:\n%s", wantStatus, err, out)
			}
		})
	}
}
