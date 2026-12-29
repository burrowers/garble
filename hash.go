// Copyright (c) 2019, The Garble Authors.
// See LICENSE for licensing information.

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"go/token"
	"go/types"
	"io"
	mathrand "math/rand"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	"mvdan.cc/garble/internal/literals"
)

const buildIDSeparator = "/"

// splitActionID returns the action ID half of a build ID, the first hash.
func splitActionID(buildID string) string {
	return buildID[:strings.Index(buildID, buildIDSeparator)]
}

// splitContentID returns the content ID half of a build ID, the last hash.
func splitContentID(buildID string) string {
	return buildID[strings.LastIndex(buildID, buildIDSeparator)+1:]
}

// buildIDHashLength is the number of bytes each build ID hash takes,
// such as an action ID or a content ID.
const buildIDHashLength = 15

// decodeBuildIDHash decodes a build ID hash in base64, just like cmd/go does.
func decodeBuildIDHash(str string) []byte {
	h, err := base64.RawURLEncoding.DecodeString(str)
	if err != nil {
		panic(fmt.Sprintf("invalid hash %q: %v", str, err))
	}
	if len(h) != buildIDHashLength {
		panic(fmt.Sprintf("decodeBuildIDHash expects to result in a hash of length %d, got %d", buildIDHashLength, len(h)))
	}
	return h
}

// encodeBuildIDHash encodes a build ID hash in base64, just like cmd/go does.
func encodeBuildIDHash(h [sha256.Size]byte) string {
	return base64.RawURLEncoding.EncodeToString(h[:buildIDHashLength])
}

func alterToolVersion(tool string, args []string) error {
	cmd := exec.Command(args[0], args[1:]...)
	out, err := cmd.Output()
	if err != nil {
		if err, _ := err.(*exec.ExitError); err != nil {
			return fmt.Errorf("%v: %s", err, err.Stderr)
		}
		return err
	}
	line := string(bytes.TrimSpace(out)) // no trailing newline
	f := strings.Fields(line)
	if len(f) < 3 || f[0] != tool || f[1] != "version" || f[2] == "devel" && !strings.HasPrefix(f[len(f)-1], "buildID=") {
		return fmt.Errorf("%s -V=full: unexpected output:\n\t%s", args[0], line)
	}
	var toolID []byte
	if f[2] == "devel" {
		// On the development branch, use the content ID part of the build ID.
		toolID = decodeBuildIDHash(splitContentID(f[len(f)-1]))
	} else {
		// For a release, the output is like: "compile version go1.9.1 X:framepointer".
		// Use the whole line, as we can assume it's unique.
		toolID = []byte(line)
	}

	contentID := addGarbleToHash(toolID)
	// The part of the build ID that matters is the last, since it's the
	// "content ID" which is used to work out whether there is a need to redo
	// the action (build) or not. Since cmd/go parses the last word in the
	// output as "buildID=...", we simply add "+garble buildID=_/_/_/${hash}".
	// The slashes let us imitate a full binary build ID, but we assume that
	// the other hashes such as the action ID are not necessary, since the
	// only reader here is cmd/go and it only consumes the content ID.
	fmt.Printf("%s +garble buildID=_/_/_/%s\n", line, encodeBuildIDHash(contentID))
	return nil
}

var (
	hasher    = sha256.New()
	sumBuffer [sha256.Size]byte
)

// addGarbleToHash takes some arbitrary input bytes,
// typically a hash such as an action ID or a content ID,
// and returns a new hash which also contains garble's own deterministic inputs.
//
// This includes garble's own version, obtained via its own binary's content ID,
// as well as any other options which affect a build, such as -tiny.
func addGarbleToHash(inputHash []byte) [sha256.Size]byte {
	// Join the two content IDs together into a single base64-encoded sha256
	// sum. This includes the original tool's content ID, and garble's own
	// content ID.
	hasher.Reset()
	hasher.Write(inputHash)
	if len(sharedCache.BinaryContentID) == 0 {
		panic("missing binary content ID")
	}
	hasher.Write(sharedCache.BinaryContentID)
	io.WriteString(hasher, " linkname-actions=")
	hasher.Write(sharedCache.LinknameActionID[:])

	// Include options which affect the build output in the hash.
	appendFlags(hasher, true)
	if flagLiterals {
		// -X now changes compiled initializers, not just the final link.
		fmt.Fprintf(hasher, " ldflags=%q", flagValue(effectiveBuildFlags(sharedCache.GoEnv.GOFLAGS, sharedCache.ForwardBuildFlags), "-ldflags"))
	}
	// Libraries and plugins must not reuse objects with weak literal init calls.
	if flagLiterals && sharedCache.strongLiteralInit() {
		io.WriteString(hasher, " literal-inits=strong")
	}
	if len(sharedCache.Words) > 0 {
		fmt.Fprintf(hasher, " wordlist=%d:%s", sharedCache.WordCount, strings.Join(sharedCache.Words, ","))
	}
	// addGarbleToHash returns the sum buffer, so we need a new copy.
	// Otherwise the next use of the global sumBuffer would conflict.
	var sumBuffer [sha256.Size]byte
	hasher.Sum(sumBuffer[:0])
	return sumBuffer
}

// garbleFlagArgs returns the garble flags in the form forwarded to tool
// processes in both the build hash and the -toolexec command line.
func garbleFlagArgs(forBuildHash bool) []string {
	var args []string
	if flagLiterals {
		args = append(args, "-literals")
	}
	if flagTiny {
		args = append(args, "-tiny")
	}
	if flagDebug && !forBuildHash {
		// -debug doesn't affect the build result at all,
		// so don't give it separate entries in the build cache.
		// If the user really wants to see debug info for already built deps,
		// they can use "go clean cache" or the "-a" build flag to rebuild.
		args = append(args, "-debug")
	}
	if flagDebugDir != "" && !forBuildHash {
		// -debugdir is a bit special.
		//
		// When passing down flags via -toolexec, keep the actual flag value.
		//
		// For build hashes, skip the flag entirely, as it doesn't affect
		// obfuscation output.
		args = append(args, "-debugdir="+flagDebugDir)
	}
	if flagSeed.present() {
		args = append(args, "-seed="+flagSeed.String())
	}
	if flagControlFlow && forBuildHash {
		args = append(args, "-ctrlflow")
	}
	return args
}

// appendFlags writes garble's own flags to w in string form.
// Errors are ignored, as w is always a buffer or hasher.
// If forBuildHash is set, only the flags affecting a build are written.
func appendFlags(w io.Writer, forBuildHash bool) {
	for _, arg := range garbleFlagArgs(forBuildHash) {
		io.WriteString(w, " ")
		io.WriteString(w, arg)
	}
	if literals.TestObfuscator != "" && forBuildHash {
		io.WriteString(w, literals.TestObfuscator)
	}
}

func buildidOf(path string) (string, error) {
	cmd := exec.Command("go", "tool", "buildid", path)
	// "go tool" may build cmd/buildid on demand for the host. Do not let
	// the target's cgo compiler, experiments, or flags affect that build.
	cmd.Env = append(cmd.Environ(), "GOOS=", "GOARCH=", "GOEXPERIMENT=", "GOFLAGS=", "CGO_ENABLED=", "CC=", "CXX=")
	out, err := cmd.Output()
	if err != nil {
		if err, _ := err.(*exec.ExitError); err != nil {
			return "", fmt.Errorf("%v: %s", err, err.Stderr)
		}
		return "", err
	}
	return string(out), nil
}

var (
	// Hashed names are base64-encoded.
	// Go names can only be letters, numbers, and underscores.
	// This means we can use base64's URL encoding, minus '-',
	// which is later replaced with a duplicate 'a'.
	// Such a lossy encoding is fine, since we never decode hashes.
	// We don't need padding either, as we take a short prefix anyway.
	nameBase64 = base64.URLEncoding.WithPadding(base64.NoPadding)

	b64NameBuffer [12]byte // nameBase64.EncodedLen(neededSumBytes) = 12
)

// These funcs mimic the unicode package API, but byte-based since we know
// base64 is all ASCII.

func isDigit(b byte) bool { return '0' <= b && b <= '9' }
func isLower(b byte) bool { return 'a' <= b && b <= 'z' }
func isUpper(b byte) bool { return 'A' <= b && b <= 'Z' }
func toLower(b byte) byte { return b + ('a' - 'A') }
func toUpper(b byte) byte { return b - ('a' - 'A') }

func runtimeHashWithCustomSalt(salt []byte) uint32 {
	hasher.Reset()
	if !flagSeed.present() {
		runtimePkg, _ := sharedCache.ListedPackages.get("runtime")
		hasher.Write(runtimePkg.GarbleActionID[:])
	} else {
		hasher.Write(flagSeed.bytes)
	}
	hasher.Write(salt)
	sum := hasher.Sum(sumBuffer[:0])
	return binary.LittleEndian.Uint32(sum)
}

// magicValue returns random magic value based
// on user specified seed or the runtime package's GarbleActionID.
func magicValue() uint32 {
	return runtimeHashWithCustomSalt([]byte("magic"))
}

// entryOffKey returns random entry offset key
// on user specified seed or the runtime package's GarbleActionID.
func entryOffKey() uint32 {
	return runtimeHashWithCustomSalt([]byte("entryOffKey"))
}

// hashWithBuildSalt gives a name the same spelling across packages, even
// when the packages can be built and cached independently.
func hashWithBuildSalt(domain, name string) string {
	salt := []byte(domain)
	if !flagSeed.present() {
		withGarble := addGarbleToHash(salt)
		salt = withGarble[:]
	}
	return hashWithCustomSalt(salt, name)
}

func hashWithPackage(pkg *listedPackage, name string) string {
	return hashWithListingIdentity(pkg.namingPackage(), name)
}

// hashWithListingIdentity hashes name with the identity of one listing entry,
// ignoring that a test variant shares its identity with its plain package. It
// is only for values which must stay unique per listing, such as the temporary
// source directory of a compile.
func hashWithListingIdentity(pkg *listedPackage, name string) string {
	// If the user provided us with an obfuscation seed,
	// we use that with the package import path directly..
	// Otherwise, we use GarbleActionID as a fallback salt.
	if !flagSeed.present() {
		return hashWithCustomSalt(pkg.GarbleActionID[:], name)
	}
	// Use a separator at the end of ImportPath as a salt,
	// to ensure that "pkgfoo.bar" and "pkg.foobar" don't both hash
	// as the same string "pkgfoobar".
	return hashWithCustomSalt([]byte(pkg.ImportPath+"|"), name)
}

// hashWithStruct is separate from hashWithPackage since Go
// allows converting between struct types across packages.
// Hashing struct field names differently between packages would break that.
//
// [obfuscatedFieldName] uses this hash for ordinary named fields. Embedded
// fields and fields that hide promoted methods follow their declarations.
//
// We salt field names with the struct layout so the same name can be
// obfuscated differently in structs with different fields.
func hashWithStruct(strct *types.Struct, field *types.Var) string {
	if isReflectHeaderDataField(strct, field) {
		// cmd/compile treats a store into this field as an escape to the heap
		// because package unsafe documents it, and it recognizes the field by
		// the name Data. The patched compiler recovers the two header type
		// names through the symbol map, but a hashed field name has no symbol
		// map entry to recover it, so this one name stays as written.
		return field.Name()
	}
	if isCPUFeatureGuardField(strct, field) {
		// cmd/compile's cpufeatures pass recognizes a guard on internal/cpu.X86
		// and switches on the loaded field's name to derive the CPU features of
		// the guarded block. The symbol check is translated through the symbol
		// map, while a hashed field name has no entry to recover it.
		return field.Name()
	}
	salt := strconv.AppendUint(nil, uint64(structFieldSalt(strct)), 32)

	// If the user provided us with an obfuscation seed,
	// we use the struct field layout as the entire salt.
	// Otherwise, we add garble's own inputs to the salt as a fallback.
	if !flagSeed.present() {
		withGarbleHash := addGarbleToHash(salt)
		salt = withGarbleHash[:]
	}
	return hashWithCustomSalt(salt, field.Name())
}

// structFieldSalt preserves the struct case of Garble's former type hasher.
// Field types are omitted so a generic struct and its instantiations agree.
// Tags are omitted so that conversions between differently tagged structs
// keep working. Each name is weighted by its position.
// Derived from golang.org/x/tools/go/types/typeutil.
func structFieldSalt(strct *types.Struct) uint32 {
	hash := uint32(9059)
	for i := range strct.NumFields() {
		field := strct.Field(i)
		if field.Embedded() {
			hash += 8861
		}
		var nameHash uint32
		name := field.Name()
		for j := 0; j < len(name); j++ {
			nameHash ^= uint32(name[j])
			nameHash *= 16777619
		}
		hash += (1 + uint32(i)) * nameHash
	}
	return hash
}

// isCPUFeatureGuardField reports whether field is one of the internal/cpu.X86
// feature flags the compiler's cpufeatures pass switches on. The shape decides
// this like it does for reflect header fields: a struct holding a
// CacheLinePad and the bool HasAVX field is the X86 feature struct, so
// equal-shaped structs keep naming their fields consistently for conversions.
func isCPUFeatureGuardField(strct *types.Struct, field *types.Var) bool {
	boolType := types.Typ[types.Bool]
	if !types.Identical(field.Type(), boolType) {
		return false
	}
	switch field.Name() {
	case "HasAVX", "HasAVXVNNI", "HasAVX2",
		"HasAVX512", "HasAVX512F", "HasAVX512CD", "HasAVX512BW", "HasAVX512DQ",
		"HasAVX512VL", "HasAVX512VPCLMULQDQ", "HasAVX512GFNI", "HasAVX512VNNI",
		"HasAVX512VBMI", "HasAVX512VBMI2", "HasAVX512BITALG",
		"HasAVX512VPOPCNTDQ",
		"HasBMI1", "HasBMI2",
		"HasAES", "HasADX", "HasERMS", "HasFSRM", "HasFMA", "HasGFNI",
		"HasOSXSAVE", "HasPCLMULQDQ", "HasPOPCNT", "HasRDTSCP", "HasSHA",
		"HasSSE3", "HasSSSE3", "HasSSE41", "HasSSE42":
	default:
		return false
	}
	hasPad, hasAVX := false, false
	for f := range strct.Fields() {
		if f.Name() == "HasAVX" && types.Identical(f.Type(), boolType) {
			hasAVX = true
		}
		if tn := namedType(f.Type()); tn != nil && tn.Pkg() != nil &&
			tn.Pkg().Path() == "internal/cpu" && tn.Name() == "CacheLinePad" {
			hasPad = true
		}
	}
	return hasPad && hasAVX
}

// isReflectHeaderDataField reports whether field is the Data field of a struct
// laid out like reflect.SliceHeader or reflect.StringHeader, which are
// {Data uintptr; Len, Cap int} and {Data uintptr; Len int}.
//
// The shape decides this rather than the declaration: fields are hashed with
// the identity of their struct precisely so that equal-shaped structs in
// different packages keep converting to one another, and exempting only the
// two reflect declarations would give the same field two different names in
// two convertible types.
func isReflectHeaderDataField(strct *types.Struct, field *types.Var) bool {
	uintptrType := types.Typ[types.Uintptr]
	if field.Name() != "Data" || !types.Identical(field.Type(), uintptrType) {
		return false
	}
	fields := slices.Collect(strct.Fields())
	if len(fields) != 2 && len(fields) != 3 {
		return false
	}
	intType := types.Typ[types.Int]
	if fields[1].Name() != "Len" || !types.Identical(fields[1].Type(), intType) {
		return false
	}
	if len(fields) == 3 &&
		(fields[2].Name() != "Cap" || !types.Identical(fields[2].Type(), intType)) {
		return false
	}
	return true
}

// minHashLength and maxHashLength define the range for the number of base64
// characters to use for the final hashed name.
//
// minHashLength needs to be long enough to realistically avoid hash collisions,
// but maxHashLength should be short enough to not bloat binary sizes.
// The namespace for collisions is generally a single package, since
// that's where most hashed names are namespaced to.
//
// Using a "hash collision" formula, and taking a generous estimate of a
// package having 10k names, we get the following probabilities.
// Most packages will have far fewer names, but some packages are huge,
// especially generated ones.
//
// We also have slightly fewer bits in practice, since the base64
// charset has 'z' twice, and the first base64 char is coerced into a
// valid Go identifier. So we must be conservative.
// Remember that base64 stores 6 bits per encoded byte.
// The probability numbers are approximated.
//
//	length (base64) | length (bits) | collision probability
//	-------------------------------------------------------
//	       4               24                   ~95%
//	       5               30                    ~4%
//	       6               36                 ~0.07%
//	       7               42                ~0.001%
//	       8               48              ~0.00001%
//
// We want collisions to be practically impossible, so the hashed names end up
// with lengths evenly distributed between 6 and 12. Naively, this results in an
// average length of 9, which has a chance well below 1 in a million even when a
// package has thousands of obfuscated names.
//
// These numbers are also chosen to keep obfuscated binary sizes reasonable.
// For example, increasing the average length of 9 by 1 results in roughly a 1%
// increase in binary sizes.
const (
	minHashLength = 6
	maxHashLength = 12

	// At most we'll need maxHashLength base64 characters,
	// so 9 checksum bytes are enough for that purpose,
	// which is nameBase64.DecodedLen(12) being rounded up.
	neededSumBytes = 9
)

// randomName generates a random name derived from the given baseName, using the provided random source.
func randomName(rand *mathrand.Rand, baseName string) string {
	salt := make([]byte, buildIDHashLength)
	if _, err := rand.Read(salt); err != nil {
		panic(err)
	}
	return hashWithCustomSalt(salt, baseName)
}

// hashWithCustomSalt returns a hashed version of name,
// including the provided salt as well as opts.Seed into the hash input.
//
// The result is always four bytes long. If the input was a valid identifier,
// the output remains equally exported or unexported. Note that this process is
// reproducible, but not reversible.
func hashWithCustomSalt(salt []byte, name string) string {
	if len(salt) == 0 {
		panic("hashWithCustomSalt: empty salt")
	}
	if name == "" {
		panic("hashWithCustomSalt: empty name")
	}

	hasher.Reset()
	hasher.Write(salt)
	hasher.Write(flagSeed.bytes)
	io.WriteString(hasher, name)
	sum := hasher.Sum(sumBuffer[:0])

	if sharedCache != nil && len(sharedCache.Words) > 0 {
		return wordListName(sum, name)
	}

	// The byte after neededSumBytes is never used as part of the name,
	// but it is still deterministic and hard to predict,
	// so it provides us with useful randomness between 0 and 255.
	// We want the number to be between 0 and hashLenthRange-1 as well,
	// so we use a remainder operation.
	hashLengthRandomness := sum[neededSumBytes] % ((maxHashLength - minHashLength) + 1)
	hashLength := minHashLength + hashLengthRandomness

	nameBase64.Encode(b64NameBuffer[:], sum[:neededSumBytes])
	b64Name := b64NameBuffer[:hashLength]

	// Even if we are hashing a package path, which is not an identifier,
	// we still want the result to be a valid identifier,
	// since we'll use it as the package name too.
	if isDigit(b64Name[0]) {
		// Turn "3foo" into "Dfoo".
		// Similar to toLower, since uppercase letters go after digits
		// in the ASCII table.
		b64Name[0] += 'A' - '0'
	}
	for i, b := range b64Name {
		if b == '-' { // URL encoding uses dashes, which aren't valid
			b64Name[i] = 'a'
		}
	}
	// Valid identifiers should stay exported or unexported.
	if token.IsIdentifier(name) {
		if token.IsExported(name) {
			if b64Name[0] == '_' {
				// Turn "_foo" into "Zfoo".
				b64Name[0] = 'Z'
			} else if isLower(b64Name[0]) {
				// Turn "afoo" into "Afoo".
				b64Name[0] = toUpper(b64Name[0])
			}
		} else if isUpper(b64Name[0]) {
			// Turn "Afoo" into "afoo".
			b64Name[0] = toLower(b64Name[0])
		}
	}
	return string(b64Name)
}
