package main

import (
	"os"
	"path/filepath"
	"testing"
)

// newRootWatchFixture is a watched city whose root holds each kind of file the
// loader reads there, and a local pack.
func newRootWatchFixture(t *testing.T) *cityWatch {
	t.Helper()
	f := newGateFixture(t)
	f.write(filepath.Join(f.city, "city.toml"), "include = [\"extra.toml\"]\n\n[workspace]\n")
	f.write(filepath.Join(f.city, "extra.toml"), "[providers.fixture]\ncommand = \"true\"\n")
	f.write(filepath.Join(f.city, "pack.toml"), "[pack]\nname = \"gate\"\nschema = 2\n\n[imports.local]\nsource = \"./local\"\n")
	f.write(filepath.Join(f.city, "packs.lock"), "schema = 1\n")
	f.write(filepath.Join(f.city, "local", "pack.toml"), "[pack]\nname = \"local\"\nschema = 2\n")
	f.write(filepath.Join(f.city, "local", "agents", "w", "agent.toml"), "start_command = \"true\"\n")
	f.write(filepath.Join(f.city, "agents", "a", "agent.toml"), "start_command = \"true\"\n")
	f.write(filepath.Join(f.city, "notes.jsonl"), "{}\n")
	return startWatch(f)
}

func TestConfigWatcherReloadsForConfigFilesInTheCityRoot(t *testing.T) {
	f := newRootWatchFixture(t)
	for _, rel := range []string{
		"city.toml", "extra.toml", "pack.toml", "packs.lock",
		"agents/a/agent.toml", "local/pack.toml", "local/agents/w/agent.toml",
	} {
		f.requireReload(filepath.Join(f.city, rel))
	}

	// An editor or gc itself writes a new file and moves it over the old one.
	tmp := filepath.Join(f.city, ".city.toml.new")
	f.requireReloadAfter("a new city.toml moved over the old one", func() {
		f.write(tmp, "include = [\"extra.toml\"]\n\n[workspace]\n# moved in\n")
		if err := os.Rename(tmp, filepath.Join(f.city, "city.toml")); err != nil {
			t.Fatal(err)
		}
	})
	f.requireReloadAfter("the removal of a fragment", func() {
		if err := os.Remove(filepath.Join(f.city, "extra.toml")); err != nil {
			t.Fatal(err)
		}
	})
}

// Tools and people keep files of their own beside city.toml: logs, notes,
// copies of an older configuration. The loader reads none of them.
func TestConfigWatcherIgnoresOtherFilesInTheCityRoot(t *testing.T) {
	f := newRootWatchFixture(t)
	f.write(filepath.Join(f.city, "notes.jsonl"), "{}\n{}\n")
	f.requireNoReload("a write to a file that is no configuration")
	f.write(filepath.Join(f.city, "city.toml.bak"), "[workspace]\n")
	f.requireNoReload("a copy of city.toml beside it")
	f.write(filepath.Join(f.city, "scratch", "file"), "x\n")
	f.requireNoReload("a new folder that holds no configuration")
	if err := os.Remove(filepath.Join(f.city, "notes.jsonl")); err != nil {
		t.Fatal(err)
	}
	f.requireNoReload("the removal of a file that is no configuration")

	f.requireReload(filepath.Join(f.city, "city.toml"))
}

// The loader looks for these also when they are not there yet, so the first
// write of each is a change of the configuration.
func TestConfigWatcherReloadsForConfigThatAppearsInTheCityRoot(t *testing.T) {
	f := newGateFixture(t)
	if err := os.Remove(filepath.Join(f.city, "pack.toml")); err != nil {
		t.Fatal(err)
	}
	w := startWatch(f)
	w.requireReloadAfter("the first pack.toml", func() {
		w.write(filepath.Join(w.city, "pack.toml"), "[pack]\nname = \"gate\"\nschema = 2\n")
	})
	w.requireReloadAfter("the first packs.lock", func() {
		w.write(filepath.Join(w.city, "packs.lock"), "schema = 1\n")
	})
	w.requireReloadAfter("a new agents folder", func() {
		if err := os.Mkdir(filepath.Join(w.city, "agents"), 0o755); err != nil {
			t.Fatal(err)
		}
	})
	w.requireReloadAfter("the first agent in the new folder", func() {
		w.write(filepath.Join(w.city, "agents", "a", "agent.toml"), "start_command = \"true\"\n")
	})
}

// A configuration file can be a link to a file with another name beside it. A
// write goes to that file. On Linux the event carries its name, on a Mac the
// link's.
func TestConfigWatcherFollowsLinkedConfigFilesInTheCityRoot(t *testing.T) {
	f := newGateFixture(t)
	link := filepath.Join(f.city, "pack.toml")
	shared := filepath.Join(f.city, "pack.shared")
	if err := os.Rename(link, shared); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("pack.shared", link); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	startWatch(f).requireReload(shared)
}
