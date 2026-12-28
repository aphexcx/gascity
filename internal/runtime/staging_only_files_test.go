package runtime

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

// WithOnlyFiles stages the named files of every overlay layer, the last one
// winning, and touches nothing else: neither other files and folders nor an entry
// that cannot be copied.
func TestStageSessionWorkDirWithOnlyFiles(t *testing.T) {
	pack, agent, workDir := t.TempDir(), t.TempDir(), t.TempDir()
	hook := filepath.Join(".pi", "extensions", "gc-hooks.js")
	for file, text := range map[string]string{
		filepath.Join(pack, "universal.bin"):                                        "large",
		filepath.Join(pack, "per-provider", "pi", hook):                             "pack",
		filepath.Join(pack, "per-provider", "pi", ".pi", "extensions", "other.js"):  "other",
		filepath.Join(pack, "per-provider", "pi", ".pi", "skills", "note", "it.md"): "skill",
		filepath.Join(agent, "per-provider", "pi", hook):                            "agent",
	} {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, link := range []string{filepath.Join(pack, "gone"), filepath.Join(pack, "per-provider", "pi", "gone")} {
		if err := os.Symlink(filepath.Join(pack, "no-such-file"), link); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{WorkDir: workDir, ProviderName: "pi", PackOverlayDirs: []string{pack}, OverlayDir: agent}

	if err := StageSessionWorkDirWithWarnings(cfg, io.Discard, WithOnlyFiles([]string{hook})); err != nil {
		t.Fatal(err)
	}

	var staged []string
	err := filepath.WalkDir(workDir, func(name string, entry os.DirEntry, err error) error {
		if err == nil && name != workDir {
			rel, _ := filepath.Rel(workDir, name)
			staged = append(staged, rel)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(staged) != 3 || staged[2] != hook {
		t.Errorf("staged %q, want %s and its folders alone", staged, hook)
	}
	if text, err := os.ReadFile(filepath.Join(workDir, hook)); err != nil || string(text) != "agent" {
		t.Errorf("%s = %q, %v, want the last layer's text", hook, text, err)
	}
}
