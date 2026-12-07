//go:build linux

package project

import (
	"os"
	"syscall"
	"time"
)

type fileStatMeta struct {
	Size      int64  `json:"size,omitzero"`
	MtimeNano int64  `json:"mtime,omitzero"`
	CtimeNano int64  `json:"ctime,omitzero"`
	Ino       uint64 `json:"ino,omitzero"`
}

func readFileStatMeta(path string) (fileStatMeta, bool) {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
		return fileStatMeta{}, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileStatMeta{}, false
	}
	return fileStatMeta{
		Size:      info.Size(),
		MtimeNano: info.ModTime().UnixNano(),
		CtimeNano: st.Ctim.Nano(),
		Ino:       st.Ino,
	}, true
}

// matchesUnracy reports whether path on disk has identical (size, ino, mtime, ctime) to saved
// and its ctime/mtime are strictly older than now - 2s (the racy-git safety margin; on Unix,
// even os.Chtimes advances ctime to now, so a backdated modification is always re-hashed).
func (m fileStatMeta) matchesUnracy(path string, nowNano int64) bool {
	if m.Ino == 0 || m.CtimeNano == 0 {
		return false
	}
	const margin = int64(2 * time.Second)
	if nowNano-m.CtimeNano < margin || nowNano-m.MtimeNano < margin {
		return false
	}
	cur, ok := readFileStatMeta(path)
	return ok && cur == m
}
