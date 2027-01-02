package project

// What incrementalKey hashes for the compiler and for the JSON files it covers: their content, not when or how
// they were written. A different goblox build or a real change to a file is still a full build; a copied or
// re-dated goblox, or an edit that only moves whitespace or comments, is not.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
)

// executableIdentity is the content identity of the running executable (fileContentIdentity), read once: it is
// the code of this process, whatever happens to the file later.
var executableIdentity = sync.OnceValue(func() string {
	executable, err := os.Executable()
	if err != nil {
		return ""
	}
	return fileContentIdentity(executable)
})

// fileContentIdentity is the same for two files with the same content, whatever their path and dates, and
// differs for two files with different content:
//   - the Go build ID when the file has a well-formed one. Its last part is the content ID the go command
//     writes after linking: a hash of the whole executable (with the build ID blanked), so a rebuilt executable
//     with other code has another one, even with the same size.
//   - otherwise the xxh3 hash of the whole file.
//   - when the file can't be read, its size and modification time (what the key used before), or "" when
//     there is no file either.
func fileContentIdentity(path string) string {
	if id, ok := readGoBuildID(path); ok {
		return "buildid " + id
	}
	if h, ok := hashOSFile(path); ok {
		return "xxh3 " + h
	}
	if stat, err := os.Stat(path); err == nil {
		return fmt.Sprintf("stat %d %d", stat.Size(), stat.ModTime().UnixNano())
	}
	return ""
}

const (
	// goBuildIDReadSize is how much of the file cmd/internal/buildid reads to find the build ID that the linker
	// puts at the start of the text segment
	goBuildIDReadSize = 32 * 1024
	goBuildIDPrefix   = "\xff Go build ID: \""
	goBuildIDSuffix   = "\"\n \xff"
	// goBuildIDNote ends the header of the ELF note that holds the ID instead: type 4, owner "Go". The lengths
	// of the owner and of the ID precede it.
	goBuildIDNote = "\x04\x00\x00\x00Go\x00\x00"
	// goBuildIDPartLength is the length of each part: the base64 of a 15-byte hash (cmd/go/internal/work
	// hashToString)
	goBuildIDPartLength = 20
)

// readGoBuildID reads the Go build ID of the executable at path. ok is false when it has none, or none that
// the go command wrote: 2 to 4 parts of 20 base64 URL characters, separated by slashes. A build ID set by hand
// with -ldflags=-buildid falls back to hashing the file.
func readGoBuildID(path string) (string, bool) {
	file, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer file.Close()
	data := make([]byte, goBuildIDReadSize)
	n, err := io.ReadFull(file, data)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", false
	}
	data = data[:n]
	var id string
	if bytes.HasPrefix(data, []byte("\x7fELF")) {
		id = elfGoBuildID(data)
	} else if _, rest, found := bytes.Cut(data, []byte(goBuildIDPrefix)); found {
		if text, _, closed := bytes.Cut(rest, []byte(goBuildIDSuffix)); closed {
			id = string(text)
		}
	}
	parts := strings.Split(id, "/")
	if len(parts) < 2 || len(parts) > 4 {
		return "", false
	}
	for _, part := range parts {
		if len(part) != goBuildIDPartLength {
			return "", false
		}
		for i := range len(part) {
			if c := part[i]; !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
				return "", false
			}
		}
	}
	return id, true
}

// elfGoBuildID is the text of the Go build ID note in data, the start of an ELF file (the linker puts the notes
// before the text segment), or "". Every platform goblox is built for is little-endian.
func elfGoBuildID(data []byte) string {
	for {
		header, rest, found := bytes.Cut(data, []byte(goBuildIDNote))
		if !found {
			return ""
		}
		if len(header) >= 8 {
			owner := binary.LittleEndian.Uint32(header[len(header)-8:])
			length := binary.LittleEndian.Uint32(header[len(header)-4:])
			if owner == 4 && uint64(length) <= uint64(len(rest)) {
				return string(rest[:length])
			}
		}
		data = rest
	}
}

// canonicalJSON is text without the whitespace between its tokens and, with comments, without its // and /* */
// comments, for a file whose readers parse it and ignore those (JSON.parse-like readers ignore whitespace, the
// TypeScript config parser also comments). Everything else is kept as written: the order and spelling of keys,
// duplicate keys, numbers, string escapes, trailing commas. Two texts with the same canonical form have the same
// tokens in the same order. Where whitespace is what separates two tokens (`1 2`, `true false`), one space stays.
//
// ok is false when the text has anything the canonical form can't be sure about, and then the caller hashes the
// raw text: a character outside strings that isn't JSON punctuation, whitespace or a letter, digit, '.', '+' or
// '-' (non-ASCII whitespace, a byte order mark, single quotes, identifiers with '_' or '$'), a string that isn't
// closed on its line, a comment that isn't closed, a line comment with a Unicode line separator (TypeScript ends
// the comment there), or a comment when comments is false.
func canonicalJSON(text string, comments bool) (string, bool) {
	out := make([]byte, 0, len(text))
	separated := false
	isBare := func(c byte) bool {
		return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '+' || c == '-'
	}
	for i := 0; i < len(text); {
		c := text[i]
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			separated = true
			i++
		case c == '/' && comments && i+1 < len(text) && text[i+1] == '/':
			end := strings.IndexAny(text[i+2:], "\r\n")
			if end < 0 {
				end = len(text)
			} else {
				end += i + 2
			}
			if comment := text[i+2 : end]; strings.Contains(comment, "\u2028") || strings.Contains(comment, "\u2029") {
				return "", false
			}
			separated = true
			i = end
		case c == '/' && comments && i+1 < len(text) && text[i+1] == '*':
			end := strings.Index(text[i+2:], "*/")
			if end < 0 {
				return "", false
			}
			separated = true
			i += 2 + end + 2
		case c == '"':
			start := i
			for i++; ; i++ {
				if i >= len(text) {
					return "", false
				}
				if text[i] == '\\' {
					i++
					if i >= len(text) || text[i] == '\r' || text[i] == '\n' {
						return "", false
					}
				} else if text[i] == '"' {
					break
				} else if text[i] == '\r' || text[i] == '\n' {
					return "", false
				}
			}
			i++
			out = append(out, text[start:i]...)
			separated = false
		case c == '{' || c == '}' || c == '[' || c == ']' || c == ',' || c == ':':
			out = append(out, c)
			separated = false
			i++
		case isBare(c):
			if separated && len(out) > 0 && isBare(out[len(out)-1]) {
				out = append(out, ' ')
			}
			out = append(out, c)
			separated = false
			i++
		default:
			return "", false
		}
	}
	return string(out), true
}
