package readahead

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/microsoft/typescript-go/internal/roblox/nodepath"
	"github.com/microsoft/typescript-go/internal/vfs"
	"github.com/microsoft/typescript-go/internal/vfs/vfstest"
)

// countingFS counts listings, how many run at once, and can wait in each call like a slow disk.
type countingFS struct {
	vfs.FS
	delay    time.Duration
	lists    atomic.Int64
	active   atomic.Int64
	maxAtive atomic.Int64
}

func (c *countingFS) GetAccessibleEntries(path string) vfs.Entries {
	c.lists.Add(1)
	now := c.active.Add(1)
	for {
		old := c.maxAtive.Load()
		if now <= old || c.maxAtive.CompareAndSwap(old, now) {
			break
		}
	}
	defer c.active.Add(-1)
	if c.delay > 0 {
		time.Sleep(c.delay)
	}
	return c.FS.GetAccessibleEntries(path)
}

// walk is the walk checkRojoProject makes: every question and answer, in order.
func walk(fs vfs.FS, roots []string) string {
	var b strings.Builder
	visited := map[string]bool{}
	var visit func(directory string)
	visit = func(directory string) {
		exists := fs.DirectoryExists(directory)
		fmt.Fprintf(&b, "dir %s %v\n", directory, exists)
		if !exists {
			fmt.Fprintf(&b, "file %s %v\n", directory, fs.FileExists(directory))
			return
		}
		realPath := fs.Realpath(directory)
		fmt.Fprintf(&b, "real %s %s\n", directory, realPath)
		if visited[realPath] {
			return
		}
		visited[realPath] = true
		entries := fs.GetAccessibleEntries(directory)
		fmt.Fprintf(&b, "list %s %q %q\n", directory, entries.Files, entries.Directories)
		if slices.Contains(entries.Files, "stop") {
			return
		}
		for _, name := range entries.Files {
			file := nodepath.Join(directory, name)
			fmt.Fprintf(&b, "file %s %v %s\n", file, fs.FileExists(file), fs.Realpath(file))
		}
		for _, name := range entries.Directories {
			visit(nodepath.Join(directory, name))
		}
	}
	for _, root := range roots {
		visit(root)
	}
	return b.String()
}

func stopAt(entries vfs.Entries) bool { return slices.Contains(entries.Files, "stop") }

func tree(r *rand.Rand, folders int) map[string]any {
	files := map[string]any{}
	dirs := []string{"/p/src"}
	for i := range folders {
		parent := dirs[r.IntN(len(dirs))]
		name := fmt.Sprintf("d%d", i)
		if r.IntN(4) == 0 {
			name = fmt.Sprintf("Mixed%dCase", i)
		}
		dir := parent + "/" + name
		dirs = append(dirs, dir)
		files[dir+"/f.txt"] = "x"
		switch r.IntN(12) {
		case 0:
			files[dir+"/stop"] = ""
		case 1:
			// a link to another folder, maybe one above: a cycle
			files[dir+"/link"] = vfstest.Symlink(dirs[r.IntN(len(dirs))])
		case 2:
			files[dir+"/filelink"] = vfstest.Symlink(dir + "/f.txt")
		case 3:
			files[dir+"/broken"] = vfstest.Symlink("/nowhere")
		}
	}
	return files
}

// The read-ahead gives a walk exactly the answers the file system gives it, in the same order, including
// links (and cycles through them), folders where the walk stops, mixed-case names and missing folders.
func TestSameAsSerialWalk(t *testing.T) {
	t.Parallel()
	roots := []string{"/p/src", "/p/src/d3", "/p/SRC/d1", "/p/missing", "/p/src/d2/f.txt", "/p/src/d1/../d2", "/p/src/"}
	for seed := range uint64(40) {
		r := rand.New(rand.NewPCG(seed, 7))
		files := tree(r, 5+r.IntN(200))
		for _, caseSensitive := range []bool{false, true} {
			base := vfstest.FromMap(files, caseSensitive)
			want := walk(base, roots)
			for range 3 {
				slow := &countingFS{FS: base, delay: time.Duration(r.IntN(50)) * time.Microsecond}
				f := NewFS(slow, stopAt)
				got := walk(f, roots)
				f.Close()
				if got != want {
					t.Fatalf("seed %d, case-sensitive %v: walks differ\nwant:\n%s\ngot:\n%s", seed, caseSensitive, want, got)
				}
			}
		}
	}
}

// Each walk lists the file system again: nothing read by an earlier walk, or before Close, is served later.
func TestNoListingOutlivesItsWalk(t *testing.T) {
	t.Parallel()
	files := map[string]any{"/p/src/a/x.txt": "", "/p/src/b/y.txt": ""}
	base := vfstest.FromMap(files, true)
	f := NewFS(base, nil)
	if got := f.GetAccessibleEntries("/p/src/a").Files; !slices.Equal(got, []string{"x.txt"}) {
		t.Fatal(got)
	}
	f.GetAccessibleEntries("/p/src") // reads ahead /p/src/b
	f.Close()
	if err := base.WriteFile("/p/src/b/z.txt", ""); err != nil {
		t.Fatal(err)
	}
	if err := base.Remove("/p/src/a/x.txt"); err != nil {
		t.Fatal(err)
	}
	if got := f.GetAccessibleEntries("/p/src/b").Files; !slices.Equal(got, []string{"y.txt", "z.txt"}) {
		t.Fatal("closed read-ahead served an old listing:", got)
	}
	if f.FileExists("/p/src/a/x.txt") {
		t.Fatal("closed read-ahead answered from an old listing")
	}
	// a new walk sees the change as well
	g := NewFS(base, nil)
	defer g.Close()
	g.GetAccessibleEntries("/p/src")
	if got := g.GetAccessibleEntries("/p/src/a").Files; len(got) != 0 {
		t.Fatal(got)
	}
}

// 5,000 folders: at most Workers() listings at once, each folder listed once, and Close waits for the workers.
func TestBounded(t *testing.T) {
	t.Parallel()
	files := map[string]any{}
	for i := range 5000 {
		files[fmt.Sprintf("/p/assets/g%d/a%d/note.txt", i/50, i)] = "x"
	}
	slow := &countingFS{FS: vfstest.FromMap(files, false), delay: 20 * time.Microsecond}
	f := NewFS(slow, nil)
	got := walk(f, []string{"/p/assets"})
	f.Close()
	if want := walk(slow.FS, []string{"/p/assets"}); got != want {
		t.Fatal("walks differ")
	}
	if n := slow.lists.Load(); n != 5000+100+1 {
		t.Fatalf("listed %d folders, want each once", n)
	}
	if m := slow.maxAtive.Load(); m > int64(Workers())+1 {
		t.Fatalf("%d listings at once, want at most %d workers and the walk", m, Workers())
	}
	if a := slow.active.Load(); a != 0 {
		t.Fatalf("%d listings still running after Close", a)
	}
}

// A walk that stops early (the first error) leaves nothing running once closed.
func TestCloseMidWalk(t *testing.T) {
	t.Parallel()
	files := map[string]any{}
	for i := range 2000 {
		files[fmt.Sprintf("/p/a/b%d/c/d.txt", i)] = ""
	}
	slow := &countingFS{FS: vfstest.FromMap(files, false), delay: 50 * time.Microsecond}
	f := NewFS(slow, nil)
	f.GetAccessibleEntries("/p/a")
	f.GetAccessibleEntries("/p/a/b1")
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { f.GetAccessibleEntries("/p/a/b2/c") })
	}
	wg.Wait()
	f.Close()
	if a := slow.active.Load(); a != 0 {
		t.Fatalf("%d listings still running after Close", a)
	}
	n := slow.lists.Load()
	time.Sleep(5 * time.Millisecond)
	if slow.lists.Load() != n {
		t.Fatal("read-ahead went on after Close")
	}
}
