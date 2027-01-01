package rojo

import (
	"bytes"
	"fmt"
	iofs "io/fs"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/microsoft/typescript-go/internal/vfs"
	"github.com/microsoft/typescript-go/internal/vfs/vfstest"
)

// listingCounter counts listings, and stops a search that runs away (a loop) before it fills the memory.
type listingCounter struct {
	vfs.FS
	listings atomic.Int64
	limit    int64
}

func (c *listingCounter) GetAccessibleEntries(path string) vfs.Entries {
	if c.listings.Add(1) > c.limit {
		panic(fmt.Sprintf("more than %d listings: the search does not end", c.limit))
	}
	return c.FS.GetAccessibleEntries(path)
}

// linkedPackages is a bun/pnpm style store: package i links every package after it, as its dependencies.
// pkg1 has a default project and pkg2 a nested project file, so some linked folders do add partitions.
func linkedPackages(n int) map[string]any {
	files := map[string]any{
		"/p/default.project.json": `{"name":"g","tree":{"$className":"DataModel","nm":{"$path":"node_modules"}}}`,
	}
	for i := range n {
		store := fmt.Sprintf("/store/pkg%d", i)
		files[store+"/lib/init.lua"] = ""
		files[store+"/lib/util/a.luau"] = ""
		switch i {
		case 1:
			files[store+"/default.project.json"] = `{"name":"one","tree":{"$path":"lib"}}`
		case 2:
			files[store+"/lib/util/x.project.json"] = `{"name":"x","tree":{"$path":"a.luau"}}`
		}
		files[fmt.Sprintf("/p/node_modules/pkg%d", i)] = vfstest.Symlink(store)
		for j := i + 1; j < n; j++ {
			files[fmt.Sprintf("%s/node_modules/pkg%d", store, j)] = vfstest.Symlink(fmt.Sprintf("/store/pkg%d", j))
		}
	}
	return files
}

// materialize replaces every link by a real copy of what it points to, as the resolver without the
// visited set saw the tree (only for links without a cycle).
func materialize(files map[string]any) map[string]any {
	out := map[string]any{}
	for path, value := range files {
		out[path] = value
	}
	for {
		var link, target string
		for path, value := range out {
			if file, ok := value.(*fstest.MapFile); ok && file.Mode&iofs.ModeSymlink != 0 {
				link, target = path, string(file.Data)
				break
			}
		}
		if link == "" {
			return out
		}
		delete(out, link)
		if len(out) > 200000 {
			panic("materialize: the copies do not end (a link cycle?)")
		}
		for path, value := range out {
			if strings.HasPrefix(path, target+"/") {
				out[link+path[len(target):]] = value
			}
		}
	}
}

func resolveFingerprint(fs vfs.FS) string {
	var b bytes.Buffer
	r := FromPath(fs, "/p/default.project.json")
	r.WriteFingerprint(&b)
	for _, f := range r.ConfigFiles() {
		b.WriteString("|" + f)
	}
	return b.String()
}

// Linked packages that link each other are searched once each, unless they hold project files, and the
// resolver finds the same partitions and project files as in the same tree with the links copied out.
func TestLinkedPackagesSearchedOnce(t *testing.T) {
	t.Parallel()
	for _, n := range []int{4, 8, 12} {
		files := linkedPackages(n)
		linked := &listingCounter{FS: vfstest.FromMap(files, true), limit: 20000}
		got := resolveFingerprint(linked)
		copied := &listingCounter{FS: vfstest.FromMap(materialize(files), true), limit: 20000}
		want := resolveFingerprint(copied)
		if got != want {
			t.Fatalf("%d packages: linked tree\n%s\ncopied tree\n%s", n, got, want)
		}
		t.Logf("%d packages: %d listings, %d with the links copied out (as before)", n, linked.listings.Load(), copied.listings.Load())
		if limit := int64(20 * n); linked.listings.Load() > limit {
			t.Fatalf("%d packages: %d listings, want at most %d", n, linked.listings.Load(), limit)
		}
	}
}

// A link cycle ends, with each project file once per path into the cycle.
func TestLinkCycleEnds(t *testing.T) {
	t.Parallel()
	files := map[string]any{
		"/p/default.project.json":         `{"name":"g","tree":{"$className":"DataModel","nm":{"$path":"node_modules"}}}`,
		"/p/node_modules/a":               vfstest.Symlink("/store/a"),
		"/store/a/lib/init.lua":           "",
		"/store/a/node_modules/b":         vfstest.Symlink("/store/b"),
		"/store/b/lib/x.project.json":     `{"name":"x","tree":{"$path":"init.lua"}}`,
		"/store/b/lib/init.lua":           "",
		"/store/b/node_modules/a":         vfstest.Symlink("/store/a"),
		"/store/b/node_modules/self":      vfstest.Symlink("/store/b"),
		"/store/a/lib/deep/up":            vfstest.Symlink("/p/node_modules"),
		"/store/a/lib/deep/er/readme.txt": "",
	}
	done := make(chan string, 1)
	go func() { done <- resolveFingerprint(&listingCounter{FS: vfstest.FromMap(files, true), limit: 1000}) }()
	select {
	case got := <-done:
		if !strings.Contains(got, "/store/b/lib/x.project.json") && !strings.Contains(got, "/p/node_modules/a/node_modules/b/lib/x.project.json") {
			t.Fatalf("the project file in the cycle was not found:\n%s", got)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the resolver did not end on a link cycle")
	}
}
