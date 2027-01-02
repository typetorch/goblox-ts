package readahead

import (
	iofs "io/fs"
	"os"
	"path/filepath"

	"github.com/microsoft/typescript-go/internal/roblox/nodepath"
)

// ReadDirs is os.ReadDir for one walk. Each folder read reads ahead its subfolders (entries whose type is a
// folder, so never through a link), except those skip names.
type ReadDirs struct {
	lister *lister[readDirResult]
}

type readDirResult struct {
	entries []iofs.DirEntry
	err     error
}

// NewReadDirs returns a read-ahead of os.ReadDir. skip is whether a walk never reads the subfolder at path
// (given with slashes); nil reads ahead everywhere.
func NewReadDirs(skip func(path string) bool) *ReadDirs {
	return &ReadDirs{lister: newLister(func(path string) readDirResult {
		entries, err := os.ReadDir(path) //nolint:forbidigo // this is the read-ahead of os.ReadDir.
		return readDirResult{entries, err}
	}, func(path string, result readDirResult) []string {
		var children []string
		for _, entry := range result.entries {
			if entry.IsDir() {
				if child := nodepath.Join(path, entry.Name()); skip == nil || !skip(child) {
					children = append(children, child)
				}
			}
		}
		return children
	})}
}

// ReadDir is os.ReadDir(path). The entries are shared with the read-ahead and must not be modified.
func (r *ReadDirs) ReadDir(path string) ([]iofs.DirEntry, error) {
	// the read-ahead names folders with slashes (nodepath), whichever separator the caller uses
	result := r.lister.get(filepath.ToSlash(path)) //nolint:forbidigo // the callers walk with native paths.
	return result.entries, result.err
}

// Close stops the read-ahead and forgets what it read. ReadDir then reads the folder each time.
func (r *ReadDirs) Close() {
	r.lister.close()
}
