package main

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
)

// Custom archive members carry data from a package's compilation to the link
// step. cmd/go hashes the archive after the compile tool returns, so a member
// appended here belongs to the cached object and a link-only build reads the
// same bytes.
const (
	reflectArchiveMember  = "garble-reflect" // recognized by the patched linker
	keptVarsArchiveMember = "garble-xkeep"
)

// Append the records before cmd/go hashes the archive for GOCACHE, so a
// link-only build uses the records belonging to the exact archives it opens.
func appendReflectArchiveMember(path string, names map[string]string) error {
	var data strings.Builder
	for _, name := range slices.Sorted(maps.Keys(names)) {
		data.WriteString(name)
		data.WriteByte('\n')
		data.WriteString(names[name])
		data.WriteByte('\n')
	}
	return appendArchiveMember(path, reflectArchiveMember, data.String())
}

// appendKeptVarsArchiveMember records the -X targets whose value the compile
// step left to cmd/link, because their initializer is not a constant
// expression and only the linker can decide whether it survives.
func appendKeptVarsArchiveMember(path string, names []string) error {
	var data strings.Builder
	for _, name := range names {
		data.WriteString(name)
		data.WriteByte('\n')
	}
	return appendArchiveMember(path, keptVarsArchiveMember, data.String())
}

// appendArchiveMember appends one member to a Go object archive.
func appendArchiveMember(path, member, data string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	// A Unix archive member header has fixed-width fields and even alignment.
	_, err = fmt.Fprintf(f, "%-16s%-12d%-6d%-6d%-8o%-10d`\n", member, 0, 0, 0, 0644, len(data))
	if err == nil && len(data) > 0 {
		_, err = f.WriteString(data)
	}
	if err == nil && len(data)%2 != 0 {
		_, err = f.Write([]byte{0})
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}

// keptLinkerVarsFromArchive returns the names recorded in the archive's
// garble-xkeep member. A missing member is not an error: most packages have
// none, and their -X values were injected while compiling.
func keptLinkerVarsFromArchive(path string) (map[string]bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var magic [8]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return nil, err
	}
	if string(magic[:]) != "!<arch>\n" {
		return nil, fmt.Errorf("%s: not an object archive", path)
	}
	header := make([]byte, 60)
	for {
		if _, err := io.ReadFull(f, header); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil, nil
			}
			return nil, err
		}
		name := strings.TrimRight(string(header[:16]), " ")
		size, err := strconv.Atoi(strings.TrimSpace(string(header[48:58])))
		if err != nil || size < 0 {
			return nil, fmt.Errorf("%s: malformed archive member header", path)
		}
		if name != keptVarsArchiveMember {
			// Members start on an even offset.
			if _, err := f.Seek(int64(size+size&1), io.SeekCurrent); err != nil {
				return nil, err
			}
			continue
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(f, data); err != nil {
			return nil, err
		}
		kept := make(map[string]bool)
		for line := range strings.SplitSeq(string(data), "\n") {
			if line != "" {
				kept[line] = true
			}
		}
		return kept, nil
	}
}
