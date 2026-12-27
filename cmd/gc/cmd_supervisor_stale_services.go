package main

// Leftover isolated supervisor services (gascity#3896).
//
// Every `gc supervisor install` under an isolated GC_HOME writes a
// per-home service file (com.gascity.supervisor.<suffix>.plist on
// launchd, gascity-supervisor-<suffix>.service on systemd) with
// RunAtLoad / Restart=always semantics. Test and e2e harnesses that
// crash or are interrupted before their `gc supervisor uninstall`
// teardown leave that service behind: the service manager resurrects it
// on every login even after its temp GC_HOME is deleted.
//
// gc never removes one. The file belongs to another GC_HOME, and a
// missing folder does not prove that its supervisor is gone: the folder
// can be on a volume that is not mounted, or a process can still run
// from it. The install and uninstall paths name each such service in one
// line, with the commands that remove it, and a person decides.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/gastownhall/gascity/internal/shellquote"
)

// supervisorSystemdUnitPrefix is the shared prefix of suffixed
// (isolated-GC_HOME) supervisor units; keep in sync with
// supervisorSystemdServiceName.
const supervisorSystemdUnitPrefix = "gascity-supervisor-"

// reportStaleIsolatedSupervisorServices names, on stderr, the isolated-home
// supervisor services of the active platform whose GC_HOME no longer
// exists. It changes nothing.
func reportStaleIsolatedSupervisorServices(stderr io.Writer) {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return
	}
	// Only suffixed names match: the default service, without a suffix, is
	// the user's real supervisor.
	switch supervisorRuntimeGOOS {
	case "darwin":
		reportStaleSupervisorServiceFiles(stderr, filepath.Join(home, "Library", "LaunchAgents"),
			defaultSupervisorLaunchdLabel+".", ".plist", supervisorLaunchdPlistPath(),
			func(name string) string {
				return "launchctl bootout " + supervisorLaunchdServiceTarget(strings.TrimSuffix(name, ".plist"))
			})
	case "linux":
		reportStaleSupervisorServiceFiles(stderr, filepath.Join(home, ".local", "share", "systemd", "user"),
			supervisorSystemdUnitPrefix, ".service", supervisorSystemdServicePath(),
			func(name string) string { return "systemctl --user disable --now " + name })
	}
}

// reportStaleSupervisorServiceFiles names each service file in dir, other
// than ownPath, whose GC_HOME is gone. stopCommand returns the command that
// stops the service of a file name.
func reportStaleSupervisorServiceFiles(stderr io.Writer, dir, prefix, suffix, ownPath string, stopCommand func(name string) string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		// Missing or unreadable service dir: nothing to name.
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		// Cut one after the other: the default service's name both starts with
		// the prefix and ends with the suffix, sharing the dot.
		rest, prefixed := strings.CutPrefix(name, prefix)
		if entry.IsDir() || !prefixed || !strings.HasSuffix(rest, suffix) {
			continue
		}
		path := filepath.Join(dir, name)
		if samePath(path, ownPath) {
			continue
		}
		// legacySupervisorHome parses GC_HOME out of any gc-rendered
		// service file, not only the legacy-labeled one.
		gcHome, ok := legacySupervisorHome(path)
		if !ok || !supervisorServiceGCHomeMissing(gcHome) {
			continue
		}
		fmt.Fprintf(stderr, "gc supervisor: service %s was installed for GC_HOME %s, which does not exist; gc leaves it alone. If it is a leftover, remove it: %s; rm %s\n", //nolint:errcheck // best-effort stderr
			strings.TrimSuffix(name, ".plist"), gcHome, stopCommand(name), shellquote.Quote(path))
	}
}

// supervisorServiceGCHomeMissing reports whether a service file's
// GC_HOME is definitively gone. Only a clean not-exist counts:
// empty values, permission errors, and transient failures leave the
// service unnamed.
func supervisorServiceGCHomeMissing(gcHome string) bool {
	if strings.TrimSpace(gcHome) == "" {
		return false
	}
	_, err := os.Stat(gcHome)
	return errors.Is(err, os.ErrNotExist)
}
