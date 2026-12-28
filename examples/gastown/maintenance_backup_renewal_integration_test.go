//go:build integration || dolt_integration

package gastown_test

import (
	"encoding/csv"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// These tests drive the backup order against a real bd scope whose backup
// folder has outgrown its store: rows that are written, synced to the backup
// and then collected from the store stay in the backup for good. Faults are
// injected by shims in front of the real gc, dolt, df and mv.

// grownBackupCity is a one-scope city with an outgrown backup folder.
type grownBackupCity struct {
	*bdTopologyCity
	scope   bdTopologyScope
	dataDir string // the data dir of the server the store is on
	store   string // the live store's table files
	backup  string // the folder the order syncs into
	aside   string // where the order keeps what a renewal has beside the backup
	faults  string // the shims, on PATH only for a run with a fault
	pidFile string // the pid of the order's shell, for a shim that kills the run
	issue   string // a durable bead from before the first sync
}

const backupGrowthRounds = 4

// newGrownBackupCity makes the city with its store on a managed server, or with
// one that bd owns and serves itself.
func newGrownBackupCity(t *testing.T, proxied bool) *grownBackupCity {
	t.Helper()
	c := newBdTopologyCity(t, requireRealBd(t))
	// The order names the backup from the city's physical path.
	cityDir, err := filepath.EvalSymlinks(c.cityDir)
	if err != nil {
		t.Fatal(err)
	}
	c.env = append(c.env,
		"BEADS_DOLT_POOL_READ_TIMEOUT=60s", // bd's own 10 s are short for a round on a loaded host
		"DOLT_DISABLE_EVENT_FLUSH=1",       // no sender left behind that writes into the scratch home
	)
	g := &grownBackupCity{
		bdTopologyCity: c,
		scope:          c.addScope(t, "", "hq", "hq", proxied),
		dataDir:        filepath.Join(c.root, "server-data"),
		backup:         filepath.Join(cityDir, ".dolt-backup", "hq"),
		faults:         filepath.Join(c.root, "faults"),
		pidFile:        filepath.Join(c.root, "order.pid"),
	}
	if proxied {
		if out, err := c.run(t, g.scope.dir, c.scopeEnv(g.scope), c.bd, "backup", "status", "--json"); strings.Contains(out, "proxy.backup.unsupported") {
			t.Skipf("this bd cannot back up a store it owns: %v\n%s", err, out)
		}
		g.dataDir = filepath.Join(c.cityDir, ".beads", "dolt")
	}
	g.store = filepath.Join(g.dataDir, "hq", ".dolt", "noms")
	g.aside = filepath.Join(filepath.Dir(g.backup), ".renew")
	g.issue = strings.TrimSpace(c.bdIn(t, g.scope, "create", "--silent", "-t", "task", "kept in every backup"))
	for _, query := range []string{
		"INSERT INTO dolt_ignore VALUES ('short_lived', true)",
		"CREATE TABLE short_lived (id INT PRIMARY KEY, body LONGTEXT)",
	} {
		c.bdIn(t, g.scope, "sql", query)
	}
	if !proxied {
		c.bdIn(t, g.scope, "dolt", "commit", "-m", "seed")
	}
	c.bdIn(t, g.scope, "backup", "init", "file://"+g.backup)
	digits := strings.TrimSuffix(strings.Repeat("SHA2(RAND(), 512), ", 32), ", ")
	for range backupGrowthRounds {
		c.bdIn(t, g.scope, "sql", "DELETE FROM short_lived")
		c.bdIn(t, g.scope, "sql", "INSERT INTO short_lived WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 800) SELECT i, CONCAT("+digits+") FROM n")
		c.bdIn(t, g.scope, "backup", "sync")
		c.bdIn(t, g.scope, "sql", "CALL DOLT_GC()")
	}
	c.bdIn(t, g.scope, "sql", "DELETE FROM short_lived WHERE id > 5")
	g.collectStore(t)
	for _, setting := range [][]string{{"user.name", "t"}, {"user.email", "t@example.invalid"}} {
		if out, err := c.run(t, c.root, nil, "dolt", "config", "--global", "--add", setting[0], setting[1]); err != nil {
			t.Fatalf("dolt config: %v\n%s", err, out)
		}
	}
	g.writeFaults(t)
	return g
}

// collectStore makes the store small beside its backup again. On Linux Dolt
// pads the journal by 4 MB at the first write after a collection.
func (g *grownBackupCity) collectStore(t *testing.T) {
	t.Helper()
	// Dolt's statistics worker reads the store's root when a cycle begins, and
	// every collection keeps that root until the cycle ends, many tables later.
	g.bdIn(t, g.scope, "sql", "CALL dolt_stats_stop()")
	// A collection keeps what a client session that is still closing has seen,
	// and the next one does nothing unless the store has changed since.
	for collections := 1; folderBytes(t, g.backup) < 6*folderBytes(t, g.store); collections++ {
		if collections > 20 {
			t.Fatalf("the backup did not outgrow the store: the store is %d bytes, its backup %d", folderBytes(t, g.store), folderBytes(t, g.backup))
		}
		g.bdIn(t, g.scope, "sql", "UPDATE short_lived SET body = CONCAT(body, 'x') WHERE id = 1")
		g.bdIn(t, g.scope, "sql", "CALL DOLT_GC('--full')")
	}
}

// writeFaults installs the shims. RENEWAL_FAULT names the one that acts; every
// other call goes to the real tool.
func (g *grownBackupCity) writeFaults(t *testing.T) {
	t.Helper()
	if err := os.MkdirAll(g.faults, 0o755); err != nil {
		t.Fatal(err)
	}
	real := func(name string) string {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		return shellSingleQuote(path)
	}
	kill := "kill -KILL \"$(cat " + shellSingleQuote(g.pidFile) + ")\"; exit 1"
	writeExecutable(t, filepath.Join(g.faults, "gc"), `#!/bin/sh
gc=`+shellSingleQuote(filepath.Join(g.binDir, "gc"))+`
case "$*" in
*dolt_branches*)
  "$gc" "$@" || exit
  [ "$RENEWAL_FAULT" != branch-missing ] || printf 'branch,side,0123456789abcdefghijklmnopqrstuv\n' ;;
*"backup sync"*)
  [ "$RENEWAL_FAULT" != sync-fails ] || { echo 'connection was closed' >&2; exit 1; }
  exec "$gc" "$@" ;;
*) exec "$gc" "$@" ;;
esac
`)
	writeExecutable(t, filepath.Join(g.faults, "dolt"), `#!/bin/sh
dolt=`+real("dolt")+`
gc=`+shellSingleQuote(filepath.Join(g.binDir, "gc"))+`
case "$*" in
*sync-url*)
  fresh=$(printf '%s' "$*" | sed "s/.*file:\/\///; s/'.*//")
  case "$RENEWAL_FAULT" in
  server-ends-call)
    "$dolt" "$@" >/dev/null && rm -f "$fresh/manifest"
    echo 'Error 1105 (HY000): row read wait bigger than connection timeout' >&2
    exit 1 ;;
  killed-in-call)
    "$dolt" "$@" >/dev/null && rm -f "$fresh/manifest"
    `+kill+` ;;
  store-moves-on)
    "$gc" bd create --silent -t task 'written just before' >/dev/null || exit
    "$dolt" "$@" || exit
    exec "$gc" bd create --silent -t task 'written just after' ;;
  damaged-piece)
    "$dolt" "$@" || exit
    piece=$(ls -S "$fresh" | head -n 1)
    printf 'damage damage damage' | dd of="$fresh/$piece" bs=1 seek=4096 conv=notrunc 2>/dev/null
    exit ;;
  esac ;;
esac
[ "$1 $2" = "backup restore" ] || exec "$dolt" "$@"
case "$RENEWAL_FAULT" in
disk-full-in-restore) echo 'write restored: no space left on device' >&2; exit 1 ;;
restore-differs) "$dolt" "$@" && cd "$4" && "$dolt" sql -q 'DELETE FROM issues' ;;
killed-in-restore) "$dolt" "$@"; `+kill+` ;;
*) exec "$dolt" "$@" ;;
esac
`)
	writeExecutable(t, filepath.Join(g.faults, "df"), `#!/bin/sh
[ "$RENEWAL_FAULT" = no-room ] || exec `+real("df")+` "$@"
printf 'Filesystem 1024-blocks Used Available Capacity Mounted\n/dev/x 9 9 1000 99%% /\n'
`)
	writeExecutable(t, filepath.Join(g.faults, "mv"), `#!/bin/sh
`+real("mv")+` "$@" || exit
case "$RENEWAL_FAULT $*" in "killed-between-renames "*/old-hq) `+kill+` ;; esac
`)
}

// runBackup runs the order once, with a fault unless it is empty. The floor is
// lowered to a byte: the fixture is far below the shipped one.
func (g *grownBackupCity) runBackup(t *testing.T, fault string, extra ...string) (string, error) {
	t.Helper()
	doltPack := filepath.Join(repoRootForExamples(t), "examples", "bd", "dolt")
	env := []string{
		"GC_PACK_DIR=" + doltPack,
		"GC_DOLT_DATA_DIR=" + g.dataDir,
		"GC_DOLT_PORT=" + strconv.Itoa(g.serverPt),
		"GC_DOLT_BACKUP_RENEW_FLOOR_BYTES=1",
	}
	if fault != "" {
		env = append(env, "RENEWAL_FAULT="+fault, "PATH="+g.faults+string(os.PathListSeparator)+g.binDir+string(os.PathListSeparator)+
			filepath.Dir(g.bd)+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	return g.run(t, g.cityDir, append(env, extra...), "sh", "-c", `echo $$ > "$1"; exec bash "$2"`, "order",
		g.pidFile, filepath.Join(doltPack, "assets", "scripts", "mol-dog-backup.sh"))
}

func (g *grownBackupCity) mustRunBackup(t *testing.T, extra ...string) string {
	t.Helper()
	out, err := g.runBackup(t, "", extra...)
	if err != nil || !strings.Contains(out, "synced: 1/1") {
		t.Fatalf("the backup order did not sync the scope: %v\n%s", err, out)
	}
	return out
}

// folderBytes adds up the files of a folder. A live store may remove one of
// them meanwhile.
func folderBytes(t *testing.T, dir string) int64 {
	t.Helper()
	var total int64
	err := filepath.WalkDir(dir, func(_ string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			var info os.FileInfo
			if info, err = entry.Info(); err == nil {
				total += info.Size()
			}
		}
		if os.IsNotExist(err) {
			return nil
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return total
}

// backupFacts restores a backup folder on its own and returns what it holds:
// its beads, its short-lived rows and its commits.
func (g *grownBackupCity) backupFacts(t *testing.T, folder string) string {
	t.Helper()
	dir := t.TempDir()
	if out, err := g.run(t, dir, nil, "dolt", "backup", "restore", "file://"+folder, "restored"); err != nil {
		t.Fatalf("restore %s: %v\n%s", folder, err, out)
	}
	return g.facts(t, func(query string) string {
		out, err := g.run(t, filepath.Join(dir, "restored"), nil, "dolt", "sql", "-r", "csv", "-q", query)
		if err != nil {
			t.Fatalf("query the restored %s: %v\n%s", folder, err, out)
		}
		return out
	})
}

func (g *grownBackupCity) liveFacts(t *testing.T) string {
	t.Helper()
	return g.facts(t, func(query string) string { return g.bdIn(t, g.scope, "sql", "--csv", query) })
}

func (g *grownBackupCity) facts(t *testing.T, sql func(string) string) string {
	t.Helper()
	var facts []string
	for _, query := range []string{
		"SELECT id, title FROM issues ORDER BY id",
		"SELECT id, MD5(body) FROM short_lived ORDER BY id",
		"SELECT commit_hash FROM dolt_log",
	} {
		rows, err := csv.NewReader(strings.NewReader(sql(query))).ReadAll()
		if err != nil || len(rows) < 2 {
			t.Fatalf("%s: %d rows, %v", query, len(rows), err)
		}
		for _, row := range rows[1:] {
			facts = append(facts, strings.Join(row, "|"))
		}
	}
	return strings.Join(facts, "\n")
}

func pathExists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return err == nil
}

// tableFiles lists the immutable pieces of a backup folder.
func tableFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		if len(strings.TrimSuffix(entry.Name(), ".darc")) == 32 {
			names = append(names, entry.Name())
		}
	}
	return names
}

func TestBackupOrderRenewsABackupThatOutgrewItsStore(t *testing.T) {
	g := newGrownBackupCity(t, false)
	grown, store := folderBytes(t, g.backup), folderBytes(t, g.store)

	out := g.mustRunBackup(t, "GC_DOLT_BACKUP_RENEW_FLOOR_BYTES="+strconv.FormatInt(1<<30, 10))
	if got := folderBytes(t, g.backup); got < grown || pathExists(t, g.aside) {
		t.Fatalf("a backup under the floor was touched: %d bytes before, %d now\n%s", grown, got, out)
	}

	out = g.mustRunBackup(t)
	renewed := folderBytes(t, g.backup)
	t.Logf("the store %d bytes, its backup %d before and %d after\n%s", store, grown, renewed, out)
	if renewed > 2*folderBytes(t, g.store) {
		t.Fatalf("the backup is still %d bytes for a store of %d\n%s", renewed, folderBytes(t, g.store), out)
	}
	if !strings.Contains(out, "renewed: 1") {
		t.Errorf("the summary does not name the renewal:\n%s", out)
	}
	live := g.liveFacts(t)
	if got := g.backupFacts(t, g.backup); got != live {
		t.Errorf("a restore of the fresh backup differs from the store:\n%s\nwant\n%s", got, live)
	}
	old := filepath.Join(g.aside, "old-hq")
	if got := g.backupFacts(t, old); got != live {
		t.Errorf("the old backup is not whole after the renewal:\n%s\nwant\n%s", got, live)
	}

	g.bdIn(t, g.scope, "create", "--silent", "-t", "task", "after the renewal")
	out = g.mustRunBackup(t)
	if got := g.backupFacts(t, old); got != live {
		t.Fatalf("the old backup did not outlive a sync within its three days:\n%s\nwant\n%s\n%s", got, live, out)
	}
	swapped := strconv.FormatInt(time.Now().Add(-72*time.Hour).Unix(), 10) + "\n"
	if err := os.WriteFile(filepath.Join(g.aside, "swapped-hq"), []byte(swapped), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := g.runBackup(t, "sync-fails", "GC_DOLT_BACKUP_SYNC_ATTEMPTS=1")
	if err != nil || !strings.Contains(out, "synced: 0/1") {
		t.Fatalf("want a run whose sync fails: %v\n%s", err, out)
	}
	if got := g.backupFacts(t, old); got != live {
		t.Fatalf("the old backup did not outlive a failed sync after its three days:\n%s\nwant\n%s", got, live)
	}

	out = g.mustRunBackup(t)
	if pathExists(t, g.aside) {
		t.Errorf("the old backup is still there after three days and a sync:\n%s", out)
	}
	if strings.Contains(out, "renewed: 1") {
		t.Errorf("a second run right after renewed again:\n%s", out)
	}
	if got, want := g.backupFacts(t, g.backup), g.liveFacts(t); got != want || !strings.Contains(got, "after the renewal") {
		t.Errorf("the ordinary sync did not go on in the fresh backup:\n%s\nwant\n%s", got, want)
	}
}

func TestBackupOrderRenewsTheBackupOfAStoreBdOwns(t *testing.T) {
	g := newGrownBackupCity(t, true)
	grown := folderBytes(t, g.backup)
	out := g.mustRunBackup(t)
	if got := folderBytes(t, g.backup); got > grown/2 || !strings.Contains(out, "renewed: 1") {
		t.Fatalf("the backup was not renewed: %d bytes before, %d after\n%s", grown, got, out)
	}
	if got, want := g.backupFacts(t, g.backup), g.liveFacts(t); got != want {
		t.Fatalf("a restore of the fresh backup differs from the store:\n%s\nwant\n%s", got, want)
	}
}

func TestBackupOrderRenewalFaults(t *testing.T) {
	g := newGrownBackupCity(t, false)
	pristine := filepath.Join(g.root, "pristine")
	if err := os.CopyFS(pristine, os.DirFS(g.backup)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		fault  string
		reason string // why the order does not renew; empty when it does, or is killed
	}{
		{"no-room", "free"},
		{"server-ends-call", "read_timeout_millis"},
		{"damaged-piece", "not renewed"},
		{"disk-full-in-restore", "no space left on device"},
		{"restore-differs", "differs"},
		{"branch-missing", "branch"},
		{"store-moves-on", ""},
		{"killed-in-call", ""},
		{"killed-in-restore", ""},
		{"killed-between-renames", ""},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			if err := os.RemoveAll(filepath.Dir(g.backup)); err != nil {
				t.Fatal(err)
			}
			if err := os.CopyFS(g.backup, os.DirFS(pristine)); err != nil {
				t.Fatal(err)
			}
			pieces := tableFiles(t, g.backup)
			g.collectStore(t)
			t.Logf("the store %d bytes, its backup %d", folderBytes(t, g.store), folderBytes(t, g.backup))

			out, err := g.runBackup(t, tc.fault)
			whole := g.backup
			if tc.fault == "store-moves-on" {
				if err != nil || !strings.Contains(out, "renewed: 1") {
					t.Fatalf("writes beside the renewal stopped it: %v\n%s", err, out)
				}
				if got := g.backupFacts(t, g.backup); !strings.Contains(got, "written just before") || strings.Contains(got, "written just after") {
					t.Fatalf("the fresh backup is not the store of the moment it was made:\n%s", got)
				}
				return
			}
			if tc.reason == "" {
				if err == nil {
					t.Fatalf("the run was not killed:\n%s", out)
				}
				if tc.fault == "killed-between-renames" {
					whole = filepath.Join(g.aside, "old-hq")
				}
			} else {
				if err != nil || !strings.Contains(out, "synced: 1/1") || !strings.Contains(out, tc.reason) {
					t.Fatalf("want the ordinary sync and a reason that says %q: %v\n%s", tc.reason, err, out)
				}
				if strings.Contains(out, "renewed: 1") || pathExists(t, g.aside) {
					t.Fatalf("the failed renewal left something beside the backup or was called a success:\n%s", out)
				}
			}
			kept := tableFiles(t, whole)
			for _, piece := range pieces {
				if !slices.Contains(kept, piece) {
					t.Fatalf("the old backup lost %s\n%s", piece, out)
				}
			}
			if got, want := g.backupFacts(t, whole), g.liveFacts(t); got != want {
				t.Fatalf("the old backup is not whole:\n%s\nwant\n%s", got, want)
			}

			// The next run, without the fault, tidies up and renews.
			out = g.mustRunBackup(t)
			if got, limit := folderBytes(t, g.backup), 2*folderBytes(t, g.store); got > limit || !strings.Contains(out, "renewed: 1") {
				t.Fatalf("the next run did not renew the backup: %d bytes, at most %d wanted\n%s", got, limit, out)
			}
			entries, err := os.ReadDir(g.aside)
			if err != nil || len(entries) != 2 || entries[0].Name() != "old-hq" || entries[1].Name() != "swapped-hq" {
				t.Fatalf("left beside the backup: %v, %v, want the old one and the time of the swap\n%s", entries, err, out)
			}
			if got, want := g.backupFacts(t, g.backup), g.liveFacts(t); got != want {
				t.Fatalf("the renewed backup differs from the store:\n%s\nwant\n%s", got, want)
			}
		})
	}
}
