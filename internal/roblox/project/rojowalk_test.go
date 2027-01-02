package project

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/microsoft/typescript-go/internal/roblox/diagnostics"
	"github.com/microsoft/typescript-go/internal/roblox/rojo"
	"github.com/microsoft/typescript-go/internal/vfs"
	"github.com/microsoft/typescript-go/internal/vfs/cachedvfs"
	"github.com/microsoft/typescript-go/internal/vfs/vfstest"
)

// cappedFS stops a walk that runs away (a loop) before it fills the memory.
type cappedFS struct {
	vfs.FS
	listings atomic.Int64
	limit    int64
}

func (c *cappedFS) GetAccessibleEntries(path string) vfs.Entries {
	if c.listings.Add(1) > c.limit {
		panic(fmt.Sprintf("more than %d listings: the walk does not end", c.limit))
	}
	return c.FS.GetAccessibleEntries(path)
}

// With the read-ahead, checkRojoProject reports the same first error in the same words, and the Rojo
// resolver finds the same partitions and project files, as with plain listings one at a time.
func TestRojoWalkReadaheadSame(t *testing.T) {
	t.Parallel()
	root := `{"name":"g","tree":{"$className":"DataModel",` +
		`"Out":{"$path":"out"},"nm":{"$path":"node_modules/@rbxts"},"gone":{"$path":"missing"},` +
		`"opt":{"$path":{"optional":"maybe"}},"notdir":{"$path":"file.txt"},"cased":{"$path":"OUT/A"},` +
		`"nested":{"$path":"sub/inner.project.json"},"assets":{"$path":"assets"}}}`
	base := map[string]any{
		"/p/default.project.json":                             root,
		"/p/file.txt":                                         "",
		"/p/out/a/b/c.luau":                                   "",
		"/p/out/a/x.project.json":                             `{"name":"x","tree":{"$path":"b"}}`,
		"/p/out/Mixed/Case/d.luau":                            "",
		"/p/sub/inner.project.json":                           `{"name":"i","tree":{"$path":"lib"}}`,
		"/p/sub/lib/deep/e.luau":                              "",
		"/p/node_modules/@rbxts/one/default.project.json":     `{"name":"one","tree":{"$path":"lib"}}`,
		"/p/node_modules/@rbxts/one/lib/deep/er/init.lua":     "",
		"/p/node_modules/@rbxts/one/other/y.luau":             "",
		"/store/two/src/init.lua":                             "",
		"/store/two/node_modules/@rbxts/three/z.project.json": `{"name":"z","tree":{}}`,
		"/p/node_modules/@rbxts/two":                          vfstest.Symlink("/store/two"),
		"/p/node_modules/@rbxts/twin":                         vfstest.Symlink("/store/two"),
	}
	for i := range 300 {
		base["/p/assets/g"+string(rune('a'+i%26))+"/a"+string(rune('a'+i/26))+"/note.txt"] = "x"
	}
	cases := map[string]map[string]any{
		"good":                {},
		"broken nested":       {"/p/out/a/b/bad.project.json": "{"},
		"two broken":          {"/p/out/a/b/bad.project.json": "{", "/p/out/a/a.project.json": "nope"},
		"broken default":      {"/p/assets/gc/ab/default.project.json": "{"},
		"folder named config": {"/p/out/a/b/dir.project.json/f.luau": ""},
		"file for folder":     {"/p/maybe": "a file where a folder is expected"},
		"missing nested":      {"/p/sub/inner.project.json": nil},
		"linked folder loop":  {"/p/out/a/up": vfstest.Symlink("/p/out"), "/p/out/a/bad.project.json": "{"},
		"linked assets":       {"/p/assets/gb/ac/link": vfstest.Symlink("/p/out/a")},
	}
	check := func(fs vfs.FS) string {
		if err := checkRojoProject(fs, "/p/default.project.json"); err != nil {
			var text strings.Builder
			text.WriteString(err.Error())
			if d, ok := errors.AsType[*diagnostics.DiagnosticError](err); ok {
				for _, x := range d.Diagnostics {
					text.WriteString("|" + x.String())
				}
			}
			return text.String()
		}
		return ""
	}
	resolve := func(fs vfs.FS) string {
		var b bytes.Buffer
		r := rojo.FromPath(fs, "/p/default.project.json")
		r.WriteFingerprint(&b)
		for _, f := range r.ConfigFiles() {
			b.WriteString("|" + f)
		}
		return b.String()
	}
	for name, extra := range cases {
		files := maps.Clone(base)
		for k, v := range extra {
			if v == nil {
				delete(files, k)
			} else {
				files[k] = v
			}
		}
		for _, caseSensitive := range []bool{false, true} {
			fs := &cappedFS{FS: vfstest.FromMap(files, caseSensitive), limit: 200000}
			wantErr, wantResolve := check(cachedvfs.From(fs)), resolve(cachedvfs.From(fs))
			for range 20 {
				walk := rojoWalkFS(fs)
				gotErr := check(cachedvfs.From(walk))
				walk.Close()
				if gotErr != wantErr {
					t.Fatalf("%s (case-sensitive %v): checkRojoProject\nwant %q\ngot  %q", name, caseSensitive, wantErr, gotErr)
				}
				walk = rojoWalkFS(fs)
				gotResolve := resolve(cachedvfs.From(walk))
				walk.Close()
				if gotResolve != wantResolve {
					t.Fatalf("%s (case-sensitive %v): resolver\nwant %s\ngot  %s", name, caseSensitive, wantResolve, gotResolve)
				}
			}
			t.Logf("%s (case-sensitive %v): %q", name, caseSensitive, wantErr)
		}
	}
}
