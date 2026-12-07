//go:build !linux

package project

type fileStatMeta struct {
	Size      int64  `json:"size,omitzero"`
	MtimeNano int64  `json:"mtime,omitzero"`
	CtimeNano int64  `json:"ctime,omitzero"`
	Ino       uint64 `json:"ino,omitzero"`
}

func readFileStatMeta(path string) (fileStatMeta, bool) {
	return fileStatMeta{}, false
}

func (m fileStatMeta) matchesUnracy(path string, nowNano int64) bool {
	return false
}
