package beads

import (
	"maps"
	"strings"
)

// Keep the runner and the CLI's bdflags guards on the same grammar. A flag
// value mistaken for the verb can select the wrong timeout or skip a guard.
var bdGlobalValueFlags = map[string]bool{
	"--actor": true, "--database": true, "--db": true, "-C": true,
	"--directory": true, "--dolt-auto-commit": true, "--format": true,
	"--mem-profile": true,
}

// BDGlobalValueFlags returns a copy of the global bd flags that take a value.
func BDGlobalValueFlags() map[string]bool {
	return maps.Clone(bdGlobalValueFlags)
}

// SplitBDGlobalFlags returns the bd subcommand and its trailing arguments,
// skipping global flags and their values.
func SplitBDGlobalFlags(args []string) (string, []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			return a, args[i+1:]
		}
		// An inline --flag=value consumes nothing further.
		if bdGlobalValueFlags[a] && i+1 < len(args) {
			i++
		}
	}
	return "", nil
}
