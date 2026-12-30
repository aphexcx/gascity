//go:build !unix

package api

import "os"

type transcriptFileID struct {
	dev   uint64
	ino   uint64
	hasID bool
}

func transcriptFileIDFromInfo(_ os.FileInfo) transcriptFileID {
	return transcriptFileID{}
}
