//go:build unix

package sessionlog

import (
	"os"
	"syscall"
)

type fileIdentity struct {
	dev   uint64
	ino   uint64
	hasID bool
}

func fileIdentityFromInfo(info os.FileInfo) fileIdentity {
	if info == nil {
		return fileIdentity{}
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return fileIdentity{}
	}
	return fileIdentity{
		dev:   uint64(st.Dev), //nolint:unconvert // int32 on darwin, uint64 on linux
		ino:   uint64(st.Ino), //nolint:unconvert // uint64 on darwin/linux, varies on other unix
		hasID: true,
	}
}
