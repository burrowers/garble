package main

import (
	"crypto/sha256"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/rogpeppe/go-internal/cache"
)

const (
	debugDirSourceSubdir  = "source"
	debugDirGarbledSubdir = "garbled"

	debugCacheKindCompile = "compile"
	debugCacheKindAsm     = "asm"
)

// A nil archive means the build is running without -debugdir.
func newDebugArtifacts() *cachedDebugArtifacts {
	if flagDebugDir == "" {
		return nil
	}
	return &cachedDebugArtifacts{
		SourceFiles:  make(map[string][]byte),
		GarbledFiles: make(map[string][]byte),
	}
}

func (a *cachedDebugArtifacts) recordSource(pkg *listedPackage, name string, content []byte) error {
	if a == nil {
		return nil
	}
	a.SourceFiles[name] = content
	return writeDebugDirFile(debugDirSourceSubdir, pkg, name, content)
}

func debugArtifactsCacheID(garbleActionID [sha256.Size]byte, kind string) [sha256.Size]byte {
	hasher := sha256.New()
	hasher.Write(garbleActionID[:])
	hasher.Write([]byte("\x00debugdir-cache-v1\x00"))
	hasher.Write([]byte(kind))
	var sum [sha256.Size]byte
	hasher.Sum(sum[:0])
	return sum
}

func writeDebugDirFile(subdir string, pkg *listedPackage, relPath string, content []byte) error {
	pkgDir := filepath.Join(flagDebugDir, subdir, filepath.FromSlash(pkg.ImportPath))
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		return err
	}
	dstPath := filepath.Join(pkgDir, relPath)
	return os.WriteFile(dstPath, content, 0o666)
}

func writeDebugDirFiles(subdir string, pkg *listedPackage, files map[string][]byte) error {
	for path, content := range files {
		if err := writeDebugDirFile(subdir, pkg, path, content); err != nil {
			return err
		}
	}
	return nil
}

func (a *cachedDebugArtifacts) save(lpkg *listedPackage, kind string) error {
	if a == nil || (len(a.SourceFiles) == 0 && len(a.GarbledFiles) == 0) {
		return nil
	}
	fsCache, err := openCache()
	if err != nil {
		return err
	}
	data, err := a.MarshalMsg(nil)
	if err != nil {
		return err
	}
	return fsCache.PutBytes(debugArtifactsCacheID(lpkg.GarbleActionID, kind), data)
}

// updateDebugArtifactsGarbled replaces the archived garbled text of a package's
// assembly and its local includes with the bytes the second assembler pass
// assembled. The first pass archives that text before [transformer.saveGoAsmNames]
// names are substituted, so without this update the -debugdir tree keeps the
// plaintext go_asm.h constants next to obfuscated Go sources.
func updateDebugArtifactsGarbled(lpkg *listedPackage, files map[string][]byte) error {
	if flagDebugDir == "" || len(files) == 0 {
		return nil
	}
	if err := writeDebugDirFiles(debugDirGarbledSubdir, lpkg, files); err != nil {
		return err
	}
	fsCache, err := openCache()
	if err != nil {
		return err
	}
	artifacts, err := loadDebugArtifacts(fsCache, lpkg, debugCacheKindAsm)
	if err != nil || artifacts == nil {
		return err
	}
	if artifacts.GarbledFiles == nil {
		artifacts.GarbledFiles = make(map[string][]byte)
	}
	maps.Copy(artifacts.GarbledFiles, files)
	return artifacts.save(lpkg, debugCacheKindAsm)
}

// loadDebugArtifacts returns nil on a cache miss.
func loadDebugArtifacts(fsCache *cache.Cache, lpkg *listedPackage, kind string) (*cachedDebugArtifacts, error) {
	filename, _, err := fsCache.GetFile(debugArtifactsCacheID(lpkg.GarbleActionID, kind))
	if err != nil {
		return nil, nil
	}
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}
	var artifacts cachedDebugArtifacts
	if _, err := artifacts.UnmarshalMsg(data); err != nil {
		return nil, err
	}
	return &artifacts, nil
}

func restoreDebugDirFromCache() error {
	if flagDebugDir == "" {
		return nil
	}
	fsCache, err := openCache()
	if err != nil {
		return err
	}
	listed := sharedCache.ListedPackages.all()
	for _, importPath := range slices.Sorted(maps.Keys(listed)) {
		lpkg := listed[importPath]
		for _, kind := range [...]string{debugCacheKindCompile, debugCacheKindAsm} {
			artifacts, err := loadDebugArtifacts(fsCache, lpkg, kind)
			if err != nil {
				return err
			}
			if artifacts == nil {
				continue
			}
			if err := writeDebugDirFiles(debugDirSourceSubdir, lpkg, artifacts.SourceFiles); err != nil {
				return err
			}
			if err := writeDebugDirFiles(debugDirGarbledSubdir, lpkg, artifacts.GarbledFiles); err != nil {
				return err
			}
		}
	}
	return nil
}

func debugArtifactsExistForPkg(fsCache *cache.Cache, lpkg *listedPackage, kind string) bool {
	_, _, err := fsCache.GetFile(debugArtifactsCacheID(lpkg.GarbleActionID, kind))
	return err == nil
}

func debugDirNeedsRebuild() (bool, error) {
	if flagDebugDir == "" {
		return false, nil
	}
	fsCache, err := openCache()
	if err != nil {
		return false, err
	}
	// One missing archive is enough to require a full rebuild with -a.
	for _, lpkg := range sharedCache.ListedPackages.all() {
		if len(lpkg.CompiledGoFiles) > 0 && !debugArtifactsExistForPkg(fsCache, lpkg, debugCacheKindCompile) {
			return true, nil
		}
		if len(lpkg.SFiles) > 0 && !debugArtifactsExistForPkg(fsCache, lpkg, debugCacheKindAsm) {
			return true, nil
		}
	}
	return false, nil
}
