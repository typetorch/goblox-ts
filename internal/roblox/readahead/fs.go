package readahead

import (
	"slices"
	"sync"

	"github.com/microsoft/typescript-go/internal/roblox/nodepath"
	"github.com/microsoft/typescript-go/internal/vfs"
)

// FS is a vfs.FS for one walk. Each folder listed reads ahead its subfolders (not through links: a link is
// read when the walk gets to it), until stop says a folder ends the walk there.
//
// It also answers from a parent's listing where that gives the same answer as the disk: a name listed
// among its parent's folders (files) exists as a folder (file), and the real path of a listed name that is
// not a link is its parent's real path joined with it, since the listing has the name as it is on disk.
// Everything else, including any name not listed with exactly that case, goes to the file system.
type FS struct {
	vfs.FS
	lister *lister[vfs.Entries]

	mu   sync.Mutex
	real map[string]string
}

var _ vfs.FS = (*FS)(nil)

// NewFS returns a read-ahead over fs. stop is whether a walk ends at the folder with these entries (it is not
// read ahead below it); nil reads ahead everywhere.
func NewFS(fs vfs.FS, stop func(entries vfs.Entries) bool) *FS {
	f := &FS{FS: fs, real: map[string]string{}}
	f.lister = newLister(fs.GetAccessibleEntries, func(path string, entries vfs.Entries) []string {
		if entries.Symlinks == nil || (stop != nil && stop(entries)) {
			return nil
		}
		children := make([]string, 0, len(entries.Directories))
		for _, name := range entries.Directories {
			if _, isLink := entries.Symlinks[name]; !isLink {
				children = append(children, nodepath.Join(path, name))
			}
		}
		return children
	})
	return f
}

// Close stops the read-ahead and forgets what it read. The FS then passes everything to the file system.
func (f *FS) Close() {
	f.lister.close()
	f.mu.Lock()
	f.real = nil
	f.mu.Unlock()
}

func (f *FS) GetAccessibleEntries(path string) vfs.Entries {
	return f.lister.get(path)
}

// listedIn returns the listing of path's parent, when there is one, and path's name in it.
func (f *FS) listedIn(path string) (vfs.Entries, string, bool) {
	parent := nodepath.Dirname(path)
	name := nodepath.Basename(path)
	if parent == path || name == "" || nodepath.Join(parent, name) != path {
		return vfs.Entries{}, "", false
	}
	entries, ok := f.lister.peek(parent)
	return entries, name, ok
}

func (f *FS) DirectoryExists(path string) bool {
	if entries, name, ok := f.listedIn(path); ok && slices.Contains(entries.Directories, name) {
		return true
	}
	return f.FS.DirectoryExists(path)
}

func (f *FS) FileExists(path string) bool {
	if entries, name, ok := f.listedIn(path); ok && slices.Contains(entries.Files, name) {
		return true
	}
	return f.FS.FileExists(path)
}

func (f *FS) Realpath(path string) string {
	f.mu.Lock()
	if f.real == nil {
		f.mu.Unlock()
		return f.FS.Realpath(path)
	}
	realPath, ok := f.real[path]
	f.mu.Unlock()
	if ok {
		return realPath
	}
	if entries, name, listed := f.listedIn(path); listed && entries.Symlinks != nil &&
		(slices.Contains(entries.Directories, name) || slices.Contains(entries.Files, name)) {
		if _, isLink := entries.Symlinks[name]; !isLink {
			realPath = nodepath.Join(f.Realpath(nodepath.Dirname(path)), name)
		}
	}
	if realPath == "" {
		realPath = f.FS.Realpath(path)
	}
	f.mu.Lock()
	if f.real != nil {
		f.real[path] = realPath
	}
	f.mu.Unlock()
	return realPath
}
