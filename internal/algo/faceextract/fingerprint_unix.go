//go:build unix

package faceextract

import (
	"io/fs"
	"syscall"
)

func fileFingerprintFromInfo(info fs.FileInfo) fileFingerprint {
	finger := fileFingerprint{
		size:  info.Size(),
		mtime: info.ModTime().UnixNano(),
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat != nil {
		finger.dev = uint64(stat.Dev)
		finger.ino = uint64(stat.Ino)
	}
	return finger
}
