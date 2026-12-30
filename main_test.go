// Copyright (c) 2019, The Garble Authors.
// See LICENSE for licensing information.

package main

import (
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	mathrand "math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-quicktest/qt"
	"github.com/rogpeppe/go-internal/goproxytest"
	"github.com/rogpeppe/go-internal/gotooltest"
	"github.com/rogpeppe/go-internal/testscript"

	ah "mvdan.cc/garble/internal/asthelper"
	"mvdan.cc/garble/internal/literals"
)

var proxyURL string

func TestMain(m *testing.M) {
	// If GORACE is unset, lower the default of atexit_sleep_ms=1000,
	// since otherwise every execution of garble through the test binary
	// would sleep for one second before exiting.
	// Given how many times garble runs via toolexec, that is very slow!
	// If GORACE is set, we assume that the caller knows what they are doing,
	// and we don't try to replace or modify their flags.
	if os.Getenv("GORACE") == "" {
		os.Setenv("GORACE", "atexit_sleep_ms=10")
	}
	runGarble := func() {
		if pairs := os.Getenv("GARBLE_TEST_EXPORT_PLATFORMS"); pairs != "" {
			exportPlatformsForTest = strings.Fields(pairs)
		}
		main()
	}
	if os.Getenv("RUN_GARBLE_MAIN") == "true" {
		runGarble()
		return
	}
	testscript.Main(garbleMain{m}, map[string]func(){
		"garble":      runGarble,
		"fipscorrupt": corruptFIPSChecksum,
		"buildid": func() {
			if len(os.Args) != 2 {
				fmt.Fprintln(os.Stderr, "usage: buildid path")
				os.Exit(2)
			}
			id, err := buildidOf(os.Args[1])
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			fmt.Print(id)
		},
	})
}

type garbleMain struct {
	m *testing.M
}

func (m garbleMain) Run() int {
	// Start the Go proxy server running for all tests.
	srv, err := goproxytest.NewServer("testdata/mod", "")
	if err != nil {
		panic(fmt.Sprintf("cannot start proxy: %v", err))
	}
	proxyURL = srv.URL

	return m.m.Run()
}

var update = flag.Bool("u", false, "update testscript output files")

func TestScript(t *testing.T) {
	t.Parallel()

	execPath, err := os.Executable()
	qt.Assert(t, qt.IsNil(err))

	tempCacheDir := t.TempDir()

	hostCacheDir, err := os.UserCacheDir()
	qt.Assert(t, qt.IsNil(err))

	// All scripts use the same host Go environment.
	out, err := exec.Command("go", "env", "-json", "GOMODCACHE", "CGO_ENABLED").Output()
	qt.Assert(t, qt.IsNil(err))
	var host struct{ GOMODCACHE, CGO_ENABLED string }
	qt.Assert(t, qt.IsNil(json.Unmarshal(out, &host)))

	p := testscript.Params{
		Dir: filepath.Join("testdata", "script"),
		Setup: func(env *testscript.Env) error {
			// Use testdata/mod as our module proxy.
			env.Setenv("GOPROXY", proxyURL)

			// gotoolchain.txtar is one test which wants to reuse GOMODCACHE.
			env.Setenv("HOST_GOMODCACHE", host.GOMODCACHE)

			// We use our own GOPROXY above, so avoid using sum.golang.org,
			// as we would fail to update any go.sum file in the testscripts.
			env.Setenv("GONOSUMDB", "*")

			// "go build" starts many short-lived Go processes,
			// such as asm, buildid, compile, and link.
			// They don't allocate huge amounts of memory,
			// and they'll exit within seconds,
			// so using the GC is basically a waste of CPU.
			// Turn it off entirely, releasing memory on exit.
			//
			// We don't want this setting always on,
			// as it could result in memory problems for users.
			// But it helps for our test suite,
			// as the packages are relatively small.
			env.Setenv("GOGC", "off")

			env.Setenv("gofullversion", runtime.Version())
			env.Setenv("EXEC_PATH", execPath)

			if os.Getenv("GOCOVERDIR") != "" {
				// Don't share cache dirs with the host if we want to collect code
				// coverage. Otherwise, the coverage info might be incomplete.
				env.Setenv("GOCACHE", filepath.Join(tempCacheDir, "go-cache"))
				env.Setenv("GARBLE_CACHE", filepath.Join(tempCacheDir, "garble-cache"))
			} else {
				// GOCACHE is initialized by gotooltest to use the host's cache.
				env.Setenv("GARBLE_CACHE", filepath.Join(hostCacheDir, "garble"))
			}
			return nil
		},
		// TODO: this condition should probably be supported by gotooltest
		Condition: func(cond string) (bool, error) {
			if target, ok := strings.CutPrefix(cond, "host:"); ok {
				return target == runtime.GOOS+"/"+runtime.GOARCH, nil
			}
			switch cond {
			case "qemu-riscv64":
				_, err := exec.LookPath("qemu-riscv64")
				return err == nil, nil
			case "cgo":
				switch host.CGO_ENABLED {
				case "0", "1":
					return host.CGO_ENABLED == "1", nil
				default:
					return false, fmt.Errorf("unknown CGO_ENABLED: %q", host.CGO_ENABLED)
				}
			}
			return false, fmt.Errorf("unknown condition")
		},
		Cmds: map[string]func(ts *testscript.TestScript, neg bool, args []string){
			"sleep":             sleep,
			"cache-build":       cacheBuild,
			"stock-pclntab":     stockPCLNTab,
			"binsubstr":         binsubstr,
			"bincmp":            bincmp,
			"generate-literals": generateLiterals,
			"setenvfile":        setenvfile,
			"grepfiles":         grepfiles,
			"setup-go":          setupGo,
			"literal-inits": func(ts *testscript.TestScript, neg bool, args []string) {
				if neg || len(args) != 3 || (args[2] != "weak" && args[2] != "strong") {
					ts.Fatalf("usage: literal-inits source graph weak|strong")
				}
				checkLiteralInitReachability(ts, ts.MkAbs(args[0]), []byte(ts.ReadFile(args[1])), []int{0, 1}, func(i int) bool {
					return i == 0 || args[2] == "strong"
				})
			},
		},
		UpdateScripts:       *update,
		RequireExplicitExec: true,
		RequireUniqueNames:  true,
	}
	if err := gotooltest.Setup(&p); err != nil {
		t.Fatal(err)
	}
	testscript.Run(t, p)
}

func createFile(ts *testscript.TestScript, path string) *os.File {
	file, err := os.Create(ts.MkAbs(path))
	if err != nil {
		ts.Fatalf("%v", err)
	}
	return file
}

// sleep is akin to a shell's sleep builtin.
// Note that tests should almost never use this; it's currently only used to
// work around a low-level Go syscall race on Linux.
func sleep(ts *testscript.TestScript, neg bool, args []string) {
	if len(args) != 1 {
		ts.Fatalf("usage: sleep duration")
	}
	d, err := time.ParseDuration(args[0])
	if err != nil {
		ts.Fatalf("%v", err)
	}
	time.Sleep(d)
}

// Look for the stock Go 1.20+ pcHeader without linking to runtime internals.
// Include the padding, instruction quantum and pointer size to avoid matching
// unrelated occurrences of the magic number.
func stockPCLNTab(ts *testscript.TestScript, neg bool, args []string) {
	if len(args) != 1 {
		ts.Fatalf("usage: stock-pclntab file")
	}
	data := ts.ReadFile(args[0])
	var header [8]byte
	binary.NativeEndian.PutUint32(header[:], 0xfffffff1)
	header[7] = strconv.IntSize / 8
	found := false
	for _, quantum := range []byte{1, 2, 4} {
		header[6] = quantum
		if strings.Contains(data, string(header[:])) {
			found = true
			break
		}
	}
	if found == neg {
		ts.Fatalf("stock pclntab header in %s: found %t", args[0], found)
	}
}

func binsubstr(ts *testscript.TestScript, neg bool, args []string) {
	if len(args) < 2 {
		ts.Fatalf("usage: binsubstr file substr...")
	}
	data := ts.ReadFile(args[0])
	var failed []string
	for _, substr := range args[1:] {
		match := strings.Contains(data, substr)
		if match && neg {
			failed = append(failed, substr)
		} else if !match && !neg {
			failed = append(failed, substr)
		}
	}
	if len(failed) > 0 && neg {
		ts.Fatalf("unexpected match for %q in %s", failed, args[0])
	} else if len(failed) > 0 {
		ts.Fatalf("expected match for %q in %s", failed, args[0])
	}
}

func bincmp(ts *testscript.TestScript, neg bool, args []string) {
	if len(args) != 2 {
		ts.Fatalf("usage: bincmp file1 file2")
	}
	for _, arg := range args {
		switch arg {
		case "stdout", "stderr":
			ts.Fatalf("bincmp is for binary files. did you mean cmp?")
		}
	}
	data1 := ts.ReadFile(args[0])
	data2 := ts.ReadFile(args[1])
	if neg {
		if data1 == data2 {
			ts.Fatalf("%s and %s don't differ", args[0], args[1])
		}
		return
	}
	if data1 != data2 {
		outDir := "bincmp_output"
		err := os.MkdirAll(outDir, 0o777)
		ts.Check(err)

		file1, err := os.CreateTemp(outDir, "file1-*")
		ts.Check(err)
		_, err = file1.Write([]byte(data1))
		ts.Check(err)
		err = file1.Close()
		ts.Check(err)

		file2, err := os.CreateTemp(outDir, "file2-*")
		ts.Check(err)
		_, err = file2.Write([]byte(data2))
		ts.Check(err)
		err = file2.Close()
		ts.Check(err)

		ts.Logf("wrote files to %s and %s; try inspecting with diffoscope",
			file1.Name(), file2.Name())
		sizeDiff := len(data2) - len(data1)
		ts.Fatalf("%s and %s differ; size diff: %+d",
			args[0], args[1], sizeDiff)
	}
}

// Ensure deterministic randomness between test runs.
var testRand = mathrand.New(mathrand.NewSource(12345678))

const uniqueLitString = "garble_unique_string"

// generateLiterals creates a source file with random string literals appended
// to a global var in init, preventing the compiler from optimizing them away.
func generateLiterals(ts *testscript.TestScript, neg bool, args []string) {
	if neg {
		ts.Fatalf("unsupported: ! generate-literals")
	}
	if len(args) != 1 {
		ts.Fatalf("usage: generate-literals file")
	}

	codePath := args[0]

	// Global string variable to which which we append string literals: `var x = ""`
	globalVar := &ast.GenDecl{
		Tok: token.VAR,
		Specs: []ast.Spec{
			&ast.ValueSpec{
				Names: []*ast.Ident{ast.NewIdent("x")},
				Values: []ast.Expr{
					&ast.BasicLit{Kind: token.STRING, Value: `""`},
				},
			},
		},
	}

	var statements []ast.Stmt

	appendLiteral := func(size int) {
		buffer := make([]byte, size)
		testRand.Read(buffer)
		statements = append(statements, &ast.AssignStmt{
			Lhs: []ast.Expr{ast.NewIdent("x")},
			Tok: token.ADD_ASSIGN,
			Rhs: []ast.Expr{ah.StringLit(string(buffer) + uniqueLitString)},
		})
	}

	// 100 literals up to MaxSize, all containing uniqueLitString.
	for range 100 {
		appendLiteral(testRand.Intn(literals.MaxSize - len(uniqueLitString) + 1))
	}

	// 5 huge literals past MaxSize exercise the bounded-AST decoder.
	for range 5 {
		appendLiteral(literals.MaxSize + 1 + testRand.Intn(128<<10))
	}

	// An `init` function which includes all assignments from above
	initFunc := &ast.FuncDecl{
		Name: &ast.Ident{
			Name: "init",
		},
		Type: &ast.FuncType{},
		Body: ah.BlockStmt(statements...),
	}

	// A file with the global string variable and init function
	file := &ast.File{
		Name: ast.NewIdent("main"),
		Decls: []ast.Decl{
			globalVar,
			initFunc,
		},
	}

	codeFile := createFile(ts, codePath)
	defer codeFile.Close()

	if err := printer.Fprint(codeFile, token.NewFileSet(), file); err != nil {
		ts.Fatalf("%v", err)
	}
}

func setenvfile(ts *testscript.TestScript, neg bool, args []string) {
	if neg {
		ts.Fatalf("unsupported: ! setenvfile")
	}
	if len(args) != 2 {
		ts.Fatalf("usage: setenvfile name file")
	}

	ts.Setenv(args[0], ts.ReadFile(args[1]))
}

func grepfiles(ts *testscript.TestScript, neg bool, args []string) {
	if len(args) != 2 {
		ts.Fatalf("usage: grepfiles path pattern")
	}
	anyFound := false
	path, pattern := ts.MkAbs(args[0]), args[1]
	rx := regexp.MustCompile(pattern)
	if err := filepath.WalkDir(path, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if rx.MatchString(path) {
			if neg {
				return fmt.Errorf("%q matches %q", path, pattern)
			} else {
				anyFound = true
				return fs.SkipAll
			}
		}
		return nil
	}); err != nil {
		ts.Fatalf("%s", err)
	}
	if !neg && !anyFound {
		ts.Fatalf("no matches for %q", pattern)
	}
}

func setupGo(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) != 1 {
		ts.Fatalf("usage: setup-go version")
	}
	// Download the version of Go specified as an argument, cache it in GOMODCACHE,
	// and get its GOROOT directory inside the cache so we can use it.
	cmd := exec.Command("go", "env", "GOROOT")
	cmd.Env = append(cmd.Environ(), "GOTOOLCHAIN="+args[0])
	out, err := cmd.Output()
	ts.Check(err)

	goroot := strings.TrimSpace(string(out))

	ts.Setenv("PATH", filepath.Join(goroot, "bin")+string(os.PathListSeparator)+ts.Getenv("PATH"))
	// Remove GOROOT from the environment, as it is unnecessary and gets in the way
	// when we want to test GOTOOLCHAIN upgrades, which will need different GOROOTs.
	ts.Setenv("GOROOT", "")
}

func TestSplitFlagsFromFiles(t *testing.T) {
	t.Parallel()
	backing, err := filepath.Abs("backing.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, ext := range []string{".go", ".s"} {
		for _, path := range []string{"./backing.txt", backing} {
			flags := []string{"-p", "package.go", "-trimpath", backing + "=>original" + ext + ";unused=>", "-pack"}
			args := append(slices.Clone(flags), "normal"+ext, path)
			gotFlags, gotPaths, listed := splitFlagsFromFiles(args, ext)
			qt.Assert(t, qt.DeepEquals(gotFlags, flags))
			qt.Assert(t, qt.DeepEquals(gotPaths, []string{"normal" + ext, path}))
			qt.Assert(t, qt.Equals(listedBasename(listed, path), "original"+ext))
			qt.Assert(t, qt.Equals(listedBasename(listed, "normal"+ext), "normal"+ext))
		}
	}
}

func TestSplitFlagsFromArgs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
		want [2][]string
	}{
		{"Empty", []string{}, [2][]string{{}, nil}},
		{
			"JustFlags",
			[]string{"-foo", "bar", "-baz"},
			[2][]string{{"-foo", "bar", "-baz"}, nil},
		},
		{
			"JustArgs",
			[]string{"some", "pkgs"},
			[2][]string{{}, {"some", "pkgs"}},
		},
		{
			"FlagsAndArgs",
			[]string{"-foo=bar", "baz"},
			[2][]string{{"-foo=bar"}, {"baz"}},
		},
		{
			"BoolFlagsAndArgs",
			[]string{"-race", "pkg"},
			[2][]string{{"-race"}, {"pkg"}},
		},
		{
			"PrefixedBoolFlagsAndArgs",
			[]string{"-test.v", "pkg"},
			[2][]string{{"-test.v"}, {"pkg"}},
		},
		{
			"SeparatorAfterFlag",
			[]string{"-trimpath", "--", "pkg"},
			[2][]string{{"-trimpath", "--"}, {"pkg"}},
		},
		{
			"SeparatorFirst",
			[]string{"--", "pkg"},
			[2][]string{{"--"}, {"pkg"}},
		},
		{
			"LongBoolFlagsAndArgs",
			[]string{"--trimpath", "pkg"},
			[2][]string{{"--trimpath"}, {"pkg"}},
		},
		{
			"LongExplicitBoolFlag",
			[]string{"--race=false", "pkg"},
			[2][]string{{"--race=false"}, {"pkg"}},
		},
		{
			"LongValueFlag",
			[]string{"--tags", "tag", "pkg"},
			[2][]string{{"--tags", "tag"}, {"pkg"}},
		},
		{
			"ExplicitBoolFlag",
			[]string{"-race=true", "pkg"},
			[2][]string{{"-race=true"}, {"pkg"}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			flags, args := splitFlagsFromArgs(test.args, booleanFlags)
			got := [2][]string{flags, args}

			qt.Assert(t, qt.DeepEquals(got, test.want))
		})
	}
}

func TestSplitTestArgs(t *testing.T) {
	for _, test := range []struct {
		name     string
		goArgs   []string
		testArgs []string
	}{
		{"Args", []string{"."}, []string{"-args", "payload", "-race"}},
		{"LongArgs", []string{"-v"}, []string{"--args", "payload", "-race"}},
		{"Terminator", []string{"."}, []string{"--", "payload", "-race"}},
		{"FlagValues", []string{"--tags", "-args", "-test.run", "--args", ".", "-custom"}, []string{"--args", "-race"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			args := append(slices.Clone(test.goArgs), test.testArgs...)
			goArgs, testArgs := splitTestArgs(args)
			qt.Assert(t, qt.DeepEquals(goArgs, test.goArgs))
			qt.Assert(t, qt.DeepEquals(testArgs, test.testArgs))
		})
	}
}

func TestTestBooleanFlags(t *testing.T) {
	for _, name := range []string{"artifacts", "benchmem", "failfast", "fullpath", "short", "v"} {
		for _, prefix := range []string{"-", "-test.", "--test."} {
			arg := prefix + name
			flags, args := splitFlagsFromArgs([]string{arg, "pkg"}, booleanFlags)
			qt.Assert(t, qt.DeepEquals(flags, []string{arg}))
			qt.Assert(t, qt.DeepEquals(args, []string{"pkg"}))
			forwarded, _ := filterForwardBuildFlags([]string{arg, "-tags", "tag"})
			qt.Assert(t, qt.DeepEquals(forwarded, []string{"-tags", "tag"}))
		}
	}
}

func TestFilterForwardBuildFlags(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		flags []string
		want  []string
	}{
		{"Empty", []string{}, nil},
		{
			"NoBuild",
			[]string{"-short", "-json"},
			nil,
		},
		{
			"Mixed",
			[]string{"-short", "-tags", "foo", "-mod=readonly", "-json"},
			[]string{"-tags", "foo", "-mod=readonly"},
		},
		{
			"NonBinarySkipped",
			[]string{"-o", "binary", "-tags", "foo"},
			[]string{"-tags", "foo"},
		},
		{
			"UnknownTestBooleanThenBuildFlag",
			[]string{"-custom", "-tags=special", "-count=1"},
			[]string{"-tags=special"},
		},
		{
			"UnknownTestValueThenBuildFlag",
			[]string{"-custom", "value", "-tags", "special"},
			[]string{"-tags", "special"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, _ := filterForwardBuildFlags(test.flags)
			qt.Assert(t, qt.DeepEquals(got, test.want))
		})
	}
}

func TestCoverFlagDetection(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		flags []string
		want  bool
	}{
		{"Cover", []string{"-cover"}, true},
		{"CoverModeValue", []string{"-covermode=atomic"}, true},
		{"CoverPkg", []string{"-coverpkg", "./..."}, true},
		{"CoverFlagBesideTagValue", []string{"-tags", "covermode", "-cover"}, true},
		{"TagValueCover", []string{"-tags", "cover"}, false},
		{"TagValueCoverMode", []string{"-tags", "covermode"}, false},
		{"TagValueCoverPkg", []string{"-tags", "coverpkg"}, false},
		{"TagEqualsCoverMode", []string{"-tags=covermode"}, false},
		{"TagList", []string{"-tags", "covermode,extra"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			qt.Assert(t, qt.Equals(hasCoverBuildFlag(test.flags), test.want))
		})
	}
	for _, test := range []struct {
		name string
		args []string
		want bool
	}{
		{"CoverProfile", []string{"-coverprofile=out"}, true},
		{"CoverProfileSpace", []string{"-coverprofile", "out"}, true},
		{"TestCoverProfile", []string{"--test.coverprofile=out"}, true},
		{"RunValue", []string{"-run", "coverprofile"}, false},
		{"PackageName", []string{"coverprofile"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			qt.Assert(t, qt.Equals(hasCoverProfileFlag(test.args), test.want))
		})
	}
}

func TestFlagValue(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		flags    []string
		flagName string
		want     string
	}{
		{"StrSpace", []string{"-buildid", "bar"}, "-buildid", "bar"},
		{"StrSpaceDash", []string{"-buildid", "-bar"}, "-buildid", "-bar"},
		{"StrEqual", []string{"-buildid=bar"}, "-buildid", "bar"},
		{"StrEqualDash", []string{"-buildid=-bar"}, "-buildid", "-bar"},
		{"StrMissing", []string{"-foo"}, "-buildid", ""},
		{"StrNotFollowed", []string{"-buildid"}, "-buildid", ""},
		{"StrEmpty", []string{"-buildid="}, "-buildid", ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := flagValue(test.flags, test.flagName)
			qt.Assert(t, qt.DeepEquals(got, test.want))
		})
	}
}

func TestEffectiveBuildFlags(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		goflags string
		forward []string
		want    string
	}{
		{"NoGoflags", "", []string{"-ldflags=-X=main.v=argv"}, "-X=main.v=argv"},
		{"OnlyGoflags", "-ldflags=-X=main.v=goflags", nil, "-X=main.v=goflags"},
		{"CommandLineWins", "-ldflags=-X=main.v=goflags", []string{"-ldflags=-X=main.v=argv"}, "-X=main.v=argv"},
		{"DoubleDashGoflags", "--ldflags=-X=main.v=goflags", nil, "-X=main.v=goflags"},
		{"MalformedGoflags", "-ldflags='unterminated", []string{"-ldflags=-X=main.v=argv"}, "-X=main.v=argv"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := flagValue(effectiveBuildFlags(test.goflags, test.forward), "-ldflags")
			qt.Assert(t, qt.Equals(got, test.want))
		})
	}
}

// requireBuiltinSymbols asserts that the generated toolchain symbol table lists
// every name, reporting a missing symbol with the expectation it serves.
func requireBuiltinSymbols(t *testing.T, pkg, want string, names ...string) {
	t.Helper()
	for _, name := range names {
		if !slices.Contains(builtinSymbols[pkg], name) {
			t.Errorf("%s.%s %s", pkg, name, want)
		}
	}
}

func TestRuntimeFuncIDBuiltinSymbols(t *testing.T) {
	requireBuiltinSymbols(t, "runtime", "must be included in the assembler symbol map",
		"abort", "asmcgocall", "asyncPreempt", "cgocallback", "corostart",
		"debugCallV2", "deferreturn", "gcBgMarkWorker", "goexit", "gogo",
		"gopanic", "handleAsyncEvent", "main", "mcall", "morestack", "mstart",
		"panicwrap", "rt0_go", "runCleanups", "runFinalizers", "sigpanic",
		"systemstack", "systemstack_switch",
	)
}

func TestRuntimeGoexitToolchainDependency(t *testing.T) {
	if isToolchainNameDependency("runtime", "goexit") {
		t.Fatal("runtime.goexit must use the translated symbol map")
	}
	requireBuiltinSymbols(t, "runtime", "must be included in the linker symbol map", "goexit")
}

func TestRuntimeAddmoduledataBuiltinSymbol(t *testing.T) {
	requireBuiltinSymbols(t, "runtime", "must be included in the linker symbol map", "addmoduledata")
}

func TestRuntimeModuledataBuiltinSymbol(t *testing.T) {
	requireBuiltinSymbols(t, "runtime", "must be included in the linker symbol map", "moduledata", "modulehash")
}

func TestRuntimeAsmcgocallLandingpadBuiltinSymbol(t *testing.T) {
	requireBuiltinSymbols(t, "runtime", "must be included in the assembler symbol map", "asmcgocall_landingpad")
}

func TestRuntimeBuiltinSymbolsExcludeNonSymbolLiterals(t *testing.T) {
	for _, name := range []string{"elf_", "go", "retpoline", "test"} {
		if slices.Contains(builtinSymbols["runtime"], name) {
			t.Errorf("runtime.%s is not a complete symbol name", name)
		}
	}
}

func TestFuzzCoverageBoundarySymbols(t *testing.T) {
	requireBuiltinSymbols(t, "internal/fuzz", "must be included in the linker symbol map", "_counters", "_ecounters")
}

func TestRuntimeGeneratedLinkerSymbols(t *testing.T) {
	requireBuiltinSymbols(t, "runtime", "must be included in the linker symbol map", "buildVersion", "modinfo", "unreachableMethod")
}

func TestTranslatedNameCheckSymbols(t *testing.T) {
	requireBuiltinSymbols(t, "runtime",
		"must be in the symbol map so patched tools can translate the obfuscated name", "quoted", "throw")
	if isToolchainNameDependency("internal/abi", "NoEscape") ||
		!slices.Contains(mappedToolchainSymbols["internal/abi"], "NoEscape") {
		t.Error("internal/abi.NoEscape must use the translated symbol map for cheap-call recognition")
	}
	if isToolchainNameDependency("internal/cpu", "X86") ||
		!slices.Contains(mappedToolchainSymbols["internal/cpu"], "X86") {
		t.Error("internal/cpu.X86 must use the translated symbol map for cpufeatures guard recognition")
	}
}

// The patched linker translates a linkname reference back to its original
// name before consulting cmd/link's blockedLinknames allowlist. Every entry in
// that allowlist therefore needs a symbol-map declaration, or a reference from
// a disallowed package misses the allowlist and the push allowance lets it
// through. The allowlist also names the packages allowed to refer to each
// symbol, so every allowed referrer path needs a package-path-map entry or an
// obfuscated referrer is rejected.
func TestBlockedLinknameTableMatchesPinnedToolchain(t *testing.T) {
	out, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(strings.TrimSpace(string(out)), "src", "cmd", "link", "internal", "loader", "loader.go")
	file, err := parser.ParseFile(token.NewFileSet(), source, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	checkedReferrers := 0
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			valueSpec, ok := spec.(*ast.ValueSpec)
			if !ok || len(valueSpec.Names) != 1 || valueSpec.Names[0].Name != "blockedLinknames" || len(valueSpec.Values) != 1 {
				continue
			}
			composite, ok := valueSpec.Values[0].(*ast.CompositeLit)
			if !ok {
				t.Fatal("blockedLinknames is not a composite literal")
			}
			for _, elt := range composite.Elts {
				entry, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					t.Fatal("blockedLinknames entry is not a key-value pair")
				}
				refs, ok := entry.Value.(*ast.CompositeLit)
				if !ok {
					t.Fatal("blockedLinknames referrer list is not a composite literal")
				}
				for _, refElt := range refs.Elts {
					refLiteral, ok := refElt.(*ast.BasicLit)
					if !ok || refLiteral.Kind != token.STRING {
						t.Fatal("blockedLinknames referrer is not a string literal")
					}
					referrer, err := strconv.Unquote(refLiteral.Value)
					if err != nil {
						t.Fatal(err)
					}
					if !slices.Contains(blockedLinknameReferrers, referrer) {
						t.Errorf("blockedLinknameReferrers is missing %s", referrer)
					}
					checkedReferrers++
				}
				literal, ok := entry.Key.(*ast.BasicLit)
				if !ok || literal.Kind != token.STRING {
					t.Fatal("blockedLinknames key is not a string literal")
				}
				name, err := strconv.Unquote(literal.Value)
				if err != nil {
					t.Fatal(err)
				}
				dot := strings.LastIndexByte(name, '.')
				if dot < 1 || dot == len(name)-1 {
					continue // linker pseudo-symbol, not a package declaration
				}
				pkgPath, declName := name[:dot], name[dot+1:]
				if !slices.Contains(blockedLinknameSymbols[pkgPath], declName) {
					t.Errorf("blockedLinknameSymbols is missing %s.%s", pkgPath, declName)
				}
				checked++
			}
		}
	}
	if checked == 0 {
		t.Fatal("no blockedLinknames entries found in pinned toolchain")
	}
	if checkedReferrers == 0 {
		t.Fatal("no blockedLinknames referrers found in pinned toolchain")
	}
}

func TestRuntimeAllocationHelpersCanBeRenamed(t *testing.T) {
	for _, name := range []string{
		"mallocgcSmallNoScanSC2", "mallocgcSmallNoScanSC7",
		"mallocgcSmallScanNoHeaderSC1", "mallocgcSmallScanNoHeaderSC7",
		"mallocgcTinySC2",
	} {
		if !slices.Contains(builtinSymbols["runtime"], name) {
			t.Errorf("runtime.%s is missing from the symbol map", name)
		}
		if isToolchainNameDependency("runtime", name) {
			t.Errorf("runtime.%s is unnecessarily exempted from renaming", name)
		}
	}
}

func TestStructsHostLayoutToolchainDependency(t *testing.T) {
	if isToolchainNameDependency("structs", "HostLayout") ||
		!slices.Contains(mappedToolchainSymbols["structs"], "HostLayout") {
		t.Fatal("structs.HostLayout must use its translated declaration identity")
	}
}

func TestAsmIncludeSpelling(t *testing.T) {
	tests := []struct {
		line string
		want string
		rest string
		ok   bool
	}{
		{`#include "foo.h"`, `"foo.h"`, "", true},
		{`# include "foo.h"`, `"foo.h"`, "", true},
		{`#  include "foo.h"`, `"foo.h"`, "", true},
		{"#	include \"foo.h\"", `"foo.h"`, "", true},
		{`#include"foo.h"`, `"foo.h"`, "", true},
		{`#include "foo.h" // why`, `"foo.h"`, " // why", true},
		// cmd/asm's lexer reads '#' and then the next token, so a comment may
		// separate any of the directive's tokens.
		{`#/*c*/include "foo.h"`, `"foo.h"`, "", true},
		{`# /*c*/ include "foo.h"`, `"foo.h"`, "", true},
		{`#include/*c*/"foo.h"`, `"foo.h"`, "", true},
		{`#include /*c*/ "foo.h"`, `"foo.h"`, "", true},
		{`#include "foo.h" /* why */`, `"foo.h"`, " /* why */", true},
		{`#include_next "foo.h"`, "", "", false},
		{`#includedir "foo.h"`, "", "", false},
		{`#define foo "bar.h"`, "", "", false},
		{`#include`, "", "", false},
		{`#include foo.h`, "", "", false},
		{`MOVD $x, R3`, "", "", false},
	}
	for _, test := range tests {
		var state asmLineState
		start, end, ok := state.include(test.line)
		got, rest := "", ""
		if ok {
			got, rest = test.line[start:end], test.line[end:]
		}
		if got != test.want || rest != test.rest || ok != test.ok {
			t.Errorf("include(%q) = %q, %q, %v; want %q, %q, %v",
				test.line, got, rest, ok, test.want, test.rest, test.ok)
		}
	}
}

func TestAsmLineState(t *testing.T) {
	tests := []struct {
		name  string
		lines []string
		want  []string // the operand of the include on each line, or ""
	}{
		{"leading space", []string{` #include "a.h"`}, []string{`"a.h"`}},
		{"leading tab", []string{"	#include \"a.h\""}, []string{`"a.h"`}},
		{"leading spaces", []string{"  	 #include \"a.h\""}, []string{`"a.h"`}},
		{"block comment", []string{`/* note */ #include "a.h"`}, []string{`"a.h"`}},
		{"block comment then tab", []string{"/* note */	#include \"a.h\""}, []string{`"a.h"`}},
		{"// inside a block comment", []string{`/* see http://a.com */ #include "a.h"`}, []string{`"a.h"`}},
		{"block comment opened on an earlier line", []string{`/* note`, `   more */ #include "a.h"`}, []string{"", `"a.h"`}},
		{"block comment opened after code", []string{`TEXT ·f(SB) /* note`, ` */ #include "a.h"`}, []string{"", ""}},
		{"closed block comment after code", []string{`DATA ·m+0(SB)/8, $12 /* a // b */`, ` #include "a.h"`}, []string{"", `"a.h"`}},
		{"comment between hash and word", []string{`#/*c*/include "a.h"`}, []string{`"a.h"`}},
		{"comment between word and operand", []string{`#include/*c*/"a.h"`}, []string{`"a.h"`}},
		{"comment between hash and word spans lines", []string{`#/* note`, `   */include "a.h"`}, []string{"", `"a.h"`}},
		{"comment between word and operand spans lines", []string{`#include/* note`, `*/"a.h"`}, []string{"", `"a.h"`}},
		{"directive ends inside a comment", []string{`#/* note`}, []string{""}},
		{"code after a comment between hash and word", []string{`#/*c*/define X 1`, ` #include "a.h"`}, []string{"", `"a.h"`}},
		{"whole-line comment", []string{`//#include "a.h"`}, []string{""}},
		{"comment after code", []string{`TEXT ·f(SB),$0-8 // #include "a.h"`}, []string{""}},
		{"/* inside a string operand", []string{`DATA ·m+0(SB)/8, $"/*"`, ` #include "a.h"`}, []string{"", `"a.h"`}},
		{"not an include directive", []string{`#define X 1`, ` #include "a.h"`}, []string{"", `"a.h"`}},
		{"hash after code", []string{`TEXT ·f(SB) #include "a.h"`}, []string{""}},
		{"second directive on one line", []string{`#include "a.h" #include "b.h"`}, []string{`"a.h"`}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var state asmLineState
			for i, line := range test.lines {
				start, end, ok := state.include(line)
				operand := ""
				if ok {
					operand = line[start:end]
				}
				if ok != (test.want[i] != "") || operand != test.want[i] {
					t.Errorf("line %d %q: operand %q, %v; want %q", i, line, operand, ok, test.want[i])
				}
			}
		})
	}
}

func TestReplaceGoAsmNamesPreservesOtherIdentifiers(t *testing.T) {
	nameMap := map[string]string{
		"asm__size": "obfuscated__size",
		"wasm_pc":   "obfuscated_pc",
	}
	input := "#include \"garbled_asm_ppc64x.h\"\nMOVD $asm__size, R3\nCall wasm_pc_f_loop(SB)\nMOVD $wasm_pc, R4\n" +
		// A quoted operand and a comment are program text, not references to
		// the go_asm.h constant they spell.
		"DATA ·msg+0(SB)/12, $\"asm__size...\" // see asm__size above\n" +
		"DATA ·rune+0(SB)/1, $'a'\n"
	want := "#include \"garbled_asm_ppc64x.h\"\nMOVD $obfuscated__size, R3\nCall wasm_pc_f_loop(SB)\nMOVD $obfuscated_pc, R4\n" +
		"DATA ·msg+0(SB)/12, $\"asm__size...\" // see asm__size above\n" +
		"DATA ·rune+0(SB)/1, $'a'\n"
	if got := replaceGoAsmNames(input, nameMap); got != want {
		t.Fatalf("replaceGoAsmNames() = %q, want %q", got, want)
	}
}

func TestEmbedOpenByteBuffer(t *testing.T) {
	out, err := exec.Command("go", "env", "GOROOT").Output()
	qt.Assert(t, qt.IsNil(err))
	goroot := strings.TrimSpace(string(out))
	file, err := parser.ParseFile(fset, filepath.Join(goroot, "src", "embed", "embed.go"), nil, 0)
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsNil(patchEmbedPackage(file)))
	var source strings.Builder
	qt.Assert(t, qt.IsNil(printer.Fprint(&source, fset, file)))
	if !strings.Contains(source.String(), "func garbleEmbedDecode(s string) []byte") ||
		strings.Contains(source.String(), "string(garbleBlobDecode(s))") {
		t.Fatal("embed decode must return its byte buffer without a string copy")
	}
	ast.Inspect(file, func(n ast.Node) bool {
		spec, ok := n.(*ast.TypeSpec)
		if !ok || spec.Name.Name != "openFile" {
			return true
		}
		fields := spec.Type.(*ast.StructType).Fields.List
		field := fields[len(fields)-1]
		var typ strings.Builder
		qt.Assert(t, qt.IsNil(printer.Fprint(&typ, fset, field.Type)))
		qt.Assert(t, qt.Equals(field.Names[0].Name, "data"))
		qt.Assert(t, qt.Equals(typ.String(), "[]byte"))
		return false
	})
}

func TestReverseContentPreservesRuntimeFrames(t *testing.T) {
	const input = "runtime.main()\n	runtime/proc.go:1 +0x1\nruntime.goexit()\n	runtime/asm_amd64.s:1 +0x1\n"
	var out strings.Builder
	modified, err := reverseContent(&out, strings.NewReader(input), strings.NewReplacer(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if modified {
		t.Fatal("reverseContent reported a modification without a matching replacement")
	}
	if got := out.String(); got != input {
		t.Fatalf("reverseContent removed runtime frames:\n%s", got)
	}
}
