//go:build !linux

package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/microsoft/typescript-go/internal/roblox/project"
)

// walkDirReference is the watcher's walk before the read-ahead: filepath.WalkDir.
func (w *fileWatcher) walkDirReference(root string, fn func(path string, file watchedFile) bool) bool {
	stopped := false
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			if path != root && w.skipDir(path, entry.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		if !fn(path, watchedFile{modTime: info.ModTime().UnixNano(), size: info.Size(), exists: true}) {
			stopped = true
			return filepath.SkipAll
		}
		return nil
	})
	return !stopped
}

// The walk visits the same files with the same stats in the same order as filepath.WalkDir, skips the same
// folders, stops at the same file, and sees every change made between two walks.
func TestWatcherWalkSameAsWalkDir(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	write := func(rel string) {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(rel), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for dir := range 60 {
		for file := range 3 {
			write(fmt.Sprintf("src/d%d/Sub%d/f%d.ts", dir%7, dir, file))
		}
	}
	write("src/node_modules/x/index.ts")
	write("src/d1/.git/HEAD")
	write("src/out/skipped.luau")
	write("src/a.ts")
	write("src/Z.ts")
	src := filepath.Join(root, "src")
	watcher := &fileWatcher{}
	watcher.setList(project.WatchList{
		Dirs:    []string{filepath.ToSlash(src), filepath.ToSlash(filepath.Join(root, "missing")), filepath.ToSlash(filepath.Join(src, "a.ts"))},
		Ignored: []string{filepath.ToSlash(filepath.Join(src, "out"))},
	}, false)
	record := func(walk func(string, func(string, watchedFile) bool) bool, stopAfter int) string {
		var b strings.Builder
		n := 0
		for _, dir := range watcher.dirs {
			done := walk(dir, func(path string, file watchedFile) bool {
				fmt.Fprintf(&b, "%s %d %d\n", path, file.size, file.modTime)
				n++
				return n != stopAfter
			})
			fmt.Fprintf(&b, "done %v\n", done)
			if !done {
				break
			}
		}
		return b.String()
	}
	check := func(label string) {
		for _, stopAfter := range []int{-1, 1, 50, 180} {
			want := record(watcher.walkDirReference, stopAfter)
			if strings.Contains(want, "skipped") || strings.Contains(want, "HEAD") || strings.Contains(want, "index.ts") {
				t.Fatal("reference walk went into a skipped folder")
			}
			for range 5 {
				if got := record(watcher.walk, stopAfter); got != want {
					t.Fatalf("%s, stop after %d: walks differ\nwant:\n%s\ngot:\n%s", label, stopAfter, want, got)
				}
			}
		}
	}
	check("first")
	write("src/d3/Sub10/new.ts")
	write("src/d4/NewDir/deep/g.ts")
	if err := os.RemoveAll(filepath.Join(src, "d2")); err != nil {
		t.Fatal(err)
	}
	check("after changes")
}
