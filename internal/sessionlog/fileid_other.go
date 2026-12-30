//go:build !unix

package sessionlog

import "os"

type fileIdentity struct {
	dev   uint64
	ino   uint64
	hasID bool
}

func fileIdentityFromInfo(_ os.FileInfo) fileIdentity {
	return fileIdentity{}
}
