package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// hookModeFixture is a small repository with the real pre-commit hook. Every
// tool the hook starts is a stand-in that records its call, so a test reads
// which steps ran, and can plant a fault or an edit in any one of them.
type hookModeFixture struct {
	repo, bin, log string
	env            []string
	base           string
}

const (
	hookModeSpec        = "internal/api/openapi.json"
	hookModeWebSettings = "internal/api/dashboardspa/web/frontend/.env" // Ignored, as in the repository.
)

// hookModeDocuments are tracked files that no generator reads, one below each
// folder that also has what a generator reads.
var hookModeDocuments = []string{
	"scripts/coordstore-soak/README.md", "cmd/gc/README.md", "examples/bd/README.md", "internal/supervisor/README.md",
	"internal/api/dashboardspa/web/README.md", "pkg/eventexport/README.md", "schemas/README.md", "docs/reference/schema/index.md",
}

func newHookModeFixture(t *testing.T) *hookModeFixture {
	t.Helper()
	root := repoRoot(t)
	dir := t.TempDir()
	f := &hookModeFixture{
		repo: filepath.Join(dir, "repo"),
		bin:  filepath.Join(dir, "bin"),
		log:  filepath.Join(dir, "calls"),
	}
	for _, path := range []string{f.repo, f.bin, filepath.Join(dir, "home")} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	f.env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, "GIT_") || strings.HasPrefix(entry, "GC_") ||
			strings.HasPrefix(entry, "HOME=") || strings.HasPrefix(entry, "PATH=") ||
			strings.HasPrefix(entry, "MAKE") || strings.HasPrefix(entry, "GOROOT=") ||
			strings.HasPrefix(entry, "GOFLAGS=") || strings.HasPrefix(entry, "GOTOOLCHAIN=")
	})
	f.env = append(f.env,
		"PATH="+f.bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"HOME="+filepath.Join(dir, "home"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid",
		"CALLS="+f.log, "REAL_GO="+realGo, "UNAME=Darwin", "GC_HEAVY_SLOT=none",
		// The fixture's go.mod names a language version, not a toolchain.
		"GOTOOLCHAIN=local",
	)
	// PLANT_AT names a call by a part of its command line; PLANT_DO is the
	// shell code that call then runs.
	const record = `
case "$*" in *fmt-staged-go*) input=$(cat) ;; esac
printf '%s\n' "$name $*" >> "$CALLS"
case "$name $*" in *"${PLANT_AT:-no such call}"*) eval "$PLANT_DO" ;; esac
`
	for _, tool := range []string{"make", "npm", "bd", "bazel"} {
		writeExecutable(t, filepath.Join(f.bin, tool), "#!/usr/bin/env bash\nset -eu\nname="+tool+record)
	}
	writeExecutable(t, filepath.Join(f.bin, "go"),
		"#!/usr/bin/env bash\nset -eu\nname=go\ncase \"$1\" in run | generate | vet) ;; *) exec \"$REAL_GO\" \"$@\" ;; esac"+record)
	writeExecutable(t, filepath.Join(f.bin, "uname"), "#!/bin/sh\necho \"$UNAME\"\n")

	for _, path := range []string{".githooks/pre-commit", ".githooks/lib/beads-chain.sh", "scripts/mac-only-go-files"} {
		body, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(f.repo, path)), 0o755); err != nil {
			t.Fatal(err)
		}
		writeExecutable(t, filepath.Join(f.repo, path), string(body))
	}
	copyHeavySlotFiles(t, f.repo)
	f.write(t, "scripts/lib/go-toolchain.sh", "gc_go_toolchain() { :; }\n")
	f.write(t, "go.mod", "module example.com/fixture\n\ngo 1.23\n")
	for _, path := range []string{
		hookModeSpec, "docs/reference/schema/openapi.json", "docs/reference/schema/openapi.txt",
		"docs/reference/schema/city-schema.json", "docs/reference/schema/city-schema.txt",
		"docs/reference/schema/supervisor-schema.json", "docs/reference/schema/supervisor-schema.txt",
		"docs/reference/config.md", "docs/reference/cli.md",
		"internal/api/dashboardspa/web/shared/src/generated/gc-supervisor-client/client.ts",
		"internal/api/dashboardspa/web/frontend/src/app.ts", "internal/api/dashboardspa/dist/app.js",
		"scripts/check-inventories.py", "scripts/test_check_inventories.py", "scripts/test-integration-shard",
	} {
		f.write(t, path, "baseline\n")
	}
	f.write(t, "internal/api/genclient/client_gen.go", "package genclient\n")
	f.write(t, "internal/supervisor/config.go", "package supervisor\n")
	// What the generators' programs are built from: the hook asks Go for it.
	f.write(t, "cmd/gc/main.go", "package main\n\nimport _ \"example.com/fixture/internal/supervisor\"\n\nfunc main() {}\n")
	for _, program := range []string{"genschema", "genspec", "gen-client"} {
		f.write(t, "cmd/"+program+"/main.go", "package main\n\nfunc main() {}\n")
	}
	f.write(t, "internal/supervisor/units.go", "package supervisor\n\nimport \"embed\"\n\n//go:embed *.tmpl notice.txt\nvar units embed.FS\n")
	for _, path := range []string{"unit.tmpl", "socket.tmpl", "notice.txt"} {
		f.write(t, "internal/supervisor/"+path, "baseline\n")
	}
	for _, path := range hookModeDocuments {
		f.write(t, path, "baseline\n")
	}
	f.write(t, ".gitignore", ".env\n*.local.tmpl\n")
	f.write(t, hookModeWebSettings, "VITE_GC_SUPERVISOR_URL=before\n")
	f.write(t, "alpha/alpha.go", "package alpha\n")
	f.write(t, "alpha/spawn_darwin.go", "package alpha\n\nfunc spawn() {}\n")
	f.git(t, "init", "-q", "-b", "main")
	f.git(t, "add", "-A")
	f.git(t, "commit", "-qm", "baseline")
	f.git(t, "config", "core.hooksPath", ".githooks")
	// Git's upkeep goes on in the background after a commit, and would still
	// write into the repository while the test removes it.
	f.git(t, "config", "maintenance.auto", "false")
	f.base = f.git(t, "rev-parse", "HEAD")
	return f
}

func (f *hookModeFixture) write(t *testing.T, path, content string) {
	t.Helper()
	writeTestFile(t, filepath.Join(f.repo, path), content)
}

func (f *hookModeFixture) try(env []string, name string, args ...string) (string, error) {
	cmd := testCommand(name, args...)
	cmd.Dir = f.repo
	cmd.Env = append(slices.Clone(f.env), env...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (f *hookModeFixture) git(t *testing.T, args ...string) string {
	t.Helper()
	out, err := f.try(nil, "git", args...)
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return out
}

// commit stages everything and commits it through the hook.
func (f *hookModeFixture) commit(t *testing.T, env ...string) (string, error) {
	t.Helper()
	f.git(t, "add", "-A")
	f.reset(t)
	return f.try(env, "git", "commit", "-qm", "change")
}

func (f *hookModeFixture) lightCommit(t *testing.T) {
	t.Helper()
	if out, err := f.commit(t, "GC_PRECOMMIT=light"); err != nil {
		t.Fatalf("light commit refused: %v\n%s", err, out)
	}
}

func (f *hookModeFixture) checkRange(t *testing.T, base string, env ...string) (string, error) {
	t.Helper()
	f.reset(t)
	return f.try(env, filepath.Join(f.repo, ".githooks", "pre-commit"), "--range", base)
}

func (f *hookModeFixture) reset(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(f.log, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *hookModeFixture) calls(t *testing.T) []string {
	t.Helper()
	body, err := os.ReadFile(f.log)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(strings.TrimSpace(string(body)), f.git(t, "rev-parse", "--show-toplevel"), "REPO")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func (f *hookModeFixture) requireCalls(t *testing.T, want ...string) {
	t.Helper()
	if got := f.calls(t); !slices.Equal(got, want) {
		t.Errorf("steps:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// changeEverything edits one file for each condition the hook looks at.
func (f *hookModeFixture) changeEverything(t *testing.T) {
	t.Helper()
	f.write(t, "alpha/alpha.go", "package alpha\n\nfunc Value() int { return 1 }\n")
	f.write(t, "README.md", "changed\n")
	f.write(t, hookModeSpec, "changed\n")
	f.write(t, "internal/api/dashboardspa/web/frontend/src/app.ts", "changed\n")
}

const (
	callBeads       = "bd hooks run pre-commit"
	callInventories = "make --no-print-directory check-inventories GC_CHECK_INVENTORIES_TIMEOUT=300"
	callFormat      = "make --no-print-directory fmt-staged-go"
	callCGO         = "make -s --no-print-directory -C REPO print-cgo-env"
	callSpec        = "go run ./cmd/genspec"
	callClient      = "go generate ./internal/api/genclient"
	callSchema      = "go run ./cmd/genschema"
	callVet         = "make vet"
	callDocs        = "make check-docs"
	callDashboard   = "make dashboard-check dashboard-smoke"
)

func TestPreCommitWithoutSwitchRunsEveryStep(t *testing.T) {
	t.Parallel()
	f := newHookModeFixture(t)
	f.changeEverything(t)
	if out, err := f.commit(t); err != nil {
		t.Fatalf("ordinary commit refused: %v\n%s", err, out)
	}
	f.requireCalls(t,
		callBeads, callInventories, callFormat,
		"make lint-changed LINT_CHANGED_SCOPE=staged LINT_FLAGS=--new-from-rev=HEAD --whole-files",
		callCGO, callSpec, callClient, callSchema, callVet, callDocs,
		"npm ci --silent", "npm run generate:client", callDashboard)
}

// requireWrittenOver wants one line that names these generated files, or none.
func requireWrittenOver(t *testing.T, out string, files ...string) {
	t.Helper()
	const says = "pre-commit: the generators wrote over these files: "
	var want []string
	if len(files) > 0 {
		want = []string{says + strings.Join(files, " ")}
	}
	var said []string
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, says) {
			said = append(said, strings.TrimSuffix(line, "\n"))
		}
	}
	if !slices.Equal(said, want) {
		t.Errorf("says %q, want %q\n%s", said, want, out)
	}
}

// A commit runs the generators over files that the lane may have in hand. The
// committer hears which of them got other content, also when the hook refuses
// the commit afterwards, and nothing of a file that was only written again.
func TestPreCommitNamesTheGeneratedFilesItWroteOver(t *testing.T) {
	t.Parallel()
	const (
		client = "internal/api/dashboardspa/web/shared/src/generated/gc-supervisor-client/client.ts"
		events = "docs/reference/schema/events.json"
	)
	light := []string{"GC_PRECOMMIT=light"}
	for name, tc := range map[string]struct {
		files   []string // What the commit holds.
		env     []string
		plant   string // What a call named by $name and $* does.
		refused bool
		names   []string
	}{
		// The generator takes the lane's edit back, so the commit does not show it.
		"an edit in the folder, and a new file": {
			files: []string{"alpha/alpha.go"}, names: []string{"docs/reference/cli.md", events},
			plant: `"go run ./cmd/genschema") git show HEAD:docs/reference/cli.md > docs/reference/cli.md; echo baseline > docs/reference/config.md ;; "go run ./cmd/genspec") echo new > ` + events + ` ;;`,
		},
		"a check fails afterwards": {
			files: []string{"alpha/alpha.go"}, names: []string{hookModeSpec}, refused: true,
			plant: `"go run ./cmd/genspec") echo new > ` + hookModeSpec + ` ;; "make vet") exit 1 ;;`,
		},
		"a generator fails halfway": {
			files: []string{"alpha/alpha.go"}, names: []string{"docs/reference/cli.md", "docs/reference/schema/city-schema.json"}, refused: true,
			plant: `"go run ./cmd/genschema") echo new > docs/reference/schema/city-schema.json; git checkout -q -- docs/reference/cli.md; exit 1 ;;`,
		},
		"light, with a file for a Mac": {
			files: []string{"internal/supervisor/config.go", "alpha/spawn_darwin.go"}, env: light, names: []string{"docs/reference/cli.md"},
			plant: `"go run ./cmd/genschema") git checkout -q -- docs/reference/cli.md ;;`,
		},
		"the dashboard alone": {
			files: []string{hookModeSpec}, names: []string{"internal/api/dashboardspa/dist/app.js", client},
			plant: `"npm run generate:client") echo new > shared/src/generated/gc-supervisor-client/client.ts ;; "` + callDashboard + `") rm internal/api/dashboardspa/dist/app.js ;;`,
		},
		"an edit that the lane saves in a later check": {
			files: []string{"alpha/alpha.go"}, names: []string{"docs/reference/schema/city-schema.json"},
			plant: `"go run ./cmd/genschema") echo new > docs/reference/schema/city-schema.json ;; "make vet") echo later > docs/reference/config.md ;;`,
		},
		"only written again": {
			files: []string{"alpha/alpha.go"},
			plant: `"go run ./cmd/genschema") echo baseline > docs/reference/config.md ;;`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newHookModeFixture(t)
			for _, path := range tc.files {
				f.write(t, path, askedFor(path))
			}
			f.git(t, "add", "-A")
			f.write(t, "docs/reference/cli.md", "the lane's own edit\n")
			scratch := t.TempDir()
			out, err := f.try(append(tc.env, "TMPDIR="+scratch, "PLANT_AT= ", `PLANT_DO=case "$name $*" in `+tc.plant+` esac`), "git", "commit", "-qm", "change")
			if (err != nil) != tc.refused || (f.git(t, "rev-parse", "HEAD") == f.base) != tc.refused {
				t.Errorf("%v, want refused %v\n%s", err, tc.refused, out)
			}
			requireWrittenOver(t, out, tc.names...)
			if left, err := os.ReadDir(scratch); err != nil || len(left) != 0 {
				t.Errorf("left behind: %v, %v", left, err)
			}
		})
	}
}

func TestPreCommitRefusesUnknownMode(t *testing.T) {
	t.Parallel()
	f := newHookModeFixture(t)
	f.changeEverything(t)
	for _, mode := range []string{"lite", "Light", "light ", "1", "off"} {
		out, err := f.commit(t, "GC_PRECOMMIT="+mode)
		if err == nil || !strings.Contains(out, "GC_PRECOMMIT") || !strings.Contains(out, "light") {
			t.Errorf("GC_PRECOMMIT=%q: err %v, output %q", mode, err, out)
		}
		f.requireCalls(t)
	}
	if head := f.git(t, "rev-parse", "HEAD"); head != f.base {
		t.Error("a refused mode still committed")
	}
}

func TestLightCommitFormatsAndNamesTheWholeRun(t *testing.T) {
	t.Parallel()
	f := newHookModeFixture(t)
	f.changeEverything(t)
	out, err := f.commit(t, "GC_PRECOMMIT=light", "PLANT_AT=fmt-staged-go", `PLANT_DO=[ "$input" = alpha/alpha.go ]; printf 'package alpha\n\n// formatted\n' > alpha/alpha.go`)
	if err != nil {
		t.Fatalf("light commit refused: %v\n%s", err, out)
	}
	f.requireCalls(t, callBeads, callFormat)
	if got := f.git(t, "show", "HEAD:alpha/alpha.go"); !strings.Contains(got, "// formatted") {
		t.Errorf("the formatted file was not committed: %q", got)
	}
	last := out[strings.LastIndex(out, "\n")+1:]
	for _, want := range []string{"inventories", "lint", "spec", "vet", "docs", "dashboard", "make check-range BASE="} {
		if !strings.Contains(last, want) {
			t.Errorf("last line %q does not name %q", last, want)
		}
	}
}

// The formatter can take a staged change back to what HEAD has. What is left of
// the commit then needs none of the checks that the change asked for.
func TestLightCommitJudgesTheFormattedChange(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ system, file string }{
		"a file for a Mac, on Linux": {"Linux", "alpha/spawn_darwin.go"},
		"a file for a Mac, on a Mac": {"Darwin", "alpha/spawn_darwin.go"},
		"a schema's source":          {"Darwin", "internal/supervisor/config.go"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newHookModeFixture(t)
			f.write(t, "README.md", "changed\n")
			f.write(t, tc.file, f.git(t, "show", "HEAD:"+tc.file)+"\n\n\n")
			out, err := f.commit(t, "GC_PRECOMMIT=light", "UNAME="+tc.system, "PLANT_AT=fmt-staged-go", "PLANT_DO=git show HEAD:"+tc.file+" > "+tc.file)
			if err != nil {
				t.Fatalf("light commit refused: %v\n%s", err, out)
			}
			f.requireCalls(t, callBeads, callFormat)
			if got := f.git(t, "diff", "--name-only", f.base, "HEAD"); got != "README.md" {
				t.Errorf("the commit holds %q, want README.md", got)
			}
		})
	}
}

// Lint and vet of the hosted checks never read these files. The Go tool, and
// not the file name, says which they are.
func TestMacOnlyGoFiles(t *testing.T) {
	t.Parallel()
	f := newHookModeFixture(t)
	f.write(t, "alpha/probe_other.go", "package alpha\n")
	f.write(t, "gone/only_darwin.go", "package gone\n")
	f.write(t, "alpha/loosened.go", "//go:build darwin\n\npackage alpha\n")
	f.git(t, "add", "-A")
	f.git(t, "-c", "core.hooksPath=/dev/null", "commit", "-qm", "more files")
	base := f.git(t, "rev-parse", "HEAD")

	f.git(t, "mv", "alpha/alpha.go", "alpha/moved_darwin.go")
	f.git(t, "rm", "-q", "gone/only_darwin.go")
	for path, build := range map[string]string{
		"alpha/spawn_darwin.go": "", "alpha/spawn_darwin_test.go": "", "alpha/new.go": "",
		"alpha/probe_other.go": "!linux", "alpha/loosened.go": "darwin || linux", "root_darwin.go": "",
		"alpha/live_test.go": "integration", "alpha/spawn_windows.go": "", "alpha/spawn_linux.go": "",
	} {
		content := "package alpha\n\n// changed\n"
		if build != "" {
			content = "//go:build " + build + "\n\n" + content
		}
		f.write(t, path, content)
	}
	f.git(t, "add", "-A")
	want := strings.Join([]string{
		"alpha/loosened.go", "alpha/moved_darwin.go", "alpha/probe_other.go", "alpha/spawn_darwin.go",
		"alpha/spawn_darwin_test.go", "gone/only_darwin.go", "root_darwin.go",
	}, "\n")
	script := filepath.Join(f.repo, "scripts", "mac-only-go-files")
	if got, err := f.try(nil, script); err != nil || got != want {
		t.Errorf("staged change: %v\n%s\nwant:\n%s", err, got, want)
	}
	f.git(t, "-c", "core.hooksPath=/dev/null", "commit", "-qm", "change")
	if got, err := f.try(nil, script, base); err != nil || got != want {
		t.Errorf("range: %v\n%s\nwant:\n%s", err, got, want)
	}
	if got, err := f.try(nil, script); err != nil || got != "" {
		t.Errorf("nothing staged: %v\n%s", err, got)
	}
}

// The hosted checks leave some checks out. A light commit that touches one of
// those runs it, or refuses where it cannot.
func TestLightCommitRunsWhatOnlyThisMachineChecks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		path, content string
		want          []string
	}{
		{"scripts/check-inventories.py", "changed\n", []string{callBeads, callInventories}},
		{"scripts/test_check_inventories.py", "changed\n", []string{callBeads, callInventories}},
		{"scripts/test-integration-shard", "changed\n", []string{callBeads, callInventories}},
		{"docs/reference/schema/supervisor-schema.txt", "changed\n", []string{callBeads, callCGO, callSchema}},
		{"internal/supervisor/config.go", "package supervisor\n\ntype Config struct{}\n", []string{callBeads, callFormat, callCGO, callSchema}},
		{"internal/docgen/schema.go", "package docgen\n", []string{callBeads, callFormat, callCGO, callSchema}},
		{"internal/docgen/schema_test.go", "package docgen\n", []string{callBeads, callFormat}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			t.Parallel()
			f := newHookModeFixture(t)
			f.write(t, tc.path, tc.content)
			if out, err := f.commit(t, "GC_PRECOMMIT=light", "UNAME=Linux"); err != nil {
				t.Fatalf("light commit refused: %v\n%s", err, out)
			}
			f.requireCalls(t, tc.want...)
		})
	}

	for name, change := range map[string]func(*testing.T, *hookModeFixture) []string{
		"Mac-only file changed": func(t *testing.T, f *hookModeFixture) []string {
			f.write(t, "alpha/spawn_darwin.go", "package alpha\n")
			return []string{callBeads, callFormat}
		},
		"Mac-only file deleted": func(t *testing.T, f *hookModeFixture) []string {
			f.git(t, "rm", "-q", "alpha/spawn_darwin.go")
			return []string{callBeads}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newHookModeFixture(t)
			first := change(t, f)
			out, err := f.commit(t, "GC_PRECOMMIT=light", "UNAME=Linux")
			if err == nil || !strings.Contains(out, "alpha/spawn_darwin.go") || !strings.Contains(out, "Mac") {
				t.Fatalf("a machine that is not a Mac: err %v, output %s", err, out)
			}
			f.requireCalls(t, first...)
			out, err = f.commit(t, "GC_PRECOMMIT=light",
				"PLANT_AT=lint-changed", `PLANT_DO=[ "$(cat "$GC_PREPUSH_PACKAGE_DIRS")" = alpha ]`)
			if err != nil || !strings.Contains(out, "alpha/spawn_darwin.go") {
				t.Fatalf("on a Mac: err %v, output %s", err, out)
			}
			f.requireCalls(t, append(first, callCGO,
				"make lint-changed LINT_CHANGED_SCOPE=tracked LINT_FLAGS=--allow-serial-runners --new-from-rev=HEAD --whole-files",
				"go vet ./alpha")...)
		})
	}

	for name, at := range map[string]string{"lint": "lint-changed", "vet": "go vet"} {
		t.Run(name+" finding refuses the commit", func(t *testing.T) {
			t.Parallel()
			f := newHookModeFixture(t)
			f.write(t, "alpha/spawn_darwin.go", "package alpha\n")
			if out, err := f.commit(t, "GC_PRECOMMIT=light", "PLANT_AT="+at, "PLANT_DO=exit 1"); err == nil {
				t.Errorf("committed despite the finding: %s", out)
			}
		})
	}

	t.Run("repaired schema is committed", func(t *testing.T) {
		t.Parallel()
		f := newHookModeFixture(t)
		f.write(t, "internal/supervisor/config.go", "package supervisor\n\ntype Config struct{}\n")
		const schema = "docs/reference/schema/supervisor-schema.txt"
		if out, err := f.commit(t, "GC_PRECOMMIT=light", "PLANT_AT=genschema", "PLANT_DO=echo new > "+schema); err != nil {
			t.Fatalf("light commit refused: %v\n%s", err, out)
		}
		if got := f.git(t, "show", "HEAD:"+schema); got != "new" {
			t.Errorf("committed schema = %q", got)
		}
	})
}

func rangeCalls(base string) []string {
	return []string{
		callBeads, callCGO, callFormat, callSpec, callClient, callSchema,
		"npm ci --silent", "npm run generate:client", callDashboard, callInventories,
		"make lint-changed LINT_CHANGED_SCOPE=tracked LINT_CHANGED_REF=" + base +
			" LINT_FLAGS=--allow-serial-runners --new-from-rev=" + base + " --whole-files",
		callVet, callDocs,
	}
}

// Every step a light commit leaves out must still refuse the finished change.
func TestWholeRunAfterLightCommitCatchesEveryStep(t *testing.T) {
	t.Parallel()
	f := newHookModeFixture(t)
	f.changeEverything(t)
	f.lightCommit(t)
	head, tree := f.git(t, "rev-parse", "HEAD"), f.git(t, "rev-parse", "HEAD^{tree}")
	// A caller's light setting must not make the whole run light.
	out, err := f.checkRange(t, f.base, "GC_PRECOMMIT=light")
	if err != nil {
		t.Fatalf("clean change refused: %v\n%s", err, out)
	}
	f.requireCalls(t, rangeCalls(f.base)...)
	want := "check-range: result=passed head=" + head + " tree=" + tree + " base=" + f.base
	if last := out[strings.LastIndex(out, "\n")+1:]; last != want {
		t.Errorf("last line = %q, want %q", last, want)
	}

	const dashboard = "internal/api/dashboardspa/"
	for _, tc := range []struct{ step, at, do, named string }{
		{"beads chain", callBeads, "exit 1", "beads chain"},
		{"inventories", "check-inventories", "exit 1", "inventories"},
		{"format", "fmt-staged-go", "echo '// formatted' >> alpha/alpha.go", "alpha/alpha.go"},
		{"lint", "lint-changed", "exit 1", "lint"},
		{"spec generator", "genspec", "echo new > docs/reference/schema/openapi.txt", "docs/reference/schema/openapi.txt"},
		{"Go client", "genclient", "echo '// new' >> internal/api/genclient/client_gen.go", "internal/api/genclient/client_gen.go"},
		{"schema docs", "genschema", "echo new > docs/reference/schema/supervisor-schema.json", "docs/reference/schema/supervisor-schema.json"},
		{"vet", callVet, "exit 1", "vet"},
		{"docs check", "check-docs", "exit 1", "docs"},
		{"dashboard client", "generate:client", "echo new > shared/src/generated/gc-supervisor-client/client.ts", "gc-supervisor-client/client.ts"},
		{"dashboard check", "dashboard-check", "exit 1", "dashboard"},
		{"dashboard bundle", "dashboard-check", "echo new > " + dashboard + "dist/app.js", dashboard + "dist/app.js"},
	} {
		t.Run(tc.step, func(t *testing.T) {
			out, err := f.checkRange(t, f.base, "PLANT_AT="+tc.at, "PLANT_DO="+tc.do)
			f.git(t, "checkout", "-q", "--", ".")
			if err == nil {
				t.Fatalf("planted fault passed: %s", out)
			}
			last := out[strings.LastIndex(out, "\n")+1:]
			if !strings.HasPrefix(last, "check-range: result=failed") || !strings.Contains(last, "head="+head+" tree="+tree) {
				t.Errorf("last line = %q", last)
			}
			if strings.Contains(out, "result=passed") || !strings.Contains(out, tc.named) {
				t.Errorf("output does not name %q: %s", tc.named, out)
			}
		})
	}
}

// On a Mac, GOOS=linux in the caller's environment would leave out the very
// files that only this machine can check, and the run would still pass.
func TestCallersEnvironmentCannotWeakenTheChecks(t *testing.T) {
	t.Parallel()
	f := newHookModeFixture(t)
	weak := []string{
		"GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GOFLAGS=-tags=other",
		"GC_PREPUSH_PACKAGE_DIRS=/dev/null", "GC_PREPUSH_TAGGED_PACKAGES=/dev/null",
	}
	const native = `[ "$GOOS" = darwin ] && [ -z "${GOARCH-}${CGO_ENABLED-}${GOFLAGS-}" ]`
	f.write(t, "alpha/spawn_darwin.go", "package alpha\n")
	for _, at := range []string{"lint-changed", "go vet"} {
		out, err := f.commit(t, append(weak, "GC_PRECOMMIT=light", "PLANT_AT="+at, "PLANT_DO="+native+` && [ "${GC_PREPUSH_PACKAGE_DIRS-}" != /dev/null ]`)...)
		if err != nil {
			t.Fatalf("light commit, %s: %v\n%s", at, err, out)
		}
		f.write(t, "alpha/spawn_darwin.go", "package alpha\n\n// again\n")
	}
	f.git(t, "checkout", "-q", "--", ".")
	for _, at := range []string{"lint-changed", callVet, callSpec} {
		out, err := f.checkRange(t, f.base, append(weak, "PLANT_AT="+at,
			"PLANT_DO="+native+` && [ -z "${GC_PREPUSH_PACKAGE_DIRS-}${GC_PREPUSH_TAGGED_PACKAGES-}" ]`)...)
		if err != nil {
			t.Errorf("whole run, %s: %v\n%s", at, err, out)
		}
	}
}

// golangci-lint drops every finding of --new-from-rev when PWD reaches the
// checkout through a symbolic link, as /var/tmp does on a Mac.
func TestLintRunsInTheRealPathOfTheCheckout(t *testing.T) {
	t.Parallel()
	f := newHookModeFixture(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(f.repo, link); err != nil {
		t.Fatal(err)
	}
	realPath := f.git(t, "rev-parse", "--show-toplevel")
	f.repo = link
	env := []string{"PWD=" + link, "PLANT_AT=lint-changed", `PLANT_DO=[ "$PWD" = "` + realPath + `" ]`}
	f.write(t, "alpha/spawn_darwin.go", "package alpha\n")
	if out, err := f.commit(t, append(env, "GC_PRECOMMIT=light")...); err != nil {
		t.Fatalf("light commit: %v\n%s", err, out)
	}
	if out, err := f.checkRange(t, f.base, env...); err != nil {
		t.Errorf("whole run: %v\n%s", err, out)
	}
}

// The hosted docs check and the job that repairs its findings each keep a list
// of the generator's files. A file missing from a list is checked by nobody.
func TestGeneratedDocsListsMatchTheGenerator(t *testing.T) {
	t.Parallel()
	read := func(path string) string {
		body, err := os.ReadFile(filepath.Join(repoRoot(t), path))
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	_, files, found := strings.Cut(read("cmd/genschema/main.go"), "files := []string{")
	files, _, closed := strings.Cut(files, "}")
	if !found || !closed {
		t.Fatal("cmd/genschema no longer lists its files")
	}
	check, repair := read("scripts/check-generated-docs-drift.sh"), read("scripts/docs-autofix-push.sh")
	for _, file := range strings.FieldsFunc(files, func(r rune) bool { return strings.ContainsRune("\", \t\n", r) }) {
		if !strings.Contains(check, "\n    "+file+"\n") {
			t.Errorf("scripts/check-generated-docs-drift.sh does not check %s", file)
		}
		if !strings.Contains(repair, "\n        "+file+") return 0 ;;\n") {
			t.Errorf("scripts/docs-autofix-push.sh does not allow %s", file)
		}
	}
}

func TestWholeRunStopsAtARepairBeforeTheSlowChecks(t *testing.T) {
	t.Parallel()
	f := newHookModeFixture(t)
	f.write(t, "alpha/alpha.go", "package alpha\n\nfunc Value() {}\n")
	f.lightCommit(t)
	// The generator also writes a file that no commit carries yet.
	out, err := f.checkRange(t, f.base, "PLANT_AT=genspec", "PLANT_DO=echo new > "+hookModeSpec+"; echo new > docs/reference/schema/events.json")
	if err == nil || !strings.Contains(out, hookModeSpec) || !strings.Contains(out, "docs/reference/schema/events.json") {
		t.Fatalf("repair not reported: err %v, output %s", err, out)
	}
	f.requireCalls(t, callBeads, callCGO, callFormat, callSpec, callClient, callSchema,
		"npm ci --silent", "npm run generate:client")
	if staged := f.git(t, "diff", "--cached", "--name-only"); staged != "" {
		t.Errorf("the whole run staged %s", staged)
	}
	if got := f.git(t, "diff", "--name-only"); got != hookModeSpec {
		t.Errorf("the repair was not left for review: %q", got)
	}
}

// The checker reads the committed files, so a finding that is already in a
// commit is refused on a clean tree.
func TestWholeRunLintsACommittedChange(t *testing.T) {
	t.Parallel()
	f := newHookModeFixture(t)
	lint := filepath.Join(f.bin, "golangci-lint")
	writeExecutable(t, lint, `#!/usr/bin/env bash
for package in "$@"; do
  case "$package" in ./*) if grep -n 'planted fault' "$package"/*.go; then exit 1; fi ;; esac
done
`)
	realMake, err := exec.LookPath("make")
	if err != nil {
		t.Fatal(err)
	}
	delegate := []string{
		"PLANT_AT=lint-changed",
		"PLANT_DO=exec '" + realMake + "' -f '" + filepath.Join(repoRoot(t), "Makefile") + "' GOLANGCI_LINT='" + lint + `' SYS_USR_CGO_FALLBACK=0 "$@"`,
	}
	f.write(t, "alpha/alpha.go", "package alpha\n\n// planted fault\n")
	f.lightCommit(t)
	f.write(t, "README.md", "a later commit\n")
	f.lightCommit(t)
	if status := f.git(t, "status", "--porcelain"); status != "" {
		t.Fatalf("tree is not clean: %s", status)
	}
	if out, err := f.checkRange(t, f.base, delegate...); err == nil || !strings.Contains(out, "planted fault") {
		t.Fatalf("committed finding passed: err %v, output %s", err, out)
	}
	f.write(t, "alpha/alpha.go", "package alpha\n\n// repaired\n")
	f.lightCommit(t)
	if out, err := f.checkRange(t, f.base, delegate...); err != nil {
		t.Fatalf("repaired change refused: %v\n%s", err, out)
	}
}

func TestWholeRunSelectsDeletedAndMovedFiles(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*testing.T, *hookModeFixture){
		"deleted": func(t *testing.T, f *hookModeFixture) { f.git(t, "rm", "-q", "alpha/alpha.go") },
		"moved":   func(t *testing.T, f *hookModeFixture) { f.git(t, "mv", "alpha/alpha.go", "alpha/beta.go") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newHookModeFixture(t)
			change(t, f)
			f.lightCommit(t)
			if out, err := f.checkRange(t, f.base); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			calls := f.calls(t)
			for _, want := range []string{callInventories, callFormat, callSpec, callSchema, callVet} {
				if !slices.Contains(calls, want) {
					t.Errorf("%q did not run: %v", want, calls)
				}
			}
		})
	}
}

func TestWholeRunRefusesWhatItCannotVouchFor(t *testing.T) {
	t.Parallel()
	f := newHookModeFixture(t)
	f.write(t, "alpha/alpha.go", "package alpha\n\nfunc Value() {}\n")
	f.lightCommit(t)
	head := f.git(t, "rev-parse", "HEAD")
	unrelated := f.git(t, "commit-tree", "HEAD^{tree}", "-m", "unrelated")
	refused := func(t *testing.T, base, want string, env ...string) {
		t.Helper()
		out, err := f.checkRange(t, base, env...)
		if err == nil || !strings.Contains(out, want) || strings.Contains(out, "result=passed") {
			t.Errorf("base %q: err %v, output %q, want %q", base, err, out, want)
		}
	}
	for name, base := range map[string]string{
		"missing": "", "ref": "main", "short": f.base[:12], "option": "--all",
	} {
		t.Run("base "+name, func(t *testing.T) { refused(t, base, "40-hex"); f.requireCalls(t) })
	}
	t.Run("base unknown", func(t *testing.T) { refused(t, strings.Repeat("1", 40), "git fetch"); f.requireCalls(t) })
	t.Run("base not an ancestor", func(t *testing.T) { refused(t, unrelated, "not an ancestor"); f.requireCalls(t) })

	for name, dirty := range map[string]func(){
		"edited":    func() { f.write(t, "README.md", "x\n"); f.git(t, "add", "README.md") },
		"unstaged":  func() { f.write(t, "alpha/alpha.go", "package alpha\n") },
		"untracked": func() { f.write(t, "alpha/new.go", "package alpha\n") },
	} {
		t.Run("tree "+name, func(t *testing.T) {
			dirty()
			refused(t, f.base, "not clean")
			f.requireCalls(t)
			f.git(t, "reset", "-q", "--hard")
			f.git(t, "clean", "-qfd")
		})
	}

	t.Run("commit made while it runs", func(t *testing.T) {
		refused(t, f.base, "moved", "PLANT_AT="+callVet, "PLANT_DO=git -c core.hooksPath=/dev/null commit -q --allow-empty -m later")
		f.git(t, "reset", "-q", "--hard", head)
	})
	t.Run("file edited while it runs", func(t *testing.T) {
		refused(t, f.base, "alpha/alpha.go", "PLANT_AT="+callVet, "PLANT_DO=echo '// later' >> alpha/alpha.go")
		f.git(t, "reset", "-q", "--hard", head)
	})
	t.Run("Mac-only file on another machine", func(t *testing.T) {
		f.write(t, "alpha/spawn_darwin.go", "package alpha\n")
		f.lightCommit(t)
		refused(t, f.base, "alpha/spawn_darwin.go", "UNAME=Linux")
		if out, err := f.checkRange(t, f.base); err != nil {
			t.Errorf("refused on a Mac: %v\n%s", err, out)
		}
	})
}

func TestWholeRunSaysWhenThereIsNothingToCheck(t *testing.T) {
	t.Parallel()
	f := newHookModeFixture(t)
	out, err := f.checkRange(t, f.base)
	if err != nil || !strings.Contains(out, "result=empty") || strings.Contains(out, "result=passed") {
		t.Errorf("err %v, output %q", err, out)
	}
	f.requireCalls(t)
}

func TestWholeRunNeedsNPMForADashboardChange(t *testing.T) {
	t.Parallel()
	f := newHookModeFixture(t)
	f.write(t, "internal/api/dashboardspa/web/frontend/src/app.ts", "changed\n")
	f.lightCommit(t)
	path := restrictedPathWithoutNpm(t, map[string]string{"make": "#!/bin/sh\n"})
	out, err := f.checkRange(t, f.base, "PATH="+path)
	if err == nil || !strings.Contains(out, "npm") || strings.Contains(out, "result=passed") {
		t.Errorf("the dashboard steps were skipped: err %v, output %s", err, out)
	}
}

// Without bazel the inventory check leaves the BUILD files out and still
// passes. The whole run vouches for them, so it has to refuse such a machine.
func TestWholeRunNeedsBazelForAnInventoryChange(t *testing.T) {
	t.Parallel()
	f := newHookModeFixture(t)
	if err := os.Remove(filepath.Join(f.bin, "bazel")); err != nil {
		t.Fatal(err)
	}
	path := "PATH=" + f.bin + string(os.PathListSeparator)
	noBazel := path + restrictedPathWithoutNpm(t, nil)
	withBazel := path + restrictedPathWithoutNpm(t, map[string]string{"bazel": "#!/bin/sh\n"})
	f.write(t, "README.md", "changed\n")
	f.lightCommit(t)

	out, err := f.checkRange(t, f.base, noBazel)
	if err != nil || !strings.Contains(out, "result=passed") {
		t.Errorf("this change does not call for the inventory check: err %v, output %s", err, out)
	}
	f.requireCalls(t, callBeads, callDocs)

	// Only the whole run vouches for a change. A commit works without bazel.
	for mode, steps := range map[string][]string{"": {callBeads, callInventories}, "light": {callBeads}} {
		f.write(t, "alpha/BUILD.bazel", "changed "+mode+"\n")
		if out, err := f.commit(t, noBazel, "GC_PRECOMMIT="+mode); err != nil {
			t.Fatalf("commit with GC_PRECOMMIT=%q refused: %v\n%s", mode, err, out)
		}
		f.requireCalls(t, steps...)
	}

	out, err = f.checkRange(t, f.base, noBazel)
	if err == nil || !strings.Contains(out, "bazel is not on PATH") || strings.Contains(out, "result=passed") {
		t.Errorf("the BUILD check was skipped: err %v, output %s", err, out)
	}
	last := out[strings.LastIndex(out, "\n")+1:]
	if !strings.HasPrefix(last, "check-range: result=failed ") || !strings.HasSuffix(last, ` step="inventories"`) {
		t.Errorf("last line = %q", last)
	}
	f.requireCalls(t)

	out, err = f.checkRange(t, f.base, withBazel)
	if err != nil || !strings.Contains(out, "result=passed") {
		t.Errorf("the same change with bazel: err %v, output %s", err, out)
	}
	f.requireCalls(t, callBeads, callInventories, callDocs)
}

func TestCheckRangeTargetRunsTheHookOverTheRange(t *testing.T) {
	t.Parallel()
	f := newHookModeFixture(t)
	f.write(t, "README.md", "changed\n")
	f.lightCommit(t)
	// The Makefile puts $(GOROOT)/bin first on PATH. An empty GOROOT makes that
	// /bin, and where /bin has a make it would hide the recording one.
	goroot, err := f.try(nil, "go", "env", "GOROOT")
	if err != nil || goroot == "" {
		t.Fatalf("go env GOROOT: %v: %q", err, goroot)
	}
	docs := `[ -z "${MAKEFLAGS-}" ]` // What the docs check does.
	run := func(args ...string) (string, error) {
		f.reset(t)
		cmd := makeCommand(append([]string{"--no-print-directory", "-f", filepath.Join(repoRoot(t), "Makefile"), "SYS_USR_CGO_FALLBACK=0", "check-range"}, args...)...)
		cmd.Dir, cmd.Env = f.repo, append(slices.Clone(f.env), "GOROOT="+goroot, "PLANT_AT=check-docs", "PLANT_DO="+docs)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	// The caller's Make options must not reach the checks: -i ignores errors.
	if out, err := run("BASE="+f.base, "-i"); err != nil || !strings.Contains(out, "result=passed") {
		t.Errorf("err %v, output %s", err, out)
	}
	f.requireCalls(t, callBeads, callDocs)
	const receipt = "check-range: result="
	for _, args := range [][]string{nil, {"BASE=x'; echo injected #"}} {
		if out, err := run(args...); err == nil || !strings.Contains(out, "40-hex") || strings.Contains(out, "\ninjected") || strings.Contains(out, receipt) {
			t.Errorf("%v: err %v, output %s", args, err, out)
		}
	}

	// Where the contract stands it says how to find the result, and it holds for
	// this command: a run that is refused before it begins has none, as above, and
	// Make can write after it, whether the run passed or not.
	const rule, none, after = "the line that begins with `check-range: result=`", "A run that is refused before it begins has no such line", "Make can add lines of its own after it"
	const help = "make help"
	for path, wants := range map[string][]string{"CONTRIBUTING.md": {rule, none, after}, "TESTING.md": {rule, after}, ".claude/skills/verify/SKILL.md": {rule, after}, help: {rule, after}} {
		var body []byte
		if path == help {
			cmd := makeCommand("--no-print-directory", "SYS_USR_CGO_FALLBACK=0", "help")
			cmd.Dir = repoRoot(t)
			body, err = cmd.Output()
		} else {
			body, err = os.ReadFile(filepath.Join(repoRoot(t), path))
		}
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		text := strings.Join(strings.Fields(string(body)), " ")
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Errorf("%s does not say: %s", path, want)
			}
		}
		for _, sentence := range regexp.MustCompile(`(?i)[^.]*\blast line\b[^.]*`).FindAllString(text, -1) {
			if !strings.Contains(sentence, "not for the last line") {
				t.Errorf("%s speaks of the result by its place:%s", path, sentence)
			}
		}
	}
	if out, err := run("BASE="+f.base, "help"); err != nil || !regexp.MustCompile(`(?m)^check-range: result=passed .*\n(.*\n)*build `).MatchString(out) {
		t.Errorf("err %v, want the result and then what the next goal says\n%s", err, out)
	}
	for result, plant := range map[string]string{"passed": docs, "failed": "exit 1"} {
		docs = plant
		out, err := run("BASE=" + f.base)
		lines := strings.Split(strings.TrimSpace(out), "\n")
		at := slices.IndexFunc(lines, func(line string) bool { return strings.HasPrefix(line, receipt) })
		if (err == nil) != (result == "passed") || at < 0 || !strings.HasPrefix(lines[at], receipt+result+" ") || strings.Count(out, receipt) != 1 {
			t.Fatalf("err %v, want one line with %s\n%s", err, receipt+result, out)
		}
		if after := lines[at+1:]; (result == "passed") != (len(after) == 0) || slices.ContainsFunc(after, func(line string) bool { return !strings.HasPrefix(line, "make: ***") }) {
			t.Errorf("%s: after the result comes %q, want only Make's own line, and only after a failed run", result, after)
		}
	}
}
