//go:build unix

package api

import (
	"os"
	"syscall"
)

type transcriptFileID struct {
	dev   uint64
	ino   uint64
	hasID bool
}

func transcriptFileIDFromInfo(info os.FileInfo) transcriptFileID {
	if info == nil {
		return transcriptFileID{}
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return transcriptFileID{}
	}
	return transcriptFileID{
		dev:   uint64(st.Dev), //nolint:unconvert // int32 on darwin, uint64 on linux
		ino:   uint64(st.Ino), //nolint:unconvert // uint64 on darwin/linux, varies on other unix
		hasID: true,
	}
}
