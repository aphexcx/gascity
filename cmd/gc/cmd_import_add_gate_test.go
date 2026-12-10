package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/packman"
)

// The gate tests drive `gc import add` against throwaway cities on disk. Every
// path, GC_HOME included, lives under t.TempDir(), so no clone reaches a shared
// pack cache. They pin the add's contract: it loads the city as the city's own
// reload would before it writes anything, writes nothing when that load fails
// (or, with --no-new-warnings, adds a warning), holds one lock per city, and
// ends with one fixed result.

// Exit codes of `gc import add`, one per result word.
const (
	gateExitInstalled         = 0
	gateExitFailed            = 1
	gateExitAlreadyInstalled  = 2
	gateExitNameTaken         = 3
	gateExitDoesNotLoad       = 4
	gateExitChangesOtherPacks = 5
	gateExitFetchFailed       = 6
	gateExitBusy              = 7
)

// gateConfigFiles are the files an add may write. The comparison is limited to
// them: builtin readiness may write under .gc/ for reasons of its own.
var gateConfigFiles = []string{"city.toml", "pack.toml", "packs.lock", filepath.Join(".gc", "site.toml")}

type gateFixture struct {
	t     *testing.T
	root  string
	city  string
	packs string
}

func newGateFixture(t *testing.T) *gateFixture {
	t.Helper()
	clearGCEnv(t)
	root := t.TempDir()
	f := &gateFixture{t: t, root: root, city: filepath.Join(root, "city"), packs: filepath.Join(root, "packs")}
	f.write(filepath.Join(f.city, "city.toml"), "[workspace]\n")
	f.write(filepath.Join(f.city, ".gc", "site.toml"), "workspace_name = \"gate\"\n")
	f.write(filepath.Join(f.city, "pack.toml"), "[pack]\nname = \"gate\"\nschema = 2\n")
	return f
}

func (f *gateFixture) write(path, content string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// localPack writes a plain-directory pack (no git, so the add stores a plain
// path with no lock entry) and returns its directory.
func (f *gateFixture) localPack(name string, files map[string]string) string {
	f.t.Helper()
	dir := filepath.Join(f.packs, name)
	if _, ok := files["pack.toml"]; !ok {
		f.write(filepath.Join(dir, "pack.toml"), fmt.Sprintf("[pack]\nname = %q\nschema = 2\n", name))
	}
	for rel, content := range files {
		f.write(filepath.Join(dir, rel), content)
	}
	return dir
}

// gitPack commits files into a fresh repository tagged v1.0.0 and returns a
// file:// source for its bare clone plus the commit.
func (f *gateFixture) gitPack(name string, files map[string]string) (string, string) {
	f.t.Helper()
	work := filepath.Join(f.root, "git-work", name)
	bare := filepath.Join(f.root, "git", name+".git")
	mustGitImport(f.t, "", "init", work)
	if _, ok := files["pack.toml"]; !ok {
		f.write(filepath.Join(work, "pack.toml"), fmt.Sprintf("[pack]\nname = %q\nschema = 2\n", name))
	}
	for rel, content := range files {
		f.write(filepath.Join(work, rel), content)
	}
	mustGitImport(f.t, work, "add", "-A")
	mustGitImport(f.t, work, "commit", "-m", "initial")
	mustGitImport(f.t, work, "tag", "-a", "v1.0.0", "-m", "release v1.0.0")
	mustGitImport(f.t, "", "clone", "--bare", work, bare)
	return "file://" + bare, gitOutputImport(f.t, work, "rev-parse", "HEAD")
}

// gateSnapshot holds the config files' bytes; a nil entry means absent.
type gateSnapshot map[string][]byte

func (f *gateFixture) snapshot() gateSnapshot {
	f.t.Helper()
	snap := gateSnapshot{}
	for _, rel := range gateConfigFiles {
		data, err := os.ReadFile(filepath.Join(f.city, rel))
		switch {
		case err == nil:
			snap[rel] = data
		case errors.Is(err, os.ErrNotExist):
			snap[rel] = nil
		default:
			f.t.Fatalf("reading %s: %v", rel, err)
		}
	}
	return snap
}

func (f *gateFixture) assertUnchanged(before gateSnapshot) {
	f.t.Helper()
	after := f.snapshot()
	for _, rel := range gateConfigFiles {
		if !bytes.Equal(before[rel], after[rel]) || (before[rel] == nil) != (after[rel] == nil) {
			f.t.Errorf("%s changed:\n--- before ---\n%s\n--- after ---\n%s", rel, before[rel], after[rel])
		}
	}
}

func (f *gateFixture) readImports() map[string]config.Import {
	f.t.Helper()
	cfg, err := config.Load(fsys.OSFS{}, filepath.Join(f.city, "pack.toml"))
	if err != nil {
		f.t.Fatalf("Load(pack.toml): %v", err)
	}
	return cfg.Imports
}

func (f *gateFixture) readLock() *packman.Lockfile {
	f.t.Helper()
	lock, err := packman.ReadLockfile(fsys.OSFS{}, f.city)
	if err != nil {
		f.t.Fatalf("ReadLockfile: %v", err)
	}
	return lock
}

type gateRun struct {
	code   int
	stdout string
	stderr string
}

// add runs `gc import add <args>` against the fixture city through the cobra
// command, as the CLI does.
func (f *gateFixture) add(args ...string) gateRun {
	f.t.Helper()
	return f.importCmd(append([]string{"add"}, args...)...)
}

func (f *gateFixture) importCmd(args ...string) gateRun {
	f.t.Helper()
	prevCity, prevRig := cityFlag, rigFlag
	cityFlag, rigFlag = f.city, ""
	defer func() { cityFlag, rigFlag = prevCity, prevRig }()
	var stdout, stderr bytes.Buffer
	cmd := newImportCmd(&stdout, &stderr)
	// As under the root command: no usage text or cobra error line on a
	// failing exit, so stdout carries only what the command prints.
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return gateRun{code: commandExitCode(err), stdout: stdout.String(), stderr: stderr.String()}
}

func (r gateRun) String() string {
	return fmt.Sprintf("exit=%d\nstdout=%s\nstderr=%s", r.code, r.stdout, r.stderr)
}

func requireGateExit(t *testing.T, r gateRun, want int) {
	t.Helper()
	if r.code != want {
		t.Fatalf("gc import add exit = %d, want %d\n%s", r.code, want, r)
	}
}

// gateJSON is the --json line of `gc import add`.
type gateJSON struct {
	SchemaVersion string `json:"schema_version"`
	OK            bool   `json:"ok"`
	Result        string `json:"result"`
	Name          string `json:"name"`
	Error         *struct {
		Code     string `json:"code"`
		Message  string `json:"message"`
		ExitCode int    `json:"exit_code"`
	} `json:"error"`
}

func parseGateJSON(t *testing.T, r gateRun) gateJSON {
	t.Helper()
	var out gateJSON
	if err := json.Unmarshal([]byte(strings.TrimSpace(r.stdout)), &out); err != nil {
		t.Fatalf("--json stdout is not one JSON object: %v\n%s", err, r)
	}
	return out
}

// serviceTOML declares a service named "svc"; two packs that both carry it
// collide on the name.
func serviceTOML() string {
	return "[[service]]\nname = \"svc\"\nkind = \"proxy_process\"\n\n[service.process]\ncommand = [\"true\"]\n"
}

// ── TESTS 1: a pack that does not load beside the city's other packs ────────

func TestImportAddGateRefusesPackWhoseLoadFails(t *testing.T) {
	f := newGateFixture(t)
	svcA, _ := f.gitPack("svca", map[string]string{
		"pack.toml": "[pack]\nname = \"svca\"\nschema = 2\n\n" + serviceTOML(),
	})
	requireGateExit(t, f.add(svcA, "--version", "^1.0"), gateExitInstalled)
	svcB := f.localPack("svcb", map[string]string{
		"pack.toml": "[pack]\nname = \"svcb\"\nschema = 2\n\n" + serviceTOML(),
	})

	before := f.snapshot()
	if before["packs.lock"] == nil {
		t.Fatal("fixture: packs.lock missing after the first add")
	}
	r := f.add(svcB)
	requireGateExit(t, r, gateExitDoesNotLoad)
	f.assertUnchanged(before)
}

func TestImportAddGateRigScopedRefusalLeavesSiteTomlUnchanged(t *testing.T) {
	f := newGateFixture(t)
	f.write(filepath.Join(f.city, "city.toml"), "[workspace]\n\n[[rigs]]\nname = \"r\"\n")
	f.write(filepath.Join(f.city, ".gc", "site.toml"), "workspace_name = \"gate\"\n\n[[rig]]\nname = \"r\"\npath = \"./r\"\n")
	if err := os.MkdirAll(filepath.Join(f.city, "r"), 0o755); err != nil {
		t.Fatal(err)
	}
	bad := f.localPack("baddur", map[string]string{
		"agents/w/agent.toml": "start_command = \"true\"\nidle_timeout = \"nonsense\"\n",
	})

	before := f.snapshot()
	prevRig := rigFlag
	t.Cleanup(func() { rigFlag = prevRig })
	prevCity := cityFlag
	cityFlag = f.city
	rigFlag = "r"
	var stdout, stderr bytes.Buffer
	cmd := newImportCmd(&stdout, &stderr)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs([]string{"add", bad})
	err := cmd.Execute()
	cityFlag = prevCity
	r := gateRun{code: commandExitCode(err), stdout: stdout.String(), stderr: stderr.String()}
	requireGateExit(t, r, gateExitDoesNotLoad)
	f.assertUnchanged(before)
}

// ── TESTS 2: the same load as the city (bundled builtin packs included) ─────

func TestImportAddGateRefusesPackCollidingWithBundledBuiltinPack(t *testing.T) {
	f := newGateFixture(t)
	writeBuiltinImportsFixture(t, f.city, "core")
	collide := f.localPack("collide", map[string]string{
		"pack.toml": "[pack]\nname = \"collide\"\nschema = 1\n\n[[agent]]\nname = \"control-dispatcher\"\nstart_command = \"true\"\n",
	})

	before := f.snapshot()
	r := f.add(collide)
	requireGateExit(t, r, gateExitDoesNotLoad)
	f.assertUnchanged(before)
}

// ── TESTS 3: a new non-fatal warning refuses behind --no-new-warnings ───────

func idleSleepPack(f *gateFixture) string {
	return f.localPack("idle", map[string]string{
		"agents/w/agent.toml": "start_command = \"true\"\nidle_timeout = \"5m\"\nsleep_after_idle = \"10m\"\n",
	})
}

func TestImportAddGateNewNonFatalWarningRefusesWithFlag(t *testing.T) {
	f := newGateFixture(t)
	idle := idleSleepPack(f)
	before := f.snapshot()
	r := f.add(idle, "--no-new-warnings")
	requireGateExit(t, r, gateExitDoesNotLoad)
	f.assertUnchanged(before)
}

func TestImportAddGateNewNonFatalWarningInstallsWithoutFlag(t *testing.T) {
	f := newGateFixture(t)
	idle := idleSleepPack(f)
	requireGateExit(t, f.add(idle), gateExitInstalled)
	if _, ok := f.readImports()["idle"]; !ok {
		t.Fatalf("imports = %#v, want idle", f.readImports())
	}
}

func TestImportAddGateFatalKindWarningRefusesWithAndWithoutFlag(t *testing.T) {
	for _, flags := range [][]string{nil, {"--no-new-warnings"}} {
		t.Run(strings.Join(append([]string{"flags"}, flags...), " "), func(t *testing.T) {
			f := newGateFixture(t)
			bad := f.localPack("baddur", map[string]string{
				"agents/w/agent.toml": "start_command = \"true\"\nidle_timeout = \"nonsense\"\n",
			})
			before := f.snapshot()
			r := f.add(append([]string{bad}, flags...)...)
			requireGateExit(t, r, gateExitDoesNotLoad)
			f.assertUnchanged(before)
		})
	}
}

// ── TESTS 4: an old warning does not hide behind a clean pack ───────────────

func TestImportAddGateCityWithWarningTakesCleanPackUnderFlag(t *testing.T) {
	f := newGateFixture(t)
	idle := idleSleepPack(f)
	requireGateExit(t, f.add(idle), gateExitInstalled)
	clean := f.localPack("clean", nil)
	r := f.add(clean, "--no-new-warnings")
	requireGateExit(t, r, gateExitInstalled)
	if _, ok := f.readImports()["clean"]; !ok {
		t.Fatalf("imports = %#v, want clean", f.readImports())
	}
}

// ── TESTS 5: no other pack changes ──────────────────────────────────────────

func TestImportAddGateRefusesWhenRebuildDropsAnotherLockEntry(t *testing.T) {
	f := newGateFixture(t)
	first, _ := f.gitPack("first", nil)
	requireGateExit(t, f.add(first, "--version", "^1.0"), gateExitInstalled)
	stale := "[packs.\"file:///nowhere/stale.git\"]\nversion = \"1.0.0\"\ncommit = \"0123456789abcdef0123456789abcdef01234567\"\nfetched = \"2026-01-01T00:00:00Z\"\n"
	lockPath := filepath.Join(f.city, "packs.lock")
	data, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	f.write(lockPath, string(data)+"\n"+stale)
	second := f.localPack("second", nil)

	before := f.snapshot()
	r := f.add(second)
	requireGateExit(t, r, gateExitChangesOtherPacks)
	f.assertUnchanged(before)
}

func TestImportAddGateRefusesWhenRebuildRepinsAnotherPack(t *testing.T) {
	f := newGateFixture(t)
	first, _ := f.gitPack("first", nil)
	requireGateExit(t, f.add(first, "--version", "^1.0"), gateExitInstalled)
	// Release v2 of the first pack and widen its declared constraint by hand:
	// packs.lock still pins v1, so the add's lock rebuild would re-resolve it.
	work := filepath.Join(f.root, "git-work", "first")
	f.write(filepath.Join(work, "README.md"), "v2\n")
	mustGitImport(t, work, "add", "-A")
	mustGitImport(t, work, "commit", "-m", "v2")
	mustGitImport(t, work, "tag", "-a", "v2.0.0", "-m", "release v2.0.0")
	mustGitImport(t, work, "push", filepath.Join(f.root, "git", "first.git"), "HEAD:master", "--tags")
	packToml := filepath.Join(f.city, "pack.toml")
	data, err := os.ReadFile(packToml)
	if err != nil {
		t.Fatal(err)
	}
	f.write(packToml, strings.Replace(string(data), `version = "^1.0"`, `version = "^2.0"`, 1))
	second := f.localPack("second", nil)

	before := f.snapshot()
	r := f.add(second)
	requireGateExit(t, r, gateExitChangesOtherPacks)
	f.assertUnchanged(before)
}

// ── TESTS 6 and 12: one at a time ────────────────────────────────────────────

// holdingFS passes every call to the OS file system, except that the first
// ReadFile of holdPath reads the file, then signals reached and waits for
// release before returning what it read: the caller resumes with what was on
// disk when it read, as a slow process would.
type holdingFS struct {
	fsys.OSFS
	holdPath string
	once     sync.Once
	reached  chan struct{}
	release  chan struct{}
}

func newHoldingFS(holdPath string) *holdingFS {
	return &holdingFS{holdPath: holdPath, reached: make(chan struct{}), release: make(chan struct{})}
}

func (h *holdingFS) ReadFile(name string) ([]byte, error) {
	data, err := os.ReadFile(name)
	if gateSamePath(name, h.holdPath) {
		h.once.Do(func() {
			close(h.reached)
			<-h.release
		})
	}
	return data, err
}

// observingFS signals the first time holdPath is read.
type observingFS struct {
	fsys.OSFS
	path string
	once sync.Once
	read chan struct{}
}

func (o *observingFS) ReadFile(name string) ([]byte, error) {
	if gateSamePath(name, o.path) {
		o.once.Do(func() { close(o.read) })
	}
	return os.ReadFile(name)
}

func TestImportAddGateConcurrentAddsKeepBothImportsAndLockEntries(t *testing.T) {
	f := newGateFixture(t)
	alpha, _ := f.gitPack("alpha", nil)
	beta, _ := f.gitPack("beta", nil)
	packToml := filepath.Join(f.city, "pack.toml")

	held := newHoldingFS(packToml)
	var firstCode, secondCode int
	var firstErr, secondErr bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		firstCode = doImportAdd(held, f.city, alpha, "", "^1.0", &bytes.Buffer{}, &firstErr)
	}()
	<-held.reached

	second := &observingFS{path: packToml, read: make(chan struct{})}
	secondDone := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(secondDone)
		secondCode = doImportAdd(second, f.city, beta, "", "^1.0", &bytes.Buffer{}, &secondErr)
	}()
	// Without a city lock the second add reads the table at once and runs to
	// completion while the first is held. With one, it waits for the first.
	select {
	case <-second.read:
		<-secondDone
	case <-time.After(time.Second):
	}
	close(held.release)
	wg.Wait()

	if firstCode != gateExitInstalled {
		t.Fatalf("first add exit = %d, stderr=%s", firstCode, firstErr.String())
	}
	if secondCode == gateExitBusy {
		return
	}
	if secondCode != gateExitInstalled {
		t.Fatalf("second add exit = %d, stderr=%s", secondCode, secondErr.String())
	}
	imports := f.readImports()
	lock := f.readLock()
	for _, want := range []struct{ name, source string }{{"alpha", alpha}, {"beta", beta}} {
		if _, ok := imports[want.name]; !ok {
			t.Errorf("pack.toml lost import %q: %#v", want.name, imports)
		}
		if _, ok := lock.Packs[want.source]; !ok {
			t.Errorf("packs.lock lost entry %q: %#v", want.source, lock.Packs)
		}
	}
}

func TestImportRemoveAndAddAtOnceLoseNeitherChange(t *testing.T) {
	f := newGateFixture(t)
	alpha, _ := f.gitPack("alpha", nil)
	beta, _ := f.gitPack("beta", nil)
	requireGateExit(t, f.add(alpha, "--version", "^1.0"), gateExitInstalled)
	packToml := filepath.Join(f.city, "pack.toml")

	held := newHoldingFS(packToml)
	var removeCode, addCode int
	var removeErr, addErr bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		removeCode = doImportRemove(held, f.city, "alpha", &bytes.Buffer{}, &removeErr)
	}()
	<-held.reached

	adder := &observingFS{path: packToml, read: make(chan struct{})}
	addDone := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(addDone)
		addCode = doImportAdd(adder, f.city, beta, "", "^1.0", &bytes.Buffer{}, &addErr)
	}()
	select {
	case <-adder.read:
		<-addDone
	case <-time.After(time.Second):
	}
	close(held.release)
	wg.Wait()

	if removeCode != 0 {
		t.Fatalf("remove exit = %d, stderr=%s", removeCode, removeErr.String())
	}
	if addCode != gateExitInstalled {
		t.Fatalf("add exit = %d, stderr=%s", addCode, addErr.String())
	}
	imports := f.readImports()
	lock := f.readLock()
	if _, ok := imports["alpha"]; ok {
		t.Errorf("pack.toml still has the removed import alpha: %#v", imports)
	}
	if _, ok := lock.Packs[alpha]; ok {
		t.Errorf("packs.lock still has the removed entry %q", alpha)
	}
	if _, ok := imports["beta"]; !ok {
		t.Errorf("pack.toml lost the added import beta: %#v", imports)
	}
	if _, ok := lock.Packs[beta]; !ok {
		t.Errorf("packs.lock lost the added entry %q: %#v", beta, lock.Packs)
	}
}

// ── TESTS 7: the write order and the put-back ───────────────────────────────

// failingRenameFS fails the atomic rename that would land a file at target.
type failingRenameFS struct {
	fsys.OSFS
	target string
}

func (f failingRenameFS) Rename(oldpath, newpath string) error {
	if gateSamePath(newpath, f.target) {
		return fmt.Errorf("injected rename failure for %s", newpath)
	}
	return os.Rename(oldpath, newpath)
}

// gateSamePath compares two file paths after resolving their directories, so a
// writer that resolves symlinks first (pack.toml may be a link; macOS /var is
// one) still matches.
func gateSamePath(a, b string) bool {
	resolve := func(p string) string {
		dir, err := filepath.EvalSymlinks(filepath.Dir(p))
		if err != nil {
			return filepath.Clean(p)
		}
		return filepath.Join(dir, filepath.Base(p))
	}
	return resolve(a) == resolve(b)
}

func TestImportAddGateFailedWriteLeavesEveryFileAsBefore(t *testing.T) {
	for _, target := range []string{"pack.toml", "packs.lock"} {
		t.Run(target, func(t *testing.T) {
			f := newGateFixture(t)
			first, _ := f.gitPack("first", nil)
			requireGateExit(t, f.add(first, "--version", "^1.0"), gateExitInstalled)
			second, _ := f.gitPack("second", nil)

			before := f.snapshot()
			var stdout, stderr bytes.Buffer
			code := doImportAdd(failingRenameFS{target: filepath.Join(f.city, target)}, f.city, second, "", "^1.0", &stdout, &stderr)
			if code != gateExitFailed {
				t.Fatalf("exit = %d, want %d (failed); stderr=%s", code, gateExitFailed, stderr.String())
			}
			f.assertUnchanged(before)
		})
	}
}

// A legacy remote include inside an imported pack resolves through packs.lock
// when the lock records its source. Adding that source as an import puts a
// lock entry under the include's feet: between the lock write and the table
// write a watching city would load the include at the new commit. The add
// refuses before it writes when that in-between state loads differently.
func TestImportAddGateRefusesWhenInBetweenStateChangesALegacyInclude(t *testing.T) {
	f := newGateFixture(t)
	work := filepath.Join(f.root, "git-work", "shared")
	bare := filepath.Join(f.root, "git", "shared.git")
	mustGitImport(t, "", "init", work)
	f.write(filepath.Join(work, "pack.toml"), "[pack]\nname = \"shared\"\nschema = 2\n")
	f.write(filepath.Join(work, "sub", "pack.toml"), "[pack]\nname = \"sub\"\nschema = 2\n")
	f.write(filepath.Join(work, "sub", "agents", "w", "agent.toml"), "start_command = \"true\"\n")
	mustGitImport(t, work, "add", "-A")
	mustGitImport(t, work, "commit", "-m", "v1")
	mustGitImport(t, work, "tag", "-a", "v1.0.0", "-m", "v1")
	// v2 gives the included agent a non-fatal warning.
	f.write(filepath.Join(work, "sub", "agents", "w", "agent.toml"), "start_command = \"true\"\nidle_timeout = \"5m\"\nsleep_after_idle = \"10m\"\n")
	mustGitImport(t, work, "add", "-A")
	mustGitImport(t, work, "commit", "-m", "v2")
	mustGitImport(t, work, "tag", "-a", "v2.0.0", "-m", "v2")
	mustGitImport(t, "", "clone", "--bare", work, bare)
	source := "file://" + bare

	host := f.localPack("host", map[string]string{
		"pack.toml": fmt.Sprintf("[pack]\nname = \"host\"\nschema = 2\nincludes = [%q]\n", source+"//sub#v1.0.0"),
	})
	// The legacy include cache has no writer left; seed it with a checkout at
	// v1.0.0 where the loader looks for it (<slug>-<sha256(source)[:6]>).
	sum := sha256.Sum256([]byte(source))
	includeCache := filepath.Join(f.city, citylayout.CacheIncludesRoot, fmt.Sprintf("shared-%x", sum[:6]))
	mustGitImport(t, "", "clone", "--quiet", bare, includeCache)
	mustGitImport(t, includeCache, "checkout", "--quiet", "v1.0.0")
	requireGateExit(t, f.add(host), gateExitInstalled)
	if _, _, err := config.LoadWithIncludes(fsys.OSFS{}, filepath.Join(f.city, "city.toml")); err != nil {
		t.Fatalf("fixture: the city with host does not load: %v", err)
	}

	before := f.snapshot()
	r := f.add(source, "--version", "^2.0")
	requireGateExit(t, r, gateExitChangesOtherPacks)
	f.assertUnchanged(before)
}

// ── TESTS 8: already-installed and name-taken ───────────────────────────────

func TestImportAddGateAlreadyInstalledWritesNothing(t *testing.T) {
	f := newGateFixture(t)
	src, commit := f.gitPack("tools", nil)
	requireGateExit(t, f.add(src, "--version", "sha:"+commit), gateExitInstalled)
	before := f.snapshot()
	r := f.add(src, "--version", "sha:"+commit)
	requireGateExit(t, r, gateExitAlreadyInstalled)
	f.assertUnchanged(before)
}

func TestImportAddGateNameTakenWritesNothing(t *testing.T) {
	f := newGateFixture(t)
	src, commit := f.gitPack("tools", nil)
	other, _ := f.gitPack("other", nil)
	requireGateExit(t, f.add(src, "--version", "sha:"+commit), gateExitInstalled)

	// Another source under the same name.
	before := f.snapshot()
	requireGateExit(t, f.add(other, "--name", "tools", "--version", "^1.0"), gateExitNameTaken)
	f.assertUnchanged(before)

	// The same source at another commit under the same name.
	work := filepath.Join(f.root, "git-work", "tools")
	f.write(filepath.Join(work, "README.md"), "next\n")
	mustGitImport(t, work, "add", "-A")
	mustGitImport(t, work, "commit", "-m", "next")
	mustGitImport(t, work, "push", filepath.Join(f.root, "git", "tools.git"), "HEAD:master")
	next := gitOutputImport(t, work, "rev-parse", "HEAD")
	requireGateExit(t, f.add(src, "--version", "sha:"+next), gateExitNameTaken)
	f.assertUnchanged(before)
}

// ── TESTS 9: exit codes, the --json line, the failure envelope ──────────────

func TestImportAddGateJSONSuccessLineValidatesAgainstSchema(t *testing.T) {
	f := newGateFixture(t)
	src, commit := f.gitPack("tools", nil)
	r := f.add(src, "--version", "sha:"+commit, "--json")
	requireGateExit(t, r, gateExitInstalled)
	validateJSONAgainstResultSchema(t, []string{"import", "add"}, []byte(strings.TrimSpace(r.stdout)))
	out := parseGateJSON(t, r)
	if !out.OK || out.Result != "installed" || out.Name != "tools" {
		t.Fatalf("success line = %+v", out)
	}

	r = f.add(src, "--version", "sha:"+commit, "--json")
	requireGateExit(t, r, gateExitAlreadyInstalled)
	validateJSONAgainstResultSchema(t, []string{"import", "add"}, []byte(strings.TrimSpace(r.stdout)))
	out = parseGateJSON(t, r)
	if !out.OK || out.Result != "already-installed" {
		t.Fatalf("already-installed line = %+v", out)
	}
}

func TestImportAddGateJSONFailureEnvelopes(t *testing.T) {
	tests := []struct {
		word  string
		code  int
		setup func(f *gateFixture) []string
	}{
		{
			word: "failed",
			code: gateExitFailed,
			setup: func(f *gateFixture) []string {
				return []string{filepath.Join(f.packs, "missing")}
			},
		},
		{
			word: "name-taken",
			code: gateExitNameTaken,
			setup: func(f *gateFixture) []string {
				src, commit := f.gitPack("tools", nil)
				other, _ := f.gitPack("other", nil)
				requireGateExit(f.t, f.add(src, "--version", "sha:"+commit), gateExitInstalled)
				return []string{other, "--name", "tools", "--version", "^1.0"}
			},
		},
		{
			word: "does-not-load",
			code: gateExitDoesNotLoad,
			setup: func(f *gateFixture) []string {
				return []string{f.localPack("baddur", map[string]string{
					"agents/w/agent.toml": "start_command = \"true\"\nidle_timeout = \"nonsense\"\n",
				})}
			},
		},
		{
			word: "changes-other-packs",
			code: gateExitChangesOtherPacks,
			setup: func(f *gateFixture) []string {
				f.write(filepath.Join(f.city, "packs.lock"), "schema = 1\n\n[packs.\"file:///nowhere/stale.git\"]\nversion = \"1.0.0\"\ncommit = \"0123456789abcdef0123456789abcdef01234567\"\nfetched = \"2026-01-01T00:00:00Z\"\n")
				return []string{f.localPack("clean", nil)}
			},
		},
		{
			word: "fetch-failed",
			code: gateExitFetchFailed,
			setup: func(f *gateFixture) []string {
				return []string{"file://" + filepath.Join(f.root, "git", "absent.git"), "--version", "^1.0"}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.word, func(t *testing.T) {
			f := newGateFixture(t)
			args := tc.setup(f)
			before := f.snapshot()
			r := f.add(append(args, "--json")...)
			requireGateExit(t, r, tc.code)
			out := parseGateJSON(t, r)
			if out.OK || out.Error == nil {
				t.Fatalf("failure line = %+v\n%s", out, r)
			}
			if out.Error.Code != tc.word || out.Error.ExitCode != tc.code {
				t.Fatalf("error = %+v, want code %q exit %d", *out.Error, tc.word, tc.code)
			}
			if out.Error.Message == "" {
				t.Fatalf("error.message is empty")
			}
			// The envelope carries a fixed text per word, never gc's own words:
			// no path, no source, no line of the stderr explanation.
			for _, leak := range []string{f.root, f.city, "gc import add"} {
				if strings.Contains(out.Error.Message, leak) {
					t.Fatalf("error.message %q carries gc's own text %q", out.Error.Message, leak)
				}
			}
			for _, line := range strings.Split(strings.TrimSpace(r.stderr), "\n") {
				if line != "" && strings.Contains(out.Error.Message, line) {
					t.Fatalf("error.message %q repeats stderr line %q", out.Error.Message, line)
				}
			}
			if strings.TrimSpace(r.stderr) == "" {
				t.Fatalf("stderr is empty; gc's own explanation belongs there")
			}
			f.assertUnchanged(before)
		})
	}
}

// ── TESTS 11: a configuration the reload refuses, the add refuses ───────────

func TestImportAddGateRefusesWhatTheReloadRefuses(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
	}{
		{name: "agents", files: map[string]string{"agents/w/agent.toml": "start_command = \"true\"\nscope = \"bogus\"\n"}},
		{name: "services", files: map[string]string{"pack.toml": "[pack]\nname = \"p\"\nschema = 2\n\n[[service]]\nname = \"svc\"\nkind = \"bogus\"\n"}},
		{name: "service-runtime", files: map[string]string{"pack.toml": "[pack]\nname = \"p\"\nschema = 2\n\n[[service]]\nname = \"svc\"\nkind = \"workflow\"\n\n[service.workflow]\ncontract = \"no-such-contract\"\n"}},
		{name: "webhooks", files: map[string]string{"pack.toml": "[pack]\nname = \"p\"\nschema = 2\n\n[[webhook]]\nname = \"bad name!\"\n"}},
		{name: "pack-runtimes", files: map[string]string{"pack.toml": "[pack]\nname = \"p\"\nschema = 2\n\n[runtimes.tmux]\ncommand = \"true\"\n"}},
		{name: "strict-warnings", files: map[string]string{"agents/w/agent.toml": "start_command = \"true\"\nidle_timeout = \"nonsense\"\n"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// The reload's half: the city with the pack already imported.
			reloaded := newGateFixture(t)
			pack := reloaded.localPack("p", tc.files)
			reloaded.write(filepath.Join(reloaded.city, "pack.toml"), fmt.Sprintf("[pack]\nname = \"gate\"\nschema = 2\n\n[imports.p]\nsource = %q\n", pack))
			prevStrict := strictMode
			strictMode = true
			_, err := tryReloadConfig(filepath.Join(reloaded.city, "city.toml"), "gate", reloaded.city)
			strictMode = prevStrict
			if err == nil {
				t.Fatalf("fixture: the reload accepts the %s fixture", tc.name)
			}

			// The add's half: the same pack added to a city that loads.
			f := newGateFixture(t)
			pack = f.localPack("p", tc.files)
			before := f.snapshot()
			r := f.add(pack)
			requireGateExit(t, r, gateExitDoesNotLoad)
			f.assertUnchanged(before)
		})
	}
}

// installed is final: the add checks the caches its packs.lock names before
// it writes, and the import command's after-run cache check does not run for
// it. Here the pre-write check is stubbed to pass a lock whose cache the real
// check refuses, so an after-run check would turn installed into exit 1 after
// the result was printed.
func TestImportAddInstalledIsFinalWithNoAfterRunCacheCheck(t *testing.T) {
	f := newGateFixture(t)
	const (
		source = "https://example.invalid/damaged.git"
		commit = "0123456789abcdef0123456789abcdef01234567"
	)
	f.write(filepath.Join(f.city, "pack.toml"), fmt.Sprintf("[pack]\nname = \"gate\"\nschema = 2\n\n[imports.damaged]\nsource = %q\nversion = \"^1.0\"\n", source))
	f.write(filepath.Join(f.city, "packs.lock"), fmt.Sprintf("schema = 1\n\n[packs.%q]\nversion = \"1.0.0\"\ncommit = %q\n", source, commit))
	cacheRoot, err := config.GlobalRepoCacheRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cacheRoot, config.RepoCacheKey(source, commit)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := config.ValidatePresentRemoteCaches(f.city); err == nil {
		t.Fatal("fixture: the real cache check accepts the damaged checkout")
	}

	prevSync, prevLoad, prevCaches := syncImports, loadImportAddCity, validateImportAddCaches
	t.Cleanup(func() { syncImports, loadImportAddCity, validateImportAddCaches = prevSync, prevLoad, prevCaches })
	syncImports = func(cityRoot string, _ map[string]config.Import, _ packman.InstallMode) (*packman.Lockfile, error) {
		return packman.ReadLockfile(fsys.OSFS{}, cityRoot)
	}
	loadImportAddCity = func(fsys.FS, string) (*config.City, []string, error) {
		cfg := &config.City{}
		cfg.Workspace.Name = "gate"
		return cfg, nil, nil
	}
	validateImportAddCaches = func(fsys.FS, string) error { return nil }

	r := f.add(f.localPack("clean", nil))
	requireGateExit(t, r, gateExitInstalled)
	if !strings.Contains(r.stdout, "Added import \"clean\"") {
		t.Fatalf("stdout does not report the install:\n%s", r)
	}
	if strings.TrimSpace(r.stderr) != "" {
		t.Fatalf("stderr after an install = %q, want nothing", r.stderr)
	}
}
