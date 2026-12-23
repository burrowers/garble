// Copyright (c) 2026, The Garble Authors.
// See LICENSE for licensing information.

//go:build linux

package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDocsOnly(t *testing.T) {
	dir := t.TempDir()
	script, err := filepath.Abs("ci-docs.sh")
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("GITHUB_OUTPUT", filepath.Join(dir, "output"))
	cmd := exec.Command("bash", "-ec", `
		git init -q
		commit() {
			git add -A
			git -c user.name=test -c user.email=test@example.com -c commit.gpgsign=false commit -qm test
		}
		echo code > main.go
		commit
		mkdir docs
		echo readme > README.md
		echo guide > docs/guide.md
		commit
		bash "$1"
		grep -qx docs=true output
		rm output

		echo more >> README.md
		echo change >> main.go
		commit
		bash "$1"
		test ! -e output

		mv main.go docs/code.md
		commit
		bash "$1"
		test ! -e output

		mkdir testdata
		echo fixture > testdata/example.md
		commit
		bash "$1"
		test ! -e output

		echo 'bad whitespace ' >> README.md
		commit
		! bash "$1" || exit 1
		test ! -e output
	`, "test", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestCITimings(t *testing.T) {
	dir := t.TempDir()
	summary := filepath.Join(dir, "summary")
	t.Setenv("GITHUB_STEP_SUMMARY", summary)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	const fakeGo = `#!/bin/bash
echo '--- PASS: TestFast (0.25s)'
echo '    --- FAIL: TestScript/slow (12.50s)'
echo 'failure details' >&2
exit 2
`
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte(fakeGo), 0755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "ci-test.sh")
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 2 || !strings.Contains(string(out), "failure details") {
		t.Fatalf("lost test failure: %v\n%s", err, out)
	}
	data, err := os.ReadFile(summary)
	if err != nil || !strings.Contains(string(out), string(data)) || !strings.Contains(string(data), "12.50s TestScript/slow\n0.25s TestFast") {
		t.Fatalf("unexpected timing summary: %v\n%s", err, data)
	}
}
