//go:build unix

package dashboardproxy

import (
	"os"
	"syscall"
)

// ownedByThisAccount reports whether info belongs to this process's account.
func ownedByThisAccount(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}
