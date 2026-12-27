// Copyright (c) 2019, The Garble Authors.
// See LICENSE for licensing information.

// garble obfuscates Go code by wrapping the Go toolchain.
package main

import (
	"bytes"
	"cmp"
	cryptorand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/token"
	"go/version"
	"io"
	"io/fs"
	"iter"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"strconv"
	"strings"
	"time"

	"mvdan.cc/garble/internal/patcher"
)

const actionGraphFileName = "action-graph.json"

// forwardBuildFlags is obtained from 'go help build' as of Go 1.21.
var forwardBuildFlags = map[string]bool{
	// These shouldn't be used in nested cmd/go calls.
	"-a": false,
	"-n": false,
	"-x": false,
	"-v": false,

	// These are always set by garble.
	"-trimpath": false,
	"-toolexec": false,
	"-buildvcs": false,

	"-C":             true,
	"-asan":          true,
	"-asmflags":      true,
	"-buildmode":     true,
	"-compiler":      true,
	"-cover":         true,
	"-covermode":     true,
	"-coverpkg":      true,
	"-gccgoflags":    true,
	"-gcflags":       true,
	"-installsuffix": true,
	"-ldflags":       true,
	"-linkshared":    true,
	"-mod":           true,
	"-modcacherw":    true,
	"-modfile":       true,
	"-msan":          true,
	"-overlay":       true,
	"-p":             true,
	"-pgo":           true,
	"-pkgdir":        true,
	"-race":          true,
	"-tags":          true,
	"-test":          true, // go list -test loads test variants for reverse.
	"-work":          true,
	"-workfile":      true,
}

// booleanFlags is obtained from 'go help build' and 'go help testflag' as of Go 1.21.
var booleanFlags = map[string]bool{
	// Shared build flags.
	"-a":          true,
	"-asan":       true,
	"-buildvcs":   true,
	"-cover":      true,
	"-i":          true,
	"-linkshared": true,
	"-modcacherw": true,
	"-msan":       true,
	"-n":          true,
	"-race":       true,
	"-trimpath":   true,
	"-v":          true,
	"-work":       true,
	"-x":          true,

	// Test flags.
	"-artifacts": true,
	"-benchmem":  true,
	"-c":         true,
	"-failfast":  true,
	"-fullpath":  true,
	"-json":      true,
	"-short":     true,
	"-test":      true,

	"-test.artifacts": true,
	"-test.benchmem":  true,
	"-test.failfast":  true,
	"-test.fullpath":  true,
	"-test.short":     true,
	"-test.v":         true,
}

// linkerBooleanFlags is obtained from 'go tool link -help' as of Go 1.27.
var linkerBooleanFlags = map[string]bool{
	"-a":             true,
	"-asan":          true,
	"-aslr":          true,
	"-bindnow":       true,
	"-c":             true,
	"-checklinkname": true,
	"-compressdwarf": true,
	"-d":             true,
	"-debugnosplit":  true,
	"-dumpdep":       true,
	"-e":             true,
	"-f":             true,
	"-g":             true,
	"-h":             true,
	"-linkshared":    true,
	"-msan":          true,
	"-n":             true,
	"-pruneweakmap":  true,
	"-race":          true,
	"-s":             true,
	"-v":             true,
	"-w":             true,
}

var flagSet = flag.NewFlagSet("garble", flag.ExitOnError)
var rxGarbleFlag = regexp.MustCompile(`-(?:literals|tiny|debug|debugdir|seed|wordlist)(?:$|=)`)

var (
	flagLiterals bool
	flagTiny     bool
	flagDebug    bool
	flagDebugDir string
	flagSeed     seedFlag
	flagWordList string
	// TODO(pagran): in the future, when control flow obfuscation will be stable migrate to flag
	flagControlFlow = os.Getenv("GARBLE_EXPERIMENTAL_CONTROLFLOW") == "1"

	// Presumably OK to share fset across packages.
	fset = token.NewFileSet()

	sharedTempDir string
)

func init() {
	flagSet.Usage = usage
	flagSet.StringVar(&flagWordList, "wordlist", "", "Use combinations of words from a newline-separated file for obfuscated names")
	flagSet.BoolVar(&flagLiterals, "literals", false, "Obfuscate literals and embedded files")
	flagSet.BoolVar(&flagTiny, "tiny", false, "Optimize for binary size, losing some ability to reverse the process")
	flagSet.BoolVar(&flagDebug, "debug", false, "Print debug logs to stderr")
	flagSet.StringVar(&flagDebugDir, "debugdir", "", "Write source and obfuscated trees to a directory, e.g. -debugdir=out")
	flagSet.Var(&flagSeed, "seed", "Provide a base64-encoded seed, e.g. -seed=o9WDTZ4CN4w\nFor a random seed, provide -seed=random")
}

func main() {
	if dir := os.Getenv("GARBLE_WRITE_CPUPROFILES"); dir != "" {
		f, err := os.CreateTemp(dir, "garble-cpu-*.pprof")
		if err != nil {
			panic(err)
		}
		if err := pprof.StartCPUProfile(f); err != nil {
			panic(err)
		}
		defer func() {
			pprof.StopCPUProfile()
			if err := f.Close(); err != nil {
				panic(err)
			}
		}()
	}
	defer func() {
		if dir := os.Getenv("GARBLE_WRITE_MEMPROFILES"); dir != "" {
			f, err := os.CreateTemp(dir, "garble-mem-*.pprof")
			if err != nil {
				panic(err)
			}
			runtime.GC() // get up-to-date statistics
			if err := pprof.WriteHeapProfile(f); err != nil {
				panic(err)
			}
			if err := f.Close(); err != nil {
				panic(err)
			}
		}
		if dir := os.Getenv("GARBLE_WRITE_ALLOCS"); dir != "" {
			var memStats runtime.MemStats
			runtime.ReadMemStats(&memStats)
			f, err := os.CreateTemp(dir, "garble-allocs-*.txt")
			if err != nil {
				panic(err)
			}
			// The alloc count followed by the total bytes allocated.
			fmt.Fprintf(f, "%d %d\n", memStats.Mallocs, memStats.TotalAlloc)
			if err := f.Close(); err != nil {
				panic(err)
			}
		}
	}()
	flagSet.Parse(os.Args[1:])
	log.SetPrefix("[garble] ")
	log.SetFlags(0) // no timestamps, as they aren't very useful
	if flagDebug {
		// TODO: cover this in the tests.
		log.SetOutput(&uniqueLineWriter{out: os.Stderr})
	} else {
		log.SetOutput(io.Discard)
	}
	args := flagSet.Args()
	if len(args) < 1 {
		usage()
		os.Exit(2)
	}

	// If a random seed was used, the user won't be able to reproduce the
	// same output or failure unless we print the random seed we chose.
	// If the build failed and a random seed was used,
	// the failure might not reproduce with a different seed.
	// Print it before we exit.
	if flagSeed.random {
		fmt.Fprintf(os.Stderr, "-seed chosen at random: %s\n", base64.RawStdEncoding.EncodeToString(flagSeed.bytes))
	}
	if err := mainErr(args); err != nil {
		if code, ok := err.(errJustExit); ok {
			os.Exit(int(code))
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type errJustExit int

func (e errJustExit) Error() string { return fmt.Sprintf("exit: %d", e) }

func mainErr(args []string) error {
	command, args := args[0], args[1:]

	// Catch users reaching for `go build -toolexec=garble`.
	if command != "toolexec" && len(args) == 1 && args[0] == "-V=full" {
		return fmt.Errorf(`did you run "go [command] -toolexec=garble" instead of "garble [command]"?`)
	}

	switch command {
	case "help":
		if hasHelpFlag(args) || len(args) > 1 {
			fmt.Fprintf(os.Stderr, "usage: garble help [command]\n")
			return errJustExit(0)
		}
		if len(args) == 1 {
			return mainErr([]string{args[0], "-h"})
		}
		usage()
		return errJustExit(0)
	case "version":
		if hasHelpFlag(args) || len(args) > 0 {
			fmt.Fprintf(os.Stderr, "usage: garble version\n")
			return errJustExit(2)
		}
		writeGarbleVersion(os.Stdout)
		return nil
	case "export":
		return commandExport(args)
	case "reverse":
		return commandReverse(args)
	case "map":
		return commandMap(args)
	case "bug":
		return commandBug(args)
	case "build", "test", "run", "install":
		cmd, err := toolexecCmd(command, args)
		defer func() {
			if err := os.RemoveAll(sharedTempDir); err != nil {
				fmt.Fprintf(os.Stderr, "could not clean up GARBLE_SHARED: %v\n", err)
			}
			// skip the trim if we didn't even start a build
			if sharedCache != nil && sharedCache.CacheDir != "" {
				fsCache, err := openCache()
				if err == nil {
					err = fsCache.Trim()
				}
				if err != nil {
					fmt.Fprintf(os.Stderr, "could not trim GARBLE_CACHE: %v\n", err)
				}
			}
		}()
		// Deferred calls run in reverse order, so this waits before the cleanup
		// above removes the directory the linker is being built in.
		defer waitForPatchedLinker()
		if err != nil {
			return err
		}
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		log.Printf("calling via toolexec: %s", cmd)
		if err := cmd.Run(); err != nil {
			return err
		}
		return restoreDebugDirFromCache()

	case "toolexec":
		sharedTempDir = os.Getenv("GARBLE_SHARED")
		args, err := readToolArgs(args)
		if err != nil {
			return err
		}
		methodNamesFile := ""
		_, tool := filepath.Split(args[0])
		if runtime.GOOS == "windows" {
			tool = strings.TrimSuffix(tool, ".exe")
		}
		transform := transformMethods[tool]
		transformed := args[1:]
		var tf transformer
		// Certificates must come from this transformation, never an ambient build.
		os.Unsetenv("GARBLE_LITERAL_INITS") // Clear the retired inline transport too.
		os.Unsetenv(patcher.LiteralInitsEnv)
		if transform != nil {
			startTime := time.Now()
			log.Printf("transforming %s with args: %s", tool, strings.Join(transformed, " "))

			// We're in a toolexec sub-process, not directly called by the user.
			// Load the shared data and wrap the tool, like the compiler or linker.
			if err := loadSharedCache(); err != nil {
				return err
			}

			if len(args) == 2 && args[1] == "-V=full" {
				return alterToolVersion(tool, args)
			}
			toolexecImportPath := os.Getenv("TOOLEXEC_IMPORTPATH")
			tf.curPkg = sharedCache.ListedPackages.getForTool(toolexecImportPath)
			if tf.curPkg == nil {
				return fmt.Errorf("TOOLEXEC_IMPORTPATH package not found in listed packages: %s", toolexecImportPath)
			}
			tf.origImporter = importerForPkg(tf.curPkg)

			var err error
			if transformed, err = transform(&tf, transformed); err != nil {
				return err
			}
			methodNamesFile = tf.compilerMethodNames
			if methodNamesFile != "" {
				defer os.Remove(methodNamesFile)
			}
			log.Printf("transformed args for %s in %s: %s", tool, debugSince(startTime), strings.Join(transformed, " "))
		} else {
			log.Printf("skipping transform on %s with args: %s", tool, strings.Join(transformed, " "))
		}

		executablePath := args[0]
		switch tool {
		case "compile", "asm":
			certificates := make(map[string]string, len(tf.literalGlobalInits))
			if tool == "compile" {
				// Libraries and future plugins can reference globals outside this live graph.
				// Compiler -shared is only PIC, including ordinary Darwin arm64 executables.
				strong := sharedCache.strongLiteralInit()
				for _, init := range tf.literalGlobalInits {
					if init.IfStatic {
						// A replacement is a strong assignment, independent of
						// the weak-call optimization for ordinary literal inits.
						certificates["-X "+init.Global.Name] = init.Factory
						continue
					}
					if strong {
						continue
					}
					// Aliases can coalesce with another package's BSS definition,
					// losing the R_KEEP edge that retains the owner's initializer.
					if tf.linknamedGlobals[tf.info.Defs[init.Global]] {
						continue
					}
					certificates[init.Global.Name] = init.Factory
				}
			}
			if len(certificates) > 0 {
				encoded, err := json.Marshal(certificates)
				if err != nil {
					return err
				}
				// A private per-invocation file survives until the compiler exits.
				// The root build also removes sharedTempDir after all workers finish.
				manifest, err := os.CreateTemp(sharedTempDir, "literal-inits-*.json")
				if err != nil {
					return fmt.Errorf("cannot create literal init certificate: %w", err)
				}
				defer os.Remove(manifest.Name())
				_, writeErr := manifest.Write(encoded)
				closeErr := manifest.Close()
				if writeErr != nil {
					return fmt.Errorf("cannot write literal init certificate: %w", writeErr)
				}
				if closeErr != nil {
					return fmt.Errorf("cannot close literal init certificate: %w", closeErr)
				}
				if err := os.Setenv(patcher.LiteralInitsEnv, manifest.Name()); err != nil {
					return err
				}
			}
			if sharedCache.RuntimePkgPathMap == "" && sharedCache.SymbolMap == "" && len(certificates) == 0 && !tf.hasEmbeddedNames {
				break
			}
			patch, name := patcher.PatchCompiler, "compiler"
			if tool == "asm" {
				patch, name = patcher.PatchAssembler, "assembler"
			}
			modifiedPath, err := patch(
				os.Getenv(patcher.GoSrcEnv), sharedCache.GoEnv.GOROOT,
				sharedCache.GoEnv.GOVERSION, sharedCache.CacheDir, sharedTempDir,
			)
			if err != nil {
				return fmt.Errorf("cannot get modified %s: %v", name, err)
			}
			executablePath = modifiedPath
			// The root process wrote both maps before it started `go`; write
			// them here only when this process did not inherit the paths.
			if err := writeNameMapFiles(false); err != nil {
				return err
			}
			log.Printf("replaced %s with: %s", name, executablePath)
		case "link":
			modifiedPath, err := patcher.PatchLinker(
				sharedCache.GoEnv.GOROOT, sharedCache.GoEnv.GOVERSION,
				sharedCache.CacheDir, sharedTempDir,
			)
			if err != nil {
				return fmt.Errorf("cannot get modified linker: %v", err)
			}
			executablePath = modifiedPath
			os.Setenv(patcher.MagicValueEnv, strconv.FormatUint(uint64(magicValue()), 10))
			os.Setenv(patcher.EntryOffKeyEnv, strconv.FormatUint(uint64(entryOffKey()), 10))
			os.Setenv(patcher.TinyEnv, strconv.FormatBool(flagTiny))
			log.Printf("replaced linker with: %s", executablePath)
		}

		cmd := exec.Command(executablePath, transformed...)
		cmd.Env = append(cmd.Environ(), patcher.MethodMapEnv+"="+methodNamesFile)
		cleanup, err := toolResponseFile(cmd, tool)
		if err != nil {
			return fmt.Errorf("cannot write tool arguments: %w", err)
		}
		defer cleanup()
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if tool != "compile" && tool != "asm" && tool != "link" {
			return cmd.Run()
		}
		if err := runTool(cmd); err != nil {
			return err
		}
		if tool == "compile" && len(tf.curPkgCache.ReflectObjectNames) > 0 {
			archive := flagValue(transformed, "-linkobj")
			if archive == "" {
				archive = flagValue(transformed, "-o")
			}
			return appendReflectArchiveMember(archive, tf.curPkgCache.ReflectObjectNames)
		}
		return nil
	default:
		return fmt.Errorf("unknown command: %q", command)
	}
}

// writeNameMapFiles writes the package-path and symbol maps that the patched
// compiler, assembler and linker resolve names with, and points their
// environment variables at the files. A complete map cannot travel in the
// environment itself: execve limits a single string to MAX_ARG_STRLEN, and
// -wordlist makes the generated names, and with them the symbol map, user-sized.
//
// The root process writes both files once before it starts `go`, so every
// toolexec and tool process inherits the paths. A toolexec process that did not
// inherit them writes its own copy from the shared cache.
func writeNameMapFiles(overwrite bool) error {
	for _, m := range []struct{ env, name, value string }{
		{patcher.PkgPathMapEnv, "pkgpath-map.txt", sharedCache.RuntimePkgPathMap},
		{patcher.SymbolMapEnv, "symbol-map.txt", sharedCache.SymbolMap},
	} {
		if m.value == "" || (!overwrite && os.Getenv(m.env) != "") {
			continue
		}
		path := filepath.Join(sharedTempDir, m.name)
		if err := os.WriteFile(path, []byte(m.value), 0o600); err != nil {
			return fmt.Errorf("cannot write %s: %w", m.name, err)
		}
		if err := os.Setenv(m.env, path); err != nil {
			return err
		}
	}
	return nil
}

// patchedLinkerDone is closed once startPatchingLinker's work has finished.
var patchedLinkerDone chan struct{}

// startPatchingLinker prepares the patched linker in the background, so that the
// link step at the end of a build doesn't have to wait for it. Errors are only
// logged, as the link step patches the linker itself and reports any error then.
//
// Note that we start before toolexecCmd's `go list` rather than after it, as by
// then there is too little of the build left to overlap with.
func startPatchingLinker() {
	patchedLinkerDone = make(chan struct{})
	go func() {
		defer close(patchedLinkerDone)
		startTime := time.Now()
		_, err := patcher.PatchLinker(sharedCache.GoEnv.GOROOT, sharedCache.GoEnv.GOVERSION, sharedCache.CacheDir, sharedTempDir)
		if err != nil {
			log.Printf("could not prepare the linker ahead of time: %v", err)
			return
		}
		log.Printf("prepared the linker in %s", debugSince(startTime))
	}()
}

// waitForPatchedLinker waits for startPatchingLinker, which must happen before
// the shared temporary directory it builds in is removed.
func waitForPatchedLinker() {
	if patchedLinkerDone != nil {
		<-patchedLinkerDone
	}
}

// toolexecCmd builds an *exec.Cmd which is set up for running "go <command>"
// with -toolexec=garble and the supplied arguments.
//
// Note that it uses and modifies global state; in general, it should only be
// called once from mainErr in the top-level garble process.
func toolexecCmd(command string, args []string) (*exec.Cmd, error) {
	var testArgs []string
	if command == "test" {
		args, testArgs = splitTestArgs(args)
	}
	// Split the flags from the package arguments, since we'll need
	// to run 'go list' on the same set of packages.
	flags, args := splitFlagsFromArgs(args, booleanFlags)
	var trailingFlags []string
	if command == "test" {
		// Go accepts test and build flags after the package list as well.
		for i, arg := range args {
			if strings.HasPrefix(arg, "-") {
				trailingFlags = args[i:]
				break
			}
		}
	}
	// Go handles a leading -C before loading module and toolchain settings.
	// Consume it here so our injected flags do not precede it in nested calls.
	if len(flags) > 0 {
		first := flags[0]
		if strings.HasPrefix(first, "--") {
			first = first[1:]
		}
		if first == "-C" || strings.HasPrefix(first, "-C=") {
			var dir string
			if first == "-C" {
				if len(flags) < 2 {
					return nil, fmt.Errorf("flag needs an argument: -C")
				}
				dir, flags = flags[1], flags[2:]
			} else {
				dir, flags = strings.TrimPrefix(first, "-C="), flags[1:]
			}
			if err := os.Chdir(dir); err != nil {
				return nil, err
			}
		}
	}
	if hasHelpFlag(flags) {
		out, _ := exec.Command("go", command, "-h").CombinedOutput()
		fmt.Fprintf(os.Stderr, `
usage: garble [garble flags] %s [arguments]

This command wraps "go %s". Below is its help:

%s`[1:], command, command, out)
		return nil, errJustExit(2)
	}
	for _, flag := range flags {
		if rxGarbleFlag.MatchString(flag) {
			return nil, fmt.Errorf("garble flags must precede command, like: garble %s build ./pkg", flag)
		}
	}
	if value := os.Getenv("GOGARBLE"); value != "" && value != "*" {
		return nil, fmt.Errorf("GOGARBLE=%q is no longer supported; all packages including the runtime are obfuscated now", value)
	}

	// Here is the only place we initialize the cache.
	// The sub-processes will parse it from a shared file.
	sharedCache = &sharedCacheType{ListedPackages: newListedPackages()}
	if flagWordList != "" {
		data, err := os.ReadFile(flagWordList)
		if err != nil {
			return nil, fmt.Errorf("wordlist: %w", err)
		}
		words, count, err := parseWordList(string(data))
		if err != nil {
			return nil, err
		}
		sharedCache.Words, sharedCache.WordCount = words, count
	}

	// Note that we also need to pass build flags to 'go list', such
	// as -tags.
	allFlags := append(append([]string(nil), flags...), trailingFlags...)
	sharedCache.ForwardBuildFlags, _ = filterForwardBuildFlags(allFlags)
	if command == "test" {
		sharedCache.ForwardBuildFlags = append(sharedCache.ForwardBuildFlags, "-test")
	}

	if err := fetchGoEnv(); err != nil {
		return nil, err
	}

	if command == "test" {
		// cmd/go enables coverage for -coverprofile by itself, without -cover,
		// and then instruments the package and links runtime/coverage. The
		// listing has to request that same coverage import graph; otherwise
		// runtime/coverage is compiled without any listing entry and the build
		// fails with "TOOLEXEC_IMPORTPATH package not found in listed packages".
		// The request can also come from GOFLAGS, which cmd/go applies on its
		// own; the forwarded flags drop -coverprofile, so check both the
		// command-line flags and the effective ones including GOFLAGS.
		effective := effectiveBuildFlags(sharedCache.GoEnv.GOFLAGS, sharedCache.ForwardBuildFlags)
		if (hasCoverProfileFlag(allFlags) || hasCoverProfileFlag(effective)) && !hasCoverBuildFlag(effective) {
			sharedCache.ForwardBuildFlags = append(sharedCache.ForwardBuildFlags, "-cover")
		}
	}

	if flagLiterals {
		// cmd/go applies GOFLAGS to the build as well, so both sources of
		// -ldflags values must be unpatterned for the values to be injected.
		for value := range flagValues(effectiveBuildFlags(sharedCache.GoEnv.GOFLAGS, sharedCache.ForwardBuildFlags), "-ldflags") {
			if value = strings.TrimSpace(value); value != "" && !strings.HasPrefix(value, "-") {
				return nil, fmt.Errorf("package patterns in -ldflags are not supported with -literals; use unpatterned flags and build commands separately")
			}
		}
	}

	if !goVersionOK() {
		return nil, errJustExit(1)
	}

	execPath, err := os.Executable()
	if err != nil {
		return nil, err
	}

	// Obtaining garble's own content ID needs a `go tool buildid` process,
	// which costs tens of milliseconds. Nothing below needs it until we hash
	// the listed packages, so fetch it alongside the `go list`.
	binaryContentID := make(chan error, 1)
	go func() {
		binaryBuildID, err := buildidOf(execPath)
		if err == nil {
			sharedCache.BinaryContentID = decodeBuildIDHash(splitContentID(binaryBuildID))
		}
		binaryContentID <- err
	}()

	// Always an absolute directory; defaults to e.g. "~/.cache/garble".
	if dir := os.Getenv("GARBLE_CACHE"); dir != "" {
		sharedCache.CacheDir, err = filepath.Abs(dir)
		if err != nil {
			return nil, err
		}
	} else {
		parentDir, err := os.UserCacheDir()
		if err != nil {
			return nil, err
		}
		sharedCache.CacheDir = filepath.Join(parentDir, "garble")
	}

	sharedTempDir, err = os.MkdirTemp("", "garble-shared")
	if err != nil {
		return nil, err
	}
	os.Setenv("GARBLE_SHARED", sharedTempDir)

	// Patching and building the linker takes seconds, and the link step is the
	// last thing a build does, so doing it lazily leaves the build waiting at
	// the very end. Start it now instead, alongside the rest of the build.
	// A build which never links a binary wastes this work, but only the once,
	// as any later build reuses the cached linker in well under a millisecond.
	// We skip the `go list` behind `garble reverse` and `garble map` entirely,
	// as they never link, and they exit without waiting for this work,
	// which would leave a stray `go build` running behind them.
	if command != "list" {
		startPatchingLinker()
	}

	listArgs := args
	if len(trailingFlags) > 0 {
		listArgs = args[:len(args)-len(trailingFlags)]
	}
	if command == "run" && len(args) > 0 {
		// go run accepts either one package or a sequence of .go files.
		// Everything after the target is passed to the program itself.
		listArgs = args[:1]
		if strings.HasSuffix(args[0], ".go") {
			for len(listArgs) < len(args) && strings.HasSuffix(args[len(listArgs)], ".go") {
				listArgs = args[:len(listArgs)+1]
			}
		}
	}
	listErr := appendListedPackages(listArgs, true, false)
	// A Go tool which can't be run at all fails here as well as in the
	// background fetch above; prefer that error, as it is the root cause.
	if err := <-binaryContentID; err != nil {
		return nil, err
	}
	// A package which does not build is one package's result under `go test`,
	// which runs and reports the rest of the pattern; only a build command
	// fails as a whole. Let the go command report it in the test case.
	if listErr != nil && command != "test" {
		return nil, listErr
	}

	if sharedCache.MainLinknameTargets, sharedCache.LinknameReferrers, err = scanLinknameTargets(); err != nil {
		return nil, err
	}

	// Foreign linkname targets are naming dependencies even when Go does not
	// import them. Hash their original identities before computing ours.
	sharedCache.LinknameActionID = linknameActionID()

	// Now that we have both halves, hash each package's action ID with ours.
	for _, lpkg := range sharedCache.ListedPackages.all() {
		if lpkg.BuildID != "" {
			lpkg.GarbleActionID = addGarbleToHash(decodeBuildIDHash(splitActionID(lpkg.BuildID)))
		}
	}

	if command != "list" {
		sharedCache.RuntimePkgPathMap = buildRuntimePkgPathMap()
		sharedCache.SymbolMap = buildSymbolMap()
		// Write the maps once for the whole build; each tool process inherits
		// the paths, as a complete map cannot travel in the environment.
		if err := writeNameMapFiles(true); err != nil {
			return nil, err
		}
	}

	if err := saveSharedCache(); err != nil {
		return nil, err
	}

	if flagDebugDir != "" {
		origDir := flagDebugDir
		flagDebugDir, err = filepath.Abs(flagDebugDir)
		if err != nil {
			return nil, err
		}
		sentinel := filepath.Join(flagDebugDir, ".garble-debugdir")
		if entries, err := os.ReadDir(flagDebugDir); errors.Is(err, fs.ErrNotExist) {
		} else if err == nil && len(entries) == 0 {
			// It's OK to delete an existing directory as long as it's empty.
		} else if _, err := os.Lstat(sentinel); err == nil {
			// It's OK to delete a non-empty directory which was created by an earlier
			// invocation of `garble -debugdir`, which we know by leaving a sentinel file.
			if err := os.RemoveAll(flagDebugDir); err != nil {
				return nil, fmt.Errorf("could not empty debugdir: %v", err)
			}
		} else {
			return nil, fmt.Errorf("debugdir %q has unknown contents; empty it first", origDir)
		}

		if err := os.MkdirAll(flagDebugDir, 0o755); err != nil {
			return nil, fmt.Errorf("could not create debugdir directory: %v", err)
		}
		if err := os.WriteFile(sentinel, nil, 0o666); err != nil {
			return nil, fmt.Errorf("could not create debugdir sentinel: %v", err)
		}
	}

	goArgs := append([]string{command}, garbleBuildFlags...)

	// Pass the garble flags down to each toolexec invocation.
	// This way, all garble processes see the same flag values.
	// Note that we can end up with a single argument to `go` in the form of:
	//
	//	-toolexec='/binary dir/garble' -tiny toolexec
	//
	// We quote the absolute path to garble if it contains spaces.
	// We can add extra flags to the end of the same -toolexec argument.
	var toolexecFlag strings.Builder
	toolexecFlag.WriteString("-toolexec=")
	quotedExecPath, err := cmdgoQuotedJoin([]string{execPath})
	if err != nil {
		// Can only happen if the absolute path to the garble binary contains
		// both single and double quotes. Seems extremely unlikely.
		return nil, err
	}
	toolexecFlag.WriteString(quotedExecPath)
	appendFlags(&toolexecFlag, false)
	toolexecFlag.WriteString(" toolexec")
	goArgs = append(goArgs, toolexecFlag.String())

	if flagControlFlow {
		goArgs = append(goArgs, "-debug-actiongraph", filepath.Join(sharedTempDir, actionGraphFileName))
	}
	needsRebuild, err := debugDirNeedsRebuild()
	if err != nil {
		return nil, err
	}
	if needsRebuild {
		goArgs = append(goArgs, "-a")
	}
	if command == "test" {
		// vet is generally not useful on obfuscated code; keep it
		// disabled by default.
		goArgs = append(goArgs, "-vet=off")
	}
	goArgs = append(goArgs, flags...)
	goArgs = append(goArgs, args...)
	goArgs = append(goArgs, testArgs...)

	goCmd, err := patcher.PatchGo(sharedCache.GoEnv.GOROOT, sharedCache.GoEnv.GOVERSION, sharedCache.CacheDir, sharedTempDir)
	if err != nil {
		return nil, fmt.Errorf("cannot get modified Go driver: %w", err)
	}
	cmd := exec.Command(goCmd, goArgs...)
	// The cached driver is outside GOROOT; keep the selected toolchain root.
	cmd.Env = append(os.Environ(), "GOROOT="+sharedCache.GoEnv.GOROOT)
	return cmd, nil
}

// splitTestArgs separates the explicit pass-through arguments, keeping the
// separator so cmd/go can pass the rest to the test binary verbatim.
func splitTestArgs(args []string) (goArgs, testArgs []string) {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-args", "--args", "--":
			return args[:i:i], args[i:]
		}
		name := args[i]
		if strings.HasPrefix(name, "--") {
			name = name[1:]
		}
		if strings.Contains(name, "=") || booleanFlags[name] {
			continue
		}
		// A known flag can take a value that looks like a separator.
		if _, ok := forwardBuildFlags[name]; ok {
			i++
			continue
		}
		switch name {
		case "-exec", "-o", "-vet", "-debug-actiongraph", "-debug-runtime-trace", "-debug-trace":
			i++
			continue
		}
		testName, isFlag := strings.CutPrefix(name, "-")
		if !isFlag {
			continue
		}
		testName = strings.TrimPrefix(testName, "test.")
		switch testName {
		case "bench", "benchtime", "blockprofile", "blockprofilerate", "count", "coverprofile",
			"cpu", "cpuprofile", "fuzz", "fuzzminimizetime", "fuzztime", "list", "memprofile",
			"memprofilerate", "mutexprofile", "mutexprofilefraction", "outputdir", "parallel",
			"run", "shuffle", "skip", "timeout", "trace":
			i++
		}
	}
	return args, nil
}

type seedFlag struct {
	random bool
	bytes  []byte
}

func (f seedFlag) present() bool { return len(f.bytes) > 0 }

func (f seedFlag) String() string {
	return base64.RawStdEncoding.EncodeToString(f.bytes)
}

func (f *seedFlag) Set(s string) error {
	if s == "random" {
		f.random = true // to show the random seed we chose

		f.bytes = make([]byte, 8) // random 64 bit seed
		if _, err := cryptorand.Read(f.bytes); err != nil {
			return fmt.Errorf("error generating random seed: %v", err)
		}
	} else {
		// We expect unpadded base64, but to be nice, accept padded
		// strings too.
		s = strings.TrimRight(s, "=")
		seed, err := base64.RawStdEncoding.DecodeString(s)
		if err != nil {
			return fmt.Errorf("error decoding seed: %v", err)
		}

		if len(seed) < 8 {
			return fmt.Errorf("-seed needs at least 8 bytes, have %d", len(seed))
		}
		if len(seed) > 8 {
			fmt.Fprintf(os.Stderr, "warning: -seed only uses the first 8 bytes, ignoring %d extra bytes\n", len(seed)-8)
		}
		f.bytes = seed
	}
	return nil
}

func goVersionOK() bool {
	const (
		minGoVersion  = "go1.27.0" // the minimum Go version we support; could be a bugfix release if needed
		unsupportedGo = "go1.28"   // the first major version we don't support
	)

	toolchainVersion := sharedCache.GoEnv.GOVERSION
	if toolchainVersion == "" {
		// Go 1.15.x and older did not have GOVERSION yet; they are too old anyway.
		fmt.Fprintf(os.Stderr, "Go version is too old; please upgrade to %s or newer\n", minGoVersion)
		return false
	}

	if !version.IsValid(toolchainVersion) {
		fmt.Fprintf(os.Stderr, "Go version %q appears to be invalid or too old; use %s or newer\n", toolchainVersion, minGoVersion)
		return false
	}
	if version.Compare(toolchainVersion, minGoVersion) < 0 {
		fmt.Fprintf(os.Stderr, "Go version %q is too old; please upgrade to %s or newer\n", toolchainVersion, minGoVersion)
		return false
	}
	if version.Compare(toolchainVersion, unsupportedGo) >= 0 {
		fmt.Fprintf(os.Stderr, "Go version %q is too new; Go linker patches aren't available for %s or later yet\n", toolchainVersion, unsupportedGo)
		return false
	}

	// Ensure that the version of Go that built the garble binary is equal or
	// newer than cache.GoVersionSemver.
	builtVersion := cmp.Or(os.Getenv("GARBLE_TEST_GOVERSION"), runtime.Version())
	if !version.IsValid(builtVersion) {
		// If garble built itself, we don't know what Go version was used.
		// Fall back to not performing the check against the toolchain version.
		return true
	}
	if version.Compare(builtVersion, toolchainVersion) < 0 {
		fmt.Fprintf(os.Stderr, `
garble was built with %q and can't be used with the newer %q; rebuild it with a command like:
    go install mvdan.cc/garble@latest
`[1:], builtVersion, toolchainVersion)
		return false
	}

	return true
}

func usage() {
	fmt.Fprint(os.Stderr, `
Garble obfuscates Go code by wrapping the Go toolchain.

	garble [garble flags] command [go flags] [go arguments]

For example, to build an obfuscated program:

	garble build ./cmd/foo

Similarly, to combine garble flags and Go build flags:

	garble -literals build -tags=purego ./cmd/foo

The following commands are supported:

	build          replace "go build"
	install        replace "go install"
	test           replace "go test"
	run            replace "go run"
	export         export obfuscated library source for use with Go
	reverse        de-obfuscate output such as stack traces
	map            describe how names are obfuscated, as JSON
	bug            start a bug report
	version        print the version and build settings of the garble binary

To learn more about a command, run "garble help <command>".

garble accepts the following flags before a command:

`[1:])
	flagSet.PrintDefaults()
	fmt.Fprint(os.Stderr, `

For more information, see https://github.com/burrowers/garble.

We use the #garble channel on the zeitgeist Discord to chat:
	https://discord.gg/pKxTR6gCYX
`[1:])
}

func filterForwardBuildFlags(flags []string) (filtered []string, firstUnknown string) {
	for i := 0; i < len(flags); i++ {
		arg := flags[i]
		if strings.HasPrefix(arg, "--") {
			arg = arg[1:] // "--name" to "-name"; keep the short form
		}

		name, _, _ := strings.Cut(arg, "=") // "-name=value" to "-name"

		buildFlag := forwardBuildFlags[name]
		if buildFlag {
			filtered = append(filtered, arg)
		} else {
			firstUnknown = name
		}
		if booleanFlags[arg] || strings.Contains(arg, "=") {
			// Either "-bool" or "-name=value".
			continue
		}
		// Go test accepts unknown test-binary flags, whose arity we cannot
		// know. A following flag-shaped token is parsed independently by Go,
		// including when the unknown flag is boolean.
		if !buildFlag && i+1 < len(flags) && strings.HasPrefix(flags[i+1], "-") {
			continue
		}
		// "-name value", so the next arg is part of this flag.
		if i++; buildFlag && i < len(flags) {
			filtered = append(filtered, flags[i])
		}
	}
	return filtered, firstUnknown
}

// coverFlagName returns the name of the flag token arg, without leading dashes
// or an attached value. An argument which is not flag-shaped is a package
// argument or another flag's value, such as the build tag in "-tags covermode",
// and names no flag at all.
func coverFlagName(arg string) string {
	if !strings.HasPrefix(arg, "-") {
		return ""
	}
	name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
	return name
}

// hasCoverProfileFlag reports whether args ask the test binary to write a
// coverage profile. cmd/go enables coverage for that request on its own, so it
// changes the imports of the build even when no coverage build flag is passed.
func hasCoverProfileFlag(args []string) bool {
	for _, arg := range args {
		switch coverFlagName(arg) {
		case "coverprofile", "test.coverprofile":
			return true
		}
	}
	return false
}

// hasCoverBuildFlag reports whether one of the forwarded build flags already
// enables coverage, in which case the listing needs no extra -cover. Only flag
// tokens count: a value of another flag can carry the same spelling.
func hasCoverBuildFlag(flags []string) bool {
	for _, arg := range flags {
		switch coverFlagName(arg) {
		case "cover", "covermode", "coverpkg":
			return true
		}
	}
	return false
}

// rejectUnknownBuildFlags errors on the first non-build flag in flags, if any.
// Inspect-only commands like reverse and map don't run a real Go command, so
// without this check they would silently ignore such flags.
func rejectUnknownBuildFlags(flags []string) error {
	if _, firstUnknown := filterForwardBuildFlags(flags); firstUnknown != "" {
		// A bit of a hack to get a normal flag.Parse error.
		return flag.NewFlagSet("", flag.ContinueOnError).Parse([]string{firstUnknown})
	}
	return nil
}

// splitFlagsFromFiles splits args into a list of flag and file arguments. Since
// we can't rely on "--" being present, and we don't parse all flags upfront, we
// rely on finding the first argument that doesn't begin with "-" and that has
// the extension we expect for the list of paths.
//
// This function only makes sense for lower-level tool commands, such as
// "compile" or "link", since their arguments are predictable.
//
// We iterate from the end rather than from the start, to better protect
// ourselves from flag arguments that may look like paths, such as:
//
//	compile [flags...] -p pkg/path.go [more flags...] file1.go file2.go
//
// For now, since those confusing flags are always followed by more flags,
// iterating in reverse order works around them entirely. Source overlays can
// have arbitrary backing-file names; cmd/go identifies them in -trimpath.
// Return its per-file rewrites too. In particular, cmd/go runs the assembler
// from the package directory, where a relative -overlay path may not resolve.
func splitFlagsFromFiles(all []string, ext string) (flags, paths []string, listed map[string]string) {
	// cmd/go supplies the first -trimpath, before any user tool flags.
	var trimpath string
	for value := range flagValues(all, "-trimpath") {
		trimpath = value
		break
	}
	for rewrite := range strings.SplitSeq(trimpath, ";") {
		from, to, ok := strings.Cut(rewrite, "=>")
		if ok && strings.HasSuffix(to, ext) {
			if listed == nil {
				listed = make(map[string]string)
			}
			listed[filepath.Clean(from)] = filepath.Base(to)
		}
	}
	for i := len(all) - 1; i >= 0; i-- {
		arg := all[i]
		isFile := strings.HasSuffix(arg, ext)
		if !isFile && len(listed) > 0 {
			abs, err := filepath.Abs(arg)
			isFile = err == nil && listed[abs] != ""
		}
		if strings.HasPrefix(arg, "-") || !isFile {
			cutoff := i + 1 // arg is a flag, not a path
			return all[:cutoff:cutoff], all[cutoff:], listed
		}
	}
	return nil, all, listed
}

// listedBasename keeps the source name used by go list, even when cmd/go
// passes a differently named overlay backing file to the tool.
func listedBasename(listed map[string]string, path string) string {
	if len(listed) > 0 {
		if abs, err := filepath.Abs(path); err == nil && listed[abs] != "" {
			return listed[abs]
		}
	}
	return filepath.Base(path)
}

// flagValue retrieves the value of a flag such as "-foo", from strings in the
// list of arguments like "-foo=bar" or "-foo" "bar". If the flag is repeated,
// the last value is returned.
func flagValue(flags []string, name string) string {
	lastVal := ""
	for val := range flagValues(flags, name) {
		lastVal = val
	}
	return lastVal
}

// effectiveBuildFlags returns the build flags which cmd/go applies to this
// command: the ones from GOFLAGS first, then the forwarded command-line flags.
// A repeated flag such as -ldflags takes its last value, so the command line
// still overrides GOFLAGS as it does for cmd/go.
//
// GOFLAGS is deliberately not added to ForwardBuildFlags, since cmd/go applies
// those flags on its own and would otherwise receive them twice.
func effectiveBuildFlags(goflags string, forward []string) []string {
	fromEnv, err := cmdgoQuotedSplit(goflags)
	if err != nil || len(fromEnv) == 0 {
		// Without GOFLAGS there is nothing to prepend. A malformed value is
		// reported by cmd/go itself.
		return forward
	}
	for i, arg := range fromEnv {
		if strings.HasPrefix(arg, "--") {
			fromEnv[i] = arg[1:] // cmd/go accepts "--name" as well as "-name"
		}
	}
	return append(fromEnv, forward...)
}

// flagValues retrieves all the values for a flag such as "-foo", like
// flagValue. The difference is that it allows handling complex flags, such as
// those whose values compose a list.
func flagValues(flags []string, name string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for i, arg := range flags {
			val, ok := strings.CutPrefix(arg, name+"=") // -name=value
			if arg == name && i+1 < len(flags) {        // -name value
				val, ok = flags[i+1], true
			}
			if ok && !yield(val) {
				return
			}
		}
	}
}

func flagSetValue(flags []string, name, value string) []string {
	for i, arg := range flags {
		if strings.HasPrefix(arg, name+"=") {
			// -name=value
			flags[i] = name + "=" + value
			return flags
		}
		if arg == name { // -name ...
			if i+1 < len(flags) {
				// -name value
				flags[i+1] = value
				return flags
			}
			return flags
		}
	}
	return append(flags, name+"="+value)
}

func fetchGoEnv() error {
	out, err := exec.Command("go", "env", "-json",
		// Keep in sync with [sharedCacheType.GoEnv].
		"GOOS", "GOARCH", "GOMOD", "GOVERSION", "GOROOT", "GOFLAGS",
	).Output()
	if err != nil {
		// TODO: cover this in the tests.
		fmt.Fprintf(os.Stderr, `Can't find the Go toolchain: %v

This is likely due to Go not being installed/setup correctly.

To install Go, see: https://go.dev/doc/install
`, err)
		return errJustExit(1)
	}
	if err := json.Unmarshal(out, &sharedCache.GoEnv); err != nil {
		return fmt.Errorf(`cannot unmarshal from "go env -json": %w`, err)
	}
	var envFlags struct{ GOFLAGS string }
	if err := json.Unmarshal(out, &envFlags); err != nil {
		return fmt.Errorf(`cannot unmarshal GOFLAGS: %w`, err)
	}
	flags, err := cmdgoQuotedSplit(envFlags.GOFLAGS)
	if err != nil {
		return fmt.Errorf("cannot parse GOFLAGS: %w", err)
	}
	// Persist effective safety flags for workers, with command-line flags last.
	var safetyFlags []string
	for _, flag := range flags {
		flag = "-" + strings.TrimLeft(flag, "-")
		if strings.HasPrefix(flag, "-buildmode=") || flag == "-linkshared" || strings.HasPrefix(flag, "-linkshared=") {
			safetyFlags = append(safetyFlags, flag)
		}
	}
	sharedCache.ForwardBuildFlags = append(safetyFlags, sharedCache.ForwardBuildFlags...)
	// TODO: remove once https://github.com/golang/go/issues/75953 is fixed,
	// such that `go env GOVERSION` can always be parsed by go/version.
	sharedCache.GoEnv.GOVERSION, _, _ = strings.Cut(sharedCache.GoEnv.GOVERSION, " ")

	// Some Go version managers switch between Go versions via a GOROOT which symlinks
	// to one of the available versions. Given that later we build a patched linker
	// from GOROOT/src via `go build -overlay`, we need to resolve any symlinks.
	// Note that this edge case has no tests as it's relatively rare.
	//
	// EvalSymlinks can fail on Windows for some valid paths, such as those on
	// Namespace cache volumes, so keep GOROOT as-is when that happens.
	goroot := sharedCache.GoEnv.GOROOT
	if resolved, err := filepath.EvalSymlinks(goroot); err != nil {
		log.Printf("cannot resolve symlinks in GOROOT %q: %v", goroot, err)
	} else {
		sharedCache.GoEnv.GOROOT = resolved
	}

	sharedCache.GoCmd = filepath.Join(sharedCache.GoEnv.GOROOT, "bin", "go")
	return nil
}

// uniqueLineWriter sits underneath log.SetOutput to deduplicate log lines.
// We log bits of useful information for debugging,
// and logging the same detail twice is not going to help the user.
// Duplicates are relatively normal, given that names tend to repeat.
type uniqueLineWriter struct {
	out  io.Writer
	seen map[string]bool
}

func (w *uniqueLineWriter) Write(p []byte) (n int, err error) {
	if !flagDebug {
		panic("unexpected use of uniqueLineWriter with -debug unset")
	}
	if bytes.Count(p, []byte("\n")) != 1 {
		return 0, fmt.Errorf("log write wasn't just one line: %q", p)
	}
	if w.seen[string(p)] {
		return len(p), nil
	}
	if w.seen == nil {
		w.seen = make(map[string]bool)
	}
	w.seen[string(p)] = true
	return w.out.Write(p)
}

// debugSince is like time.Since but resulting in shorter output.
// A build process takes at least hundreds of milliseconds,
// so extra decimal points in the order of microseconds aren't meaningful.
func debugSince(start time.Time) time.Duration {
	return time.Since(start).Truncate(10 * time.Microsecond)
}

func hasHelpFlag(flags []string) bool {
	for _, f := range flags {
		switch f {
		case "-h", "-help", "--help":
			return true
		}
	}
	return false
}

// writeGarbleVersion writes garble's version information to w, in the same
// format printed by the `version` subcommand.
func writeGarbleVersion(w io.Writer) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		// The build binary was stripped of build info?
		// Could be the case if garble built itself.
		fmt.Fprintln(w, "unknown")
		return
	}
	mod := &info.Main
	if mod.Replace != nil {
		mod = mod.Replace
	}

	fmt.Fprintf(w, "%s %s\n\n", mod.Path, mod.Version)
	fmt.Fprintf(w, "Build settings:\n")
	for _, setting := range info.Settings {
		if setting.Value == "" {
			continue // do empty build settings even matter?
		}
		// The padding helps keep readability by aligning:
		//
		//   veryverylong.key value
		//          short.key some-other-value
		//
		// Empirically, 16 is enough; the longest key seen is "vcs.revision".
		fmt.Fprintf(w, "%16s %s\n", setting.Key, setting.Value)
	}
}
