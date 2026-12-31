//go:build !unix

package faceextract

import "io/fs"

func fileFingerprintFromInfo(info fs.FileInfo) fileFingerprint {
	return fileFingerprint{
		size:  info.Size(),
		mtime: info.ModTime().UnixNano(),
	}
}
