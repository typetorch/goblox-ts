// Package nodepath implements the parts of Node.js's `path` module (POSIX flavour) that roblox-ts,
// rojo-resolver and path-translator use, with Node's exact semantics: Go's path/filepath differs on
// empty results ("" vs "."), trailing separators, dot files and relative paths.
//
// Paths always use "/". typescript-go normalizes Windows paths to "C:/a/b", so besides "/" a drive
// root ("C:/") is an absolute root too, as in path.win32. Relative compares the segments of drive
// paths case-insensitively, like path.win32.relative.
package nodepath

import (
	"os"
	"strings"
)

// Sep is path.sep.
const Sep = "/"

// rootOf returns the root of an absolute path ("/" or a drive root like "C:/"), "" for a relative path.
func rootOf(p string) string {
	if strings.HasPrefix(p, "/") {
		return "/"
	}
	if len(p) >= 3 && p[1] == ':' && (p[2] == '/' || p[2] == '\\') && isDriveLetter(p[0]) {
		return p[:2] + "/"
	}
	if len(p) == 2 && p[1] == ':' && isDriveLetter(p[0]) {
		return p + "/"
	}
	return ""
}

func isDriveLetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }

// isCleanSegments reports whether p is non-empty, has no leading/trailing "/", no "//", and no "." or ".." segment.
func isCleanSegments(p string) bool {
	if len(p) == 0 || p[0] == '/' || p[len(p)-1] == '/' {
		return false
	}
	start := 0
	for i := 0; i <= len(p); i++ {
		if i == len(p) || p[i] == '/' {
			segLen := i - start
			if segLen == 0 {
				return false
			}
			if segLen == 1 && p[start] == '.' {
				return false
			}
			if segLen == 2 && p[start] == '.' && p[start+1] == '.' {
				return false
			}
			start = i + 1
		}
	}
	return true
}

// Normalize is path.normalize.
func Normalize(p string) string {
	if p == "" {
		return "."
	}
	rLen, drive := rootLen(p)
	if drive == 0 || (len(p) >= 3 && p[2] == '/') {
		body := p[rLen:]
		if len(body) == 0 {
			if rLen > 0 {
				return p
			}
		} else if body[len(body)-1] == '/' {
			if isCleanSegments(body[:len(body)-1]) {
				return p
			}
		} else if isCleanSegments(body) {
			return p
		}
	}
	root := rootOf(p)
	isAbsolute := root != ""
	trailingSeparator := strings.HasSuffix(p, "/")
	p = normalizeString(p[min(len(root), len(p)):], !isAbsolute)
	if p == "" {
		if isAbsolute {
			return root
		}
		if trailingSeparator {
			return "./"
		}
		return "."
	}
	if trailingSeparator {
		p += "/"
	}
	return root + p
}

// normalizeString resolves . and .. segments, like Node's internal normalizeString.
func normalizeString(p string, allowAboveRoot bool) string {
	if isCleanSegments(p) {
		return p
	}
	var stack [16]string
	out := stack[:0]
	for start := 0; start <= len(p); {
		end := strings.IndexByte(p[start:], '/')
		var segment string
		if end < 0 {
			segment = p[start:]
			start = len(p) + 1
		} else {
			segment = p[start : start+end]
			start += end + 1
		}
		switch segment {
		case "", ".":
			continue
		case "..":
			if len(out) > 0 && out[len(out)-1] != ".." {
				out = out[:len(out)-1]
			} else if allowAboveRoot {
				out = append(out, "..")
			}
		default:
			out = append(out, segment)
		}
	}
	if len(out) == 0 {
		return ""
	}
	if len(out) == 1 {
		return out[0]
	}
	return strings.Join(out, "/")
}

// Join is path.join.
func Join(paths ...string) string {
	if len(paths) == 2 && paths[0] != "" && paths[1] != "" {
		p0, p1 := paths[0], paths[1]
		if p1[0] != '/' && isCleanSegments(p1) {
			rLen, drive := rootLen(p0)
			if drive == 0 || (len(p0) >= 3 && p0[2] == '/') {
				body := p0[rLen:]
				if len(body) == 0 && rLen > 0 {
					return p0 + p1
				}
				if isCleanSegments(body) {
					return p0 + "/" + p1
				}
				if len(body) > 1 && body[len(body)-1] == '/' && isCleanSegments(body[:len(body)-1]) {
					return p0 + p1
				}
			}
		}
	}
	var sb strings.Builder
	for _, p := range paths {
		if p != "" {
			if sb.Len() > 0 {
				sb.WriteByte('/')
			}
			sb.WriteString(p)
		}
	}
	if sb.Len() == 0 {
		return "."
	}
	return Normalize(sb.String())
}

// Cwd is used by Resolve for relative paths. It defaults to the process's working directory.
var Cwd = func() string {
	cwd, err := os.Getwd()
	if err != nil {
		return "/"
	}
	return strings.ReplaceAll(cwd, "\\", "/")
}

// Resolve is path.resolve.
func Resolve(paths ...string) string {
	if len(paths) == 1 {
		p := paths[0]
		if rLen, drive := rootLen(p); rLen > 0 && (drive == 0 || (len(p) >= 3 && p[2] == '/')) {
			body := p[rLen:]
			if len(body) == 0 {
				return p
			}
			if isCleanSegments(body) {
				return p
			}
			if len(body) > 1 && body[len(body)-1] == '/' && isCleanSegments(body[:len(body)-1]) {
				return p[:len(p)-1]
			}
		}
	} else if len(paths) == 2 && paths[0] != "" && paths[1] != "" {
		p0, p1 := paths[0], paths[1]
		if r1, _ := rootLen(p1); r1 == 0 && isCleanSegments(p1) {
			if r0, d0 := rootLen(p0); r0 > 0 && (d0 == 0 || (len(p0) >= 3 && p0[2] == '/')) {
				body := p0[r0:]
				if len(body) == 0 {
					return p0 + p1
				}
				if isCleanSegments(body) {
					return p0 + "/" + p1
				}
				if len(body) > 1 && body[len(body)-1] == '/' && isCleanSegments(body[:len(body)-1]) {
					return p0 + p1
				}
			}
		}
	}
	resolved := ""
	root := ""
	for i := len(paths) - 1; i >= -1 && root == ""; i-- {
		var p string
		if i >= 0 {
			p = paths[i]
		} else {
			p = Cwd()
		}
		if p == "" {
			continue
		}
		root = rootOf(p)
		if resolved == "" {
			resolved = p[min(len(root), len(p)):]
		} else {
			resolved = p[min(len(root), len(p)):] + "/" + resolved
		}
	}
	resolved = normalizeString(resolved, root == "")
	if root != "" {
		return root + resolved
	}
	if resolved == "" {
		return "."
	}
	return resolved
}

// IsAbsolute is path.isAbsolute.
func IsAbsolute(p string) bool { return rootOf(p) != "" }

// Relative is path.relative.
func Relative(from, to string) string {
	if from == to {
		return ""
	}
	from = Resolve(from)
	to = Resolve(to)
	if from == to {
		return ""
	}
	fromRootLen, fromDrive := rootLen(from)
	toRootLen, toDrive := rootLen(to)
	foldCase := fromDrive != 0 || toDrive != 0
	if foldCase {
		if fromDrive == 0 || toDrive == 0 || toLowerASCII(fromDrive) != toLowerASCII(toDrive) {
			return to
		}
	}
	fromRest := from[fromRootLen:]
	toRest := to[toRootLen:]
	for {
		fromSeg, nextFrom := nextSegment(fromRest)
		toSeg, nextTo := nextSegment(toRest)
		if fromSeg == "" || toSeg == "" {
			break
		}
		if fromSeg != toSeg && !(foldCase && strings.EqualFold(fromSeg, toSeg)) {
			break
		}
		fromRest = nextFrom
		toRest = nextTo
	}
	// Strip leading slashes from remaining toRest (Resolved paths have no "//" or trailing "/").
	for len(toRest) > 0 && toRest[0] == '/' {
		toRest = toRest[1:]
	}
	upCount := 0
	for fromRest != "" {
		var seg string
		seg, fromRest = nextSegment(fromRest)
		if seg != "" {
			upCount++
		}
	}
	if upCount == 0 {
		return toRest
	}
	var sb strings.Builder
	size := upCount*3 - 1
	if toRest != "" {
		size += 1 + len(toRest)
	}
	sb.Grow(size)
	for i := range upCount {
		if i > 0 {
			sb.WriteByte('/')
		}
		sb.WriteString("..")
	}
	if toRest != "" {
		sb.WriteByte('/')
		sb.WriteString(toRest)
	}
	return sb.String()
}

// Dirname is path.dirname.
func Dirname(p string) string {
	if p == "" {
		return "."
	}
	root := rootOf(p)
	if len(root) > 1 {
		if len(p) <= len(root) {
			return root
		}
		dir := Dirname("/" + p[len(root):])
		if dir == "/" {
			return root
		}
		return root + dir[1:]
	}
	hasRoot := p[0] == '/'
	end := -1
	matchedSlash := true
	for i := len(p) - 1; i >= 1; i-- {
		if p[i] == '/' {
			if !matchedSlash {
				end = i
				break
			}
		} else {
			matchedSlash = false
		}
	}
	if end == -1 {
		if hasRoot {
			return "/"
		}
		return "."
	}
	if hasRoot && end == 1 {
		return "//"
	}
	return p[:end]
}

// Basename is path.basename. When ext is given and the base name ends with it, it is removed.
func Basename(p string, ext ...string) string {
	p = strings.TrimRight(p, "/")
	if p == "" {
		return ""
	}
	slash := strings.LastIndex(p, "/")
	base := p[slash+1:]
	if len(ext) > 0 && ext[0] != "" && strings.HasSuffix(base, ext[0]) {
		if ext[0] != base {
			return base[:len(base)-len(ext[0])]
		}
		// Node quirk: basename("ts", "ts") is "" but basename("a/ts", "ts") is "ts"
		if slash == -1 {
			return ""
		}
	}
	return base
}

// Extname is path.extname.
func Extname(p string) string {
	base := Basename(p)
	// a leading dot does not start an extension (".bashrc", "..")
	start := 0
	for start < len(base) && base[start] == '.' {
		start++
	}
	if start == len(base) {
		return ""
	}
	i := strings.LastIndex(base, ".")
	if i < start {
		if start > 1 && i == start-1 {
			// "..a" -> ".a"
			return base[i:]
		}
		return ""
	}
	return base[i:]
}

// IsPathDescendantOf is roblox-ts's and rojo-resolver's isPathDescendantOf:
//
//	dirPath === filePath || !path.relative(dirPath, filePath).startsWith("..")
//
// It gives exactly the same result, quirks included: a path on a different root counts as a
// descendant (Relative returns the absolute target), and a child whose first segment starts with ".."
// (such as "/a/..foo" under "/a") does not. For absolute paths without "." or ".." segments, which is what the
// compiler passes, it compares segments in place and allocates nothing. Other paths go through Relative.
func IsPathDescendantOf(filePath, dirPath string) bool {
	if dirPath == filePath {
		return true
	}
	dirRootLen, dirDrive := rootLen(dirPath)
	fileRootLen, fileDrive := rootLen(filePath)
	dirRest, fileRest := dirPath[dirRootLen:], filePath[fileRootLen:]
	if dirRootLen == 0 || fileRootLen == 0 || hasDotSegment(dirRest) || hasDotSegment(fileRest) {
		return !strings.HasPrefix(Relative(dirPath, filePath), "..")
	}
	foldCase := dirDrive != 0 || fileDrive != 0
	if foldCase && toLowerASCII(dirDrive) != toLowerASCII(fileDrive) {
		// Relative returns the absolute filePath, which never starts with ".."
		return true
	}
	for {
		var dirSeg, fileSeg string
		dirSeg, dirRest = nextSegment(dirRest)
		if dirSeg == "" {
			// every dir segment matched: filePath is dirPath or below it, unless its first remaining
			// segment starts with ".." (Relative would return "..foo/...")
			fileSeg, _ = nextSegment(fileRest)
			return !strings.HasPrefix(fileSeg, "..")
		}
		fileSeg, fileRest = nextSegment(fileRest)
		if fileSeg == "" {
			// filePath is an ancestor of dirPath
			return false
		}
		if dirSeg != fileSeg && !(foldCase && strings.EqualFold(dirSeg, fileSeg)) {
			return false
		}
	}
}

// rootLen is rootOf without the allocation: the length of the root prefix of p (0 for a relative
// path) and its drive letter (0 for "/").
func rootLen(p string) (n int, drive byte) {
	if strings.HasPrefix(p, "/") {
		return 1, 0
	}
	if len(p) >= 2 && p[1] == ':' && isDriveLetter(p[0]) {
		if len(p) == 2 {
			return 2, p[0]
		}
		if p[2] == '/' || p[2] == '\\' {
			return 3, p[0]
		}
	}
	return 0, 0
}

func toLowerASCII(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

// nextSegment returns the first non-empty "/"-separated segment of p and the rest after it.
func nextSegment(p string) (segment, rest string) {
	for len(p) > 0 && p[0] == '/' {
		p = p[1:]
	}
	if i := strings.IndexByte(p, '/'); i >= 0 {
		return p[:i], p[i:]
	}
	return p, ""
}

// hasDotSegment reports whether p has a "." or ".." segment, which Resolve would rewrite.
func hasDotSegment(p string) bool {
	for p != "" {
		var segment string
		segment, p = nextSegment(p)
		if segment == "." || segment == ".." {
			return true
		}
	}
	return false
}
