package project

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/microsoft/typescript-go/internal/ast"
	"github.com/microsoft/typescript-go/internal/collections"
	"github.com/microsoft/typescript-go/internal/core"
	"github.com/microsoft/typescript-go/internal/vfs"
)

// TypeScript 7 compatibility for roblox-ts projects.
//
// 1. @rbxts/compiler-types (3.0.0-types.0 and master as of 2026-10) declares `Iterable<T>`,
//    `IterableIterator<T>`, `AsyncIterable<T>` and `AsyncIterableIterator<T>` with one type parameter.
//    TypeScript 5.x falls back to looking up `[Symbol.iterator]()` structurally, but TypeScript 7 only
//    iterates non-array types when the global `Iterable` has the lib's three type parameters
//    (`Iterable<T, TReturn = any, TNext = any>`), so every `for..of` over an IterableFunction, Map or
//    Set fails with TS2802. compatFS rewrites those four declarations when the file is read.
// 2. roblox-ts requires `"moduleResolution": "Node"` and recommends `"downlevelIteration": true`. Both
//    options were removed in TypeScript 7 (TS5108, TS5102). Node10 resolution falls back to
//    `bundler`, and downlevelIteration has no effect on the checker, so those two diagnostics are
//    dropped by FilterCompatDiagnostics.
// 3. roblox-ts project templates set `"baseUrl": "src"`. TypeScript 7 removed baseUrl (TS5102) and no
//    longer resolves non-relative imports from it. applyBaseUrlCompat restores the TypeScript 5
//    behavior with an equivalent `"paths": {"*": ["./*"]}` relative to baseUrl (and makes existing
//    `paths` relative to baseUrl, as TypeScript 5 did), and FilterCompatDiagnostics drops the TS5102.
// 4. TypeScript 7 added checkCollisionWithGlobalObjectInGeneratedCode: with "module": "commonjs", which
//    roblox-ts requires, a top level `Object` (`import Object from "@rbxts/object-utils"`) is TS2441,
//    because TypeScript's CommonJS emit calls Object.defineProperty. goblox emits Luau, where the name is
//    not special, and TypeScript 5 never reported it, so FilterCompatDiagnostics drops it. The other
//    reserved names (`require`, `exports`) are in TypeScript 5 too, and rbxtsc reports them: they stay.

var compilerTypesIterableArity = regexp.MustCompile(`(?m)^interface (AsyncIterable|Iterable|AsyncIterableIterator|IterableIterator)<T> `)

const (
	compilerTypesIterableFile   = "/@rbxts/compiler-types/types/Iterable.d.ts"
	rbxtsTypesGeneratedFragment = "/@rbxts/types/include/generated/"
)

func isCompatRewrittenPath(p string) bool {
	return strings.HasSuffix(p, compilerTypesIterableFile) ||
		(strings.Contains(p, rbxtsTypesGeneratedFragment) && strings.HasSuffix(p, ".d.ts"))
}

// stripGeneratedDtsComments strips /** ... */ JSDoc comments from @rbxts/types generated .d.ts files
// while preserving exact newline counts (so every declaration keeps its exact line and column number)
// and keeping any comment containing @metadata or followed by code on the same line.
func stripGeneratedDtsComments(src string) string {
	first := strings.Index(src, "/**")
	if first < 0 {
		return src
	}
	out := make([]byte, 0, len(src)/2)
	pos := 0
	for {
		idx := strings.Index(src[pos:], "/**")
		if idx < 0 {
			out = append(out, src[pos:]...)
			break
		}
		start := pos + idx
		endIdx := strings.Index(src[start+3:], "*/")
		if endIdx < 0 {
			out = append(out, src[pos:]...)
			break
		}
		end := start + 3 + endIdx + 2
		comment := src[start:end]
		// Keep comment if it has @metadata or code follows on the same line
		keep := strings.Contains(comment, "@metadata")
		if !keep {
			for j := end; j < len(src) && src[j] != '\n' && src[j] != '\r'; j++ {
				if src[j] != ' ' && src[j] != '\t' {
					keep = true
					break
				}
			}
		}
		if keep {
			out = append(out, src[pos:end]...)
		} else {
			// Also trim spaces/tabs immediately preceding /** on the same line if it's only indentation
			linePrefixEnd := start
			for linePrefixEnd > pos && (src[linePrefixEnd-1] == ' ' || src[linePrefixEnd-1] == '\t') {
				linePrefixEnd--
			}
			if linePrefixEnd == pos || src[linePrefixEnd-1] == '\n' || src[linePrefixEnd-1] == '\r' {
				out = append(out, src[pos:linePrefixEnd]...)
			} else {
				out = append(out, src[pos:start]...)
			}
			for j := start; j < end; j++ {
				if src[j] == '\n' {
					out = append(out, '\n')
				}
			}
		}
		pos = end
	}
	return string(out)
}

type compatFS struct {
	vfs.FS
	realOS bool
}

// WrapCompatFS returns fs with the TypeScript 7 compatibility rewrites applied on read.
func WrapCompatFS(fs vfs.FS) vfs.FS {
	return &compatFS{FS: fs}
}

func isRealOSFS(fs vfs.FS) bool {
	c, ok := fs.(*compatFS)
	return ok && c.realOS
}

func (f *compatFS) ReadFile(path string) (string, bool) {
	contents, ok := f.FS.ReadFile(path)
	if !ok {
		return "", false
	}
	if strings.HasSuffix(path, compilerTypesIterableFile) {
		contents = compilerTypesIterableArity.ReplaceAllString(contents, "interface $1<T, TReturn = any, TNext = any> ")
	} else if strings.Contains(path, rbxtsTypesGeneratedFragment) && strings.HasSuffix(path, ".d.ts") {
		contents = stripGeneratedDtsComments(contents)
	}
	return contents, true
}

// isCompatDiagnostic reports whether d is a "removed option" error for an option roblox-ts requires, or
// the `Object` collision that only TypeScript 7 reports.
func isCompatDiagnostic(d *ast.Diagnostic) bool {
	switch d.Code() {
	case 2441: // Duplicate identifier '{0}'. Compiler reserves name '{1}' in top level scope of a module.
		return slices.Contains(d.MessageArgs(), "Object")
	case 5102: // Option '{0}' has been removed. Please remove it from your configuration.
		return slices.Contains(d.MessageArgs(), "downlevelIteration") || slices.Contains(d.MessageArgs(), "baseUrl")
	case 5108: // Option '{0}={1}' has been removed. Please remove it from your configuration.
		return len(d.MessageArgs()) > 0 && d.MessageArgs()[0] == "moduleResolution"
	}
	return false
}

// FilterCompatDiagnostics removes the diagnostics that FilterCompatDiagnostics documents.
func FilterCompatDiagnostics(diags []*ast.Diagnostic) []*ast.Diagnostic {
	return slices.DeleteFunc(slices.Clone(diags), isCompatDiagnostic)
}

// applyBaseUrlCompat is compatibility rewrite 3. configDirectory resolves a relative baseUrl.
func applyBaseUrlCompat(options *core.CompilerOptions, configDirectory string) {
	if options.BaseUrl == "" {
		return
	}
	baseUrl := options.BaseUrl
	if !path.IsAbs(baseUrl) && !(len(baseUrl) > 1 && baseUrl[1] == ':') {
		baseUrl = path.Join(configDirectory, baseUrl)
	}
	if options.Paths.Size() == 0 {
		options.Paths = collections.NewOrderedMapFromList([]collections.MapEntry[string, []string]{{Key: "*", Value: []string{"./*"}}})
	}
	options.PathsBasePath = baseUrl
}
