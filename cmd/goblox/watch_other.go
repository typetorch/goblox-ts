//go:build !linux

package main

import (
	"os"
	"path/filepath"

	"github.com/microsoft/typescript-go/internal/roblox/readahead"
)

type dirWalker struct{}

// walk calls fn for every file below root, without the folders skipDir skips. It returns false when fn
// stopped it. It is filepath.WalkDir's walk, in the same order, with the folders read ahead in parallel.
func (w *fileWatcher) walk(root string, fn func(path string, file watchedFile) bool) bool {
	info, err := os.Lstat(root)
	if err != nil {
		// a missing source folder: its files show up once it is created
		return true
	}
	if !info.IsDir() {
		return fn(root, watchedFile{modTime: info.ModTime().UnixNano(), size: info.Size(), exists: true})
	}
	// one pass, one read-ahead: nothing read in an earlier pass is used again
	readDirs := readahead.NewReadDirs(func(path string) bool {
		path = filepath.FromSlash(path)
		return w.skipDir(path, filepath.Base(path))
	})
	defer readDirs.Close()
	var walkDir func(dir string) bool
	walkDir = func(dir string) bool {
		// on an error, the entries read before it; a folder deleted while walking is seen by the next poll
		entries, _ := readDirs.ReadDir(dir)
		for _, entry := range entries {
			path := filepath.Join(dir, entry.Name())
			if entry.IsDir() {
				if !w.skipDir(path, entry.Name()) && !walkDir(path) {
					return false
				}
				continue
			}
			stat, infoErr := entry.Info()
			if infoErr != nil {
				continue
			}
			if !fn(path, watchedFile{modTime: stat.ModTime().UnixNano(), size: stat.Size(), exists: true}) {
				return false
			}
		}
		return true
	}
	return walkDir(root)
}
