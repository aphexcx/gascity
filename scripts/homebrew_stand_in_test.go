package scripts_test

import (
	"log"
	"os"
	"path/filepath"
	"testing"
)

// hostPath is the PATH this process was started with.
var hostPath = os.Getenv("PATH")

// TestMain puts the stand-in for Homebrew first on PATH. Every fixture builds
// its own PATH from this one, so what it starts finds the stand-in before the
// host's brew. A test that needs the host's brew asks for hostPath.
func TestMain(m *testing.M) {
	binDir, err := filepath.Abs("testdata/homebrew/bin")
	if err != nil {
		log.Fatalf("locate the stand-in for Homebrew: %v", err)
	}
	if err := os.Setenv("PATH", binDir+string(os.PathListSeparator)+hostPath); err != nil {
		log.Fatalf("put the stand-in for Homebrew on PATH: %v", err)
	}
	os.Exit(m.Run())
}

// The Makefile and the shard runners each ask Homebrew for ICU on a Mac. Both
// must get the stand-in's answer under a HOME that no brew has seen.
func TestICULookupsAskTheStandInHomebrew(t *testing.T) {
	prefix := filepath.Join(repoRoot(t), "scripts/testdata/homebrew/opt/icu4c")
	binDir := t.TempDir()
	standInMac(t, binDir)
	for name, tc := range map[string]struct {
		command []string
		want    string
	}{
		"Makefile":      {[]string{"make", "-s", "--no-print-directory", "print-cgo-env"}, "ICU_PREFIX=" + prefix + "\n"},
		"shard runners": {[]string{"bash", "-euc", `. scripts/lib/common.sh; configure_cgo_platform_paths; echo "$cgo_cppflags"`}, "-I" + prefix + "/include\n"},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := testCommand(tc.command[0], tc.command[1:]...)
			cmd.Dir = repoRoot(t)
			cmd.Env = replaceScriptEnv(filteredMakefileCGOTestEnv(t), "PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %v\n%s", tc.command, err, out)
			}
			assertContains(t, string(out), tc.want)
		})
	}
}
