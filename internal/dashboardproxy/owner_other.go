//go:build !unix

package dashboardproxy

import "os"

// ownedByThisAccount cannot read a folder's owner on this platform; the
// folder os.MkdirTemp just made inside the account's own temp folder is
// taken as the account's.
func ownedByThisAccount(os.FileInfo) bool { return true }
