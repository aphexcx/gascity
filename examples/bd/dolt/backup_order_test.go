package dolt_test

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// backupFakeGC is a gc test double for mol-dog-backup.sh. It serves
// `gc rig list --json` and the `gc bd --city C [--rig R] ...` verbs the backup
// order uses (sql SELECT DATABASE(), backup status/init/sync), plus the mail
// and nudge calls, and logs every call. Per-scope behavior is configured
// through environment variables so one double covers every case:
//
//	FAKE_RIG_LIST_JSON       gc rig list --json output (default: no rigs)
//	FAKE_SCOPE_DBS           "city=prod rig:api=apidb" (default city=prod)
//	FAKE_NOT_BD_SCOPES       scopes gc refuses as not bd-backed (file provider)
//	FAKE_UNREACHABLE_SCOPES  scopes whose bd calls fail
//	FAKE_UNSUPPORTED_SCOPES  scopes where backup is refused (proxied, bd v1.3.0)
//	FAKE_CONFIGURED_DBS      databases that already have a backup destination
//	FAKE_STATUS_FAIL_DBS     databases whose backup status fails
//	FAKE_INIT_FAIL_DBS       databases whose backup init fails
//	FAKE_FAILURE_DETAIL      text appended to the unreachable, status, and init errors
//	FAKE_SYNC_FAIL_UNTIL     fail each database's first N syncs (default 0)
//	FAKE_SYNC_STDERR         stderr line a failing sync prints (default: a closed connection)
//	FAKE_SYNC_FIRST_STDERR   overrides FAKE_SYNC_STDERR on a database's first sync
//	FAKE_SYNC_STARTED/FAKE_SYNC_RELEASE  block sync until the release file exists
//	FAKE_MAIL_EXIT           exit status of every gc mail call (default 0)
//	FAKE_MAILBOX             folder that keeps every mail, unread, in a file with its
//	                         dedup key as the first line; as in gc, one that is there
//	                         holds the next one with its key back
//	FAKE_LOCAL_BACKUP        artifact dir every database is registered in
//	FAKE_DATABASE_BYTES      store size in backup status, as bd reports for a store it owns
type backupFakeGC struct {
	logPath string
}

func writeBackupFakeGC(t *testing.T, binDir string) backupFakeGC {
	t.Helper()
	logPath := filepath.Join(binDir, "gc.log")
	stateDir := filepath.Join(binDir, "fake-state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir fake state: %v", err)
	}
	writeExecutable(t, filepath.Join(binDir, "gc"), fmt.Sprintf(`#!/usr/bin/env bash
set -u
log=%s
state=%s
printf 'gc %%s\n' "$*" >> "$log"
if [ "${1:-}" = "rig" ] && [ "${2:-}" = "list" ]; then
  printf '%%s\n' "${FAKE_RIG_LIST_JSON:-{\"rigs\":[]\}}"
  exit 0
fi
if [ "${1:-}" = "mail" ]; then
  [ -n "${FAKE_MAILBOX:-}" ] || exit "${FAKE_MAIL_EXIT:-0}"
  key='' prev='' standing=''
  for arg in "$@"; do
    [ "$prev" != --dedup ] || key=$arg
    prev=$arg
  done
  for mail in "$FAKE_MAILBOX"/*; do
    if [ -f "$mail" ] && [ "$(head -n 1 "$mail")" = "$key" ]; then standing=${mail##*/}; fi
  done
  case "$2:$standing" in
    send:)
      id="mail-$(($(ls "$FAKE_MAILBOX" | wc -l) + 1))"
      printf '%%s\n%%s\n\n%%s\n' "$key" "$5" "$7" > "$FAKE_MAILBOX/$id"
      printf 'Sent message %%s to %%s\n' "$id" "$3"
      ;;
    send:*) printf 'Suppressed duplicate of %%s to %%s (dedup key "%%s")\n' "$standing" "$3" "$key" ;;
    # escalate.sh asks which mails of the key are unread. It may archive none of them.
    archive:?*) printf '{"count":1,"ids":["%%s"]}\n' "$standing" ;;
    *) printf 'fake gc: a call for no unread mail: %%s\n' "$*" >&2; exit 1 ;;
  esac
  exit 0
fi
if [ "${1:-}" != "bd" ]; then
  exit 0
fi
# Real gc prints config warnings on stderr; the order must parse only stdout.
printf 'warning: fake gc stderr noise\n' >&2
shift
scope=city
if [ "${1:-}" = "--city" ]; then shift 2; fi
if [ "${1:-}" = "--rig" ]; then scope="rig:$2"; shift 2; fi
case " ${FAKE_NOT_BD_SCOPES:-} " in
  *" $scope "*) printf 'gc bd: only supported for bd-backed beads providers (resolved "file" for %%s)\n' "$scope" >&2; exit 1 ;;
esac
case " ${FAKE_UNREACHABLE_SCOPES:-} " in
  *" $scope "*) printf 'fake gc: %%s unreachable%%s\n' "$scope" "${FAKE_FAILURE_DETAIL:+ $FAKE_FAILURE_DETAIL}" >&2; exit 1 ;;
esac
db=prod
for pair in ${FAKE_SCOPE_DBS:-}; do
  case "$pair" in "$scope="*) db="${pair#*=}" ;; esac
done
case "${1:-} ${2:-}" in
  "sql --csv")
    printf 'DATABASE()\n%%s\n' "$db"
    ;;
  "backup "*)
    case " ${FAKE_UNSUPPORTED_SCOPES:-} " in
      *" $scope "*)
        printf '{"code":"proxy.backup.unsupported","error":"backup %%s is not supported in proxied-server mode","mutates":false,"schema_version":1}\n' "$2"
        exit 1
        ;;
    esac
    case "$2" in
      status)
        case " ${FAKE_STATUS_FAIL_DBS:-} " in
          *" $db "*) printf 'Error: backup status failed for %%s%%s\n' "$db" "${FAKE_FAILURE_DETAIL:+ $FAKE_FAILURE_DETAIL}" >&2; exit 1 ;;
        esac
        configured=false
        case " ${FAKE_CONFIGURED_DBS:-} " in *" $db "*) configured=true ;; esac
        [ -f "$state/$db.configured" ] && configured=true
        if [ -n "${FAKE_LOCAL_BACKUP:-}" ]; then
          size=''
          if [ -n "${FAKE_DATABASE_BYTES:-}" ]; then size=$(printf ',"database_size":{"bytes":%%s}' "$FAKE_DATABASE_BYTES"); fi
          printf '{"backup":{},"dolt":{"configured":true,"backup_name":"default","backup_url":"file://%%s/%%s"}%%s}\n' "$FAKE_LOCAL_BACKUP" "$db" "$size"
          exit 0
        fi
        printf '{"backup":{},"dolt":{"configured":%%s}}\n' "$configured"
        ;;
      init)
        case " ${FAKE_INIT_FAIL_DBS:-} " in
          *" $db "*) printf 'Error: failed to add backup destination for %%s%%s\n' "$db" "${FAKE_FAILURE_DETAIL:+ $FAKE_FAILURE_DETAIL}" >&2; exit 1 ;;
        esac
        printf '%%s\n' "$3" > "$state/$db.configured"
        printf '{"backup_name":"default","backup_url":"%%s","initialized":true}\n' "$3"
        ;;
      sync)
        printf 'x' >> "$state/$db.syncs"
        if [ -n "${FAKE_SYNC_STARTED:-}" ]; then
          : > "$FAKE_SYNC_STARTED"
          while [ ! -f "$FAKE_SYNC_RELEASE" ]; do sleep 0.05; done
        fi
        attempts=$(wc -c < "$state/$db.syncs" | tr -d ' ')
        if [ "$attempts" -le "${FAKE_SYNC_FAIL_UNTIL:-0}" ]; then
          sync_err='Error: backup sync failed: Error 1105 (HY000): connection was closed'
          if [ -n "${FAKE_SYNC_STDERR:-}" ]; then sync_err=$FAKE_SYNC_STDERR; fi
          if [ "$attempts" -eq 1 ] && [ -n "${FAKE_SYNC_FIRST_STDERR:-}" ]; then sync_err=$FAKE_SYNC_FIRST_STDERR; fi
          printf '%%s\n' "$sync_err" >&2
          exit 1
        fi
        printf '{"synced":true,"duration":"1ms"}\n'
        ;;
    esac
    ;;
esac
exit 0
`, shellQuote(logPath), shellQuote(stateDir)))
	return backupFakeGC{logPath: logPath}
}

func (f backupFakeGC) log(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(f.logPath)
	if err != nil {
		t.Fatalf("read gc log: %v", err)
	}
	return string(data)
}

func syncAttempts(t *testing.T, binDir, db string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(binDir, "fake-state", db+".syncs"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatalf("read sync attempts for %s: %v", db, err)
	}
	return len(data)
}

// runBackupOrder runs mol-dog-backup.sh against a city whose bead scopes are
// served by the fake gc. It never sets any Dolt endpoint: the order must not
// need one.
func runBackupOrder(t *testing.T, binDir, cityPath string, extraEnv ...string) (string, error) {
	t.Helper()
	root := repoRoot(t)
	// The pid of the order's shell is for a stand-in that kills the run.
	cmd := exec.Command("sh", "-c", `echo $$ > "$1"; exec bash "$2"`, "order",
		filepath.Join(binDir, "order.pid"), filepath.Join(root, "assets", "scripts", "mol-dog-backup.sh"))
	cmd.Env = append(filteredEnv(
		"PATH", "GC_CITY_PATH", "GC_PACK_DIR", "GC_DOLT_PORT", "GC_DOLT_HOST",
		"GC_DOLT_DATA_DIR", "GC_BACKUP_DATABASES", "GC_BACKUP_OFFSITE_PATH",
		"GC_BACKUP_OFFSITE_TIMEOUT", "GC_BACKUP_ARTIFACT_DIR", "GC_ESCALATE_SCRIPT",
		"GC_ESCALATE_SEARCH_PACKS", "GC_ESCALATION_RECIPIENT", "GC_SYSTEM_PACKS_DIR",
		"GC_DOLT_BACKUP_RENEW_FACTOR", "GC_DOLT_BACKUP_RENEW_FLOOR_BYTES", "GC_DOLT_BACKUP_RENEW_TIMEOUT_SECS",
		"DOLT_ESCALATE_SCRIPT", "GC_MAINTENANCE_DONE_TARGET", "GC_ORDER_OUTCOME_FILE",
	),
		"PATH="+binDir+":"+os.Getenv("PATH"),
		"GC_CITY_PATH="+cityPath,
		"GC_PACK_DIR="+root,
	)
	cmd.Env = append(cmd.Env, extraEnv...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func mustRunBackupOrder(t *testing.T, binDir, cityPath string, extraEnv ...string) string {
	t.Helper()
	out, err := runBackupOrder(t, binDir, cityPath, extraEnv...)
	if err != nil {
		t.Fatalf("mol-dog-backup.sh failed: %v\n%s", err, out)
	}
	return out
}

type backupOutcome struct {
	Outcome string `json:"outcome"`
	Reason  string `json:"reason"`
	Scopes  []struct {
		Scope  string `json:"scope"`
		Reason string `json:"reason"`
	} `json:"scopes"`
}

func readBackupOutcome(t *testing.T, path string) (backupOutcome, bool) {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) || (err == nil && len(strings.TrimSpace(string(data))) == 0) {
		return backupOutcome{}, false
	}
	if err != nil {
		t.Fatalf("read outcome file: %v", err)
	}
	var out backupOutcome
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("outcome file is not the typed declaration: %v\n%s", err, data)
	}
	return out, true
}

// writeGrownBackup lays out a live store "prod" of storeKB in the managed data
// dir and its backup of backupKB, registered with each other.
func writeGrownBackup(t *testing.T, cityPath string, storeKB, backupKB int) {
	t.Helper()
	const store = ".beads/dolt/prod/.dolt/"
	writeFiles(t, cityPath, map[string]string{
		store + "repo_state.json":    fmt.Sprintf(`{"backups":{"default":{"name":"default","url":"file://%s/.dolt-backup/prod"}}}`, cityPath),
		store + "noms/table":         strings.Repeat("x", storeKB<<10),
		".dolt-backup/prod/manifest": "manifest",
		".dolt-backup/prod/table":    strings.Repeat("x", backupKB<<10),
	})
}

// writeFiles writes files, each with its folder. The names are relative to dir.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// writtenTime is how the order writes down when it swapped two backups.
var writtenTime = regexp.MustCompile(`^\d{10}\n$`)

// checkBackups fails the test unless the artifact dir holds exactly these
// files. In want, "<time>" stands for a written time, "<big>" for a body of more
// than 100 bytes and "<link>" for a symbolic link.
func checkBackups(t *testing.T, artifactDir string, want map[string]string, out string) {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(artifactDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		name := strings.TrimPrefix(path, artifactDir+"/")
		if entry.Type() == fs.ModeSymlink {
			got[name] = "<link>"
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		got[name] = string(body)
		if writtenTime.Match(body) {
			got[name] = "<time>"
		} else if len(body) > 100 {
			got[name] = "<big>"
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the backups are\n%v\nwant\n%v\n%s", got, want, out)
	}
}

// TestBackupOrderDecidesWhichBackupsToRenew covers the decision alone: whether
// the order asks the server for a fresh backup, and what it says when a grown
// one has to stay. The renewal itself runs against a real Dolt in
// examples/gastown/maintenance_backup_renewal_integration_test.go.
func TestBackupOrderDecidesWhichBackupsToRenew(t *testing.T) {
	const lowFloor = "GC_DOLT_BACKUP_RENEW_FLOOR_BYTES=1"
	for _, tc := range []struct {
		name              string
		storeKB, backupKB int
		env               []string
		asks              string // the client that asks the server for a fresh backup
		says              string // why a grown backup has to stay
	}{
		{name: "over four times the store", storeKB: 1000, backupKB: 4200, env: []string{lowFloor}, asks: "dolt"},
		{name: "unusable settings mean the defaults", storeKB: 1000, backupKB: 4200, env: []string{lowFloor, "GC_DOLT_BACKUP_RENEW_FACTOR=x", "GC_DOLT_BACKUP_RENEW_TIMEOUT_SECS=0"}, asks: "dolt"},
		{name: "over a lower factor", storeKB: 1000, backupKB: 2200, env: []string{lowFloor, "GC_DOLT_BACKUP_RENEW_FACTOR=2"}, asks: "dolt"},
		{name: "a store bd owns and measures", storeKB: 9000, backupKB: 4200, env: []string{lowFloor, "FAKE_DATABASE_BYTES=1000000"}, asks: "gc bd"},
		{name: "under four times the store", storeKB: 1000, backupKB: 3000, env: []string{lowFloor}},
		{name: "under the shipped floor", storeKB: 1000, backupKB: 4200},
		{name: "turned off", storeKB: 1000, backupKB: 4200, env: []string{lowFloor, "GC_DOLT_BACKUP_RENEW_FACTOR=0"}},
		{name: "the sync failed", storeKB: 1000, backupKB: 4200, env: []string{lowFloor, "FAKE_SYNC_FAIL_UNTIL=99"}},
		{name: "registered elsewhere", storeKB: 1000, backupKB: 4200, env: []string{lowFloor, "FAKE_LOCAL_BACKUP=/elsewhere"}},
		{name: "store not in the data dir", storeKB: 1000, backupKB: 4200, env: []string{lowFloor, "GC_DOLT_DATA_DIR=/nowhere"}, says: "the size of the live store is unknown"},
		{name: "a store that lost its rows", storeKB: 20, backupKB: 4200, env: []string{lowFloor}, says: "looks like a store that lost its rows"},
		{name: "too big for one call", storeKB: 17000, backupKB: 18000, env: []string{lowFloor, "GC_DOLT_BACKUP_RENEW_FACTOR=1", "GC_DOLT_BACKUP_SYNC_TIMEOUT_SECS=1"}, says: "read_timeout_millis"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cityPath, binDir := resolvedTempDir(t), t.TempDir()
			gc := writeBackupFakeGC(t, binDir)
			writeRecordingTimeout(t, binDir) // no bound: one second is too short for a loaded host
			writeExecutable(t, filepath.Join(binDir, "dolt"), "#!/bin/sh\nprintf 'dolt %s\\n' \"$*\" >> "+shellQuote(gc.logPath)+"\n")
			writeGrownBackup(t, cityPath, tc.storeKB, tc.backupKB)
			artifactDir := filepath.Join(cityPath, ".dolt-backup")

			out := mustRunBackupOrder(t, binDir, cityPath, append([]string{"FAKE_LOCAL_BACKUP=" + artifactDir, "GC_DOLT_PORT=23306"}, tc.env...)...)
			log := gc.log(t)
			// bd ends a plain SQL call to a managed server after ten seconds.
			call := " sql%s CALL DOLT_BACKUP('sync-url', 'file://" + filepath.Join(artifactDir, ".renew", "fresh-prod") + "')\n"
			asked := ""
			switch {
			case strings.Contains(log, "gc bd --city "+cityPath+fmt.Sprintf(call, "")):
				asked = "gc bd"
			case strings.Contains(log, "dolt --host 127.0.0.1 --port 23306 --user root --no-tls --use-db prod"+fmt.Sprintf(call, " -q")):
				asked = "dolt"
			}
			if asked != tc.asks || (asked == "" && strings.Contains(log, "sync-url")) {
				t.Fatalf("asked for a fresh backup through %q, want %q\n%s\n%s", asked, tc.asks, out, log)
			}
			// The double makes no backup, so one that was asked for is not whole.
			wantReport := tc.asks != "" || tc.says != ""
			if got := strings.Contains(out, "not renewed: prod"); got != wantReport || !strings.Contains(out, tc.says) {
				t.Errorf("reported a backup that has to stay: %v, want %v with %q\n%s", got, wantReport, tc.says, out)
			}
			if _, err := os.Stat(filepath.Join(artifactDir, "prod", "manifest")); err != nil {
				t.Errorf("the backup in use was touched: %v", err)
			}
			if _, err := os.Stat(filepath.Join(artifactDir, ".renew")); !os.IsNotExist(err) {
				t.Errorf("something is left beside the backup: %v", err)
			}
		})
	}
}

// writeCutOffRenewal lays out what a run leaves behind that was killed between
// the two renames: no backup in use, the old and the fresh one aside.
func writeCutOffRenewal(t *testing.T, artifactDir, db string) {
	t.Helper()
	writeFiles(t, artifactDir, map[string]string{
		".renew/old-" + db + "/manifest":   "old",
		".renew/fresh-" + db + "/manifest": "fresh",
		".renew/proof-" + db + "/manifest": "proof",
		".renew/swapped-" + db:             "1798200334\n",
	})
}

// writeWatchingRsync installs an rsync that notes whether the source held the
// database's backup when it was called.
func writeWatchingRsync(t *testing.T, binDir, db string) string {
	t.Helper()
	log := filepath.Join(binDir, "rsync.log")
	writeExecutable(t, filepath.Join(binDir, "rsync"), fmt.Sprintf(`#!/bin/sh
for arg; do
  case "$arg" in */.dolt-backup/) [ -f "${arg}%s/manifest" ] && echo whole >> %s || echo hollow >> %s ;; esac
done
`, db, shellQuote(log), shellQuote(log)))
	return log
}

// TestBackupOrderSettlesACutOffRenewalFirst: the run after a kill between the
// two renames may not reach the store at all. It must still give the old backup
// its name back before it publishes, or the offsite copy is deleted as gone.
func TestBackupOrderSettlesACutOffRenewalFirst(t *testing.T) {
	for name, env := range map[string][]string{
		"store unreachable":        {"FAKE_UNREACHABLE_SCOPES=city"},
		"destination unknown":      {"FAKE_STATUS_FAIL_DBS=prod"},
		"database not selected":    {"GC_BACKUP_DATABASES=other"},
		"backup of a rig not seen": {"FAKE_SCOPE_DBS=city=other", "FAKE_CONFIGURED_DBS=other"},
		"sync works":               {"FAKE_CONFIGURED_DBS=prod"},
	} {
		t.Run(name, func(t *testing.T) {
			cityPath, binDir := resolvedTempDir(t), t.TempDir()
			artifactDir := filepath.Join(cityPath, ".dolt-backup")
			writeCutOffRenewal(t, artifactDir, "prod")
			writeBackupFakeGC(t, binDir)
			rsyncLog := writeWatchingRsync(t, binDir, "prod")

			out := mustRunBackupOrder(t, binDir, cityPath, append(env, "GC_BACKUP_OFFSITE_PATH="+t.TempDir())...)
			if body, err := os.ReadFile(filepath.Join(artifactDir, "prod", "manifest")); err != nil || string(body) != "old" {
				t.Errorf("the old backup is not back in its place: %q, %v\n%s", body, err, out)
			}
			if _, err := os.Stat(filepath.Join(artifactDir, ".renew")); !os.IsNotExist(err) {
				t.Errorf("the cut-off renewal was not tidied up: %v\n%s", err, out)
			}
			if seen, err := os.ReadFile(rsyncLog); err != nil || string(seen) != "whole\nwhole\n" {
				t.Errorf("published without the backup: %q, %v\n%s", seen, err, out)
			}
		})
	}
}

// TestBackupOrderPublishesNothingWhileABackupIsAside covers the case where the
// old backup cannot get its name back: an offsite publication would delete its
// copy.
func TestBackupOrderPublishesNothingWhileABackupIsAside(t *testing.T) {
	cityPath, binDir := resolvedTempDir(t), t.TempDir()
	artifactDir := filepath.Join(cityPath, ".dolt-backup")
	writeCutOffRenewal(t, artifactDir, "prod")
	// A folder that no renewal made must not end the look at the others.
	writeFiles(t, artifactDir, map[string]string{".renew/old-/manifest": "no database"})
	gc := writeBackupFakeGC(t, binDir)
	rsyncLog := writeWatchingRsync(t, binDir, "prod")
	writeExecutable(t, filepath.Join(binDir, "mv"), "#!/bin/sh\nexit 1\n")

	out := mustRunBackupOrder(t, binDir, cityPath, "FAKE_UNREACHABLE_SCOPES=city", "GC_BACKUP_OFFSITE_PATH="+t.TempDir())
	if seen, err := os.ReadFile(rsyncLog); !os.IsNotExist(err) {
		t.Errorf("published while the backup is aside: %q, %v", seen, err)
	}
	if !strings.Contains(out, "offsite: unsettled-renewal") || !strings.Contains(gc.log(t), "offsite publication unsettled-renewal") {
		t.Errorf("nobody is told that nothing was published:\n%s\n%s", out, gc.log(t))
	}
	if body, err := os.ReadFile(filepath.Join(artifactDir, ".renew", "old-prod", "manifest")); err != nil || string(body) != "old" {
		t.Errorf("the old backup was touched: %q, %v", body, err)
	}
}

const syncAlwaysFails = "FAKE_SYNC_FAIL_UNTIL=99"

// swappedAgo is what the order has written down when it swapped two backups
// that long ago.
func swappedAgo(ago time.Duration) string {
	return strconv.FormatInt(time.Now().Add(-ago).Unix(), 10) + "\n"
}

// writeReplacedBackup lays out what a finished renewal leaves: the fresh backup
// in use, the old one aside, and the time of the swap unless it is empty.
func writeReplacedBackup(t *testing.T, artifactDir, db, swapped string) {
	t.Helper()
	writeFiles(t, artifactDir, map[string]string{
		db + "/manifest":                 "fresh",
		".renew/old-" + db + "/manifest": "old",
		".renew/old-" + db + "/piece":    "old piece",
	})
	if swapped != "" {
		writeFiles(t, artifactDir, map[string]string{".renew/swapped-" + db: swapped})
	}
}

// checkNothingAside fails the test when the folder beside the backups is there.
func checkNothingAside(t *testing.T, artifactDir, out string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(artifactDir, ".renew")); !os.IsNotExist(err) {
		t.Errorf("something is left beside the backups: %v\n%s", err, out)
	}
}

// TestBackupOrderKeepsTheOldBackupForThreeDays covers the line that deletes: a
// replaced backup goes only when a sync has just worked and three days have
// passed since the time the order wrote down. Until then the order says where
// it lies, how big it is and what it waits for.
func TestBackupOrderKeepsTheOldBackupForThreeDays(t *testing.T) {
	const threeDays = 72 * time.Hour
	const (
		keeps = "The backup job keeps it until <day>, and deletes it by itself after the first sync that works from then on."
		over  = "Its time ended on <day>: the backup job deletes it by itself after the next sync that lands in the new backup."
		stuck = "The backup job does not delete it, because "
	)
	for _, tc := range []struct {
		name    string
		swapped string
		env     []string
		stays   string // what the order says about an old backup that stays; empty when it goes
		mailed  bool   // whether the mail about a failed sync says it too
	}{
		{name: "two days and 23 hours", swapped: swappedAgo(threeDays - time.Hour), stays: keeps},
		{name: "three days", swapped: swappedAgo(threeDays)},
		{name: "three days, the sync fails", swapped: swappedAgo(threeDays), env: []string{syncAlwaysFails}, stays: over, mailed: true},
		{name: "three days, the sync fails for want of room", swapped: swappedAgo(threeDays), env: []string{syncAlwaysFails, "FAKE_SYNC_STDERR=write table: no space left on device"}, stays: over, mailed: true},
		{name: "two hours, the sync fails for want of room", swapped: swappedAgo(2 * time.Hour), env: []string{syncAlwaysFails, "FAKE_SYNC_STDERR=write table: no space left on device"}, stays: keeps, mailed: true},
		{name: "three days, the sync goes elsewhere", swapped: swappedAgo(threeDays), env: []string{"FAKE_LOCAL_BACKUP=/elsewhere"}, stays: over},
		{name: "three days, the store cannot be reached", swapped: swappedAgo(threeDays), env: []string{"FAKE_UNREACHABLE_SCOPES=city"}, stays: over, mailed: true},
		{name: "three days, the database is not selected", swapped: swappedAgo(threeDays), env: []string{"GC_BACKUP_DATABASES=other"}, stays: over},
		{name: "no time", stays: stuck + "<file> is missing."},
		{name: "an empty time", swapped: "\n", stays: stuck + "<file> cannot be read as a time."},
		{name: "half a time", swapped: swappedAgo(30 * 24 * time.Hour)[:6], stays: stuck + "<file> cannot be read as a time."},
		{name: "not a number", swapped: "yesterday!\n", stays: stuck + "<file> cannot be read as a time."},
		{name: "a time with more behind it", swapped: "1700000000 1\n", stays: stuck + "<file> cannot be read as a time."},
		{name: "a time in the future", swapped: swappedAgo(-time.Hour), stays: stuck + "the time in <file> lies in the future."},
		{name: "a number of days beyond counting", swapped: swappedAgo(1000 * 24 * time.Hour), env: []string{"GC_DOLT_BACKUP_RENEW_KEEP_DAYS=99999999999999999999"}, stays: "The backup job keeps it until 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cityPath, binDir := resolvedTempDir(t), t.TempDir()
			artifactDir := filepath.Join(cityPath, ".dolt-backup")
			writeReplacedBackup(t, artifactDir, "prod", tc.swapped)
			gc := writeBackupFakeGC(t, binDir)

			out := mustRunBackupOrder(t, binDir, cityPath,
				append([]string{"FAKE_LOCAL_BACKUP=" + artifactDir, "GC_DOLT_BACKUP_SYNC_ATTEMPTS=1"}, tc.env...)...)
			if tc.stays == "" {
				checkBackups(t, artifactDir, map[string]string{"prod/manifest": "fresh"}, out)
				checkNothingAside(t, artifactDir, out)
				if !strings.Contains(out, "the old one is removed") || strings.Contains(out, "the old backup is at") {
					t.Errorf("the order does not say that the old backup is gone:\n%s", out)
				}
				return
			}
			want := map[string]string{"prod/manifest": "fresh", ".renew/old-prod/manifest": "old", ".renew/old-prod/piece": "old piece"}
			if writtenTime.MatchString(tc.swapped) {
				want[".renew/swapped-prod"] = "<time>"
			} else if tc.swapped != "" {
				want[".renew/swapped-prod"] = tc.swapped
			}
			checkBackups(t, artifactDir, want, out)
			at, _ := strconv.ParseInt(strings.TrimSpace(tc.swapped), 10, 64) // no row names the day of a broken time
			stays := strings.NewReplacer("<day>", time.Unix(at, 0).Add(threeDays).UTC().Format(time.RFC3339),
				"<file>", filepath.Join(artifactDir, ".renew", "swapped-prod")).Replace(tc.stays)
			says := regexp.MustCompile(`(?s)prod: the old backup is at ` + regexp.QuoteMeta(filepath.Join(artifactDir, ".renew", "old-prod")) +
				` \(\d+ KB\)\. ` + regexp.QuoteMeta(stays) +
				`.*\n.*If the disk is full, write to the people who run this city for you before you delete it; never delete the other folder\.(?: --dedup dolt-backup:required-sync)?\n`)
			if !says.MatchString(out) {
				t.Errorf("the output lacks %q:\n%s", says, out)
			}
			if got := says.MatchString(gc.log(t)); got != tc.mailed {
				t.Errorf("the mail about the failed sync names the old backup: %v, want %v\n%s", got, tc.mailed, gc.log(t))
			}
		})
	}
}

// oldBackupLog is where the order writes down what it says of old backups.
func oldBackupLog(cityPath string) string {
	return filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt", "old-backups.log")
}

// readOldBackupLog returns the whole log, or nothing while there is none.
func readOldBackupLog(t *testing.T, cityPath string) string {
	t.Helper()
	body, err := os.ReadFile(oldBackupLog(cityPath))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(body)
}

// leftToRead is all that a person finds after the runs: the mails, and what the
// order keeps in the city. The order's output is not in it, because the
// controller drops that when a run ends with 0.
func leftToRead(t *testing.T, cityPath, mailbox string) string {
	t.Helper()
	var all strings.Builder
	for _, dir := range []string{mailbox, filepath.Join(cityPath, ".gc")} {
		err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			body, err := os.ReadFile(path)
			fmt.Fprintf(&all, "== %s\n%s\n", path, body)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return all.String()
}

// checkWordIsLeft fails the test unless something that is left to read says of
// the database's old backup, put aside at the time swapped, where it lies, how
// big it is and until when it stays.
func checkWordIsLeft(t *testing.T, when, cityPath, mailbox, db, swapped string) {
	t.Helper()
	at, err := strconv.ParseInt(strings.TrimSpace(swapped), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	word := regexp.MustCompile(regexp.QuoteMeta(db+": the old backup is at "+filepath.Join(cityPath, ".dolt-backup", ".renew", "old-"+db)) +
		` \(\d+ KB\)\. The backup job keeps it until ` + time.Unix(at, 0).Add(72*time.Hour).UTC().Format(time.RFC3339) + `, `)
	if left := leftToRead(t, cityPath, mailbox); !word.MatchString(left) {
		t.Errorf("%s: nothing that is left to read has %q:\n%s", when, word, left)
	}
}

// TestBackupOrderNamesAnOldBackupBehindAnUnreadAlarm: a mail about a failed sync
// that nobody has read holds the next ones back. What they say of an old backup
// must be left to read all the same, also when that backup has gone and the next
// one lies in its place.
func TestBackupOrderNamesAnOldBackupBehindAnUnreadAlarm(t *testing.T) {
	cityPath, binDir, mailbox := resolvedTempDir(t), t.TempDir(), t.TempDir()
	artifactDir := filepath.Join(cityPath, ".dolt-backup")
	writeGrownBackup(t, cityPath, 1000, 4200)
	writeBackupFakeGC(t, binDir)
	writeRenewingDolt(t, binDir)
	run := func(env ...string) string {
		t.Helper()
		return mustRunBackupOrder(t, binDir, cityPath, append(env, "FAKE_MAILBOX="+mailbox, "FAKE_LOCAL_BACKUP="+artifactDir,
			"GC_DOLT_PORT=23306", "GC_DOLT_BACKUP_RENEW_FLOOR_BYTES=1", "GC_DOLT_BACKUP_SYNC_ATTEMPTS=1")...)
	}
	renewed := map[string]string{
		"prod/manifest": "fresh\n", ".renew/old-prod/manifest": "manifest", ".renew/old-prod/table": "<big>", ".renew/swapped-prod": "<time>",
	}

	// 1. A sync fails. There is no old backup yet, and nobody reads the mail.
	out := run(syncAlwaysFails)
	alarm, err := os.ReadFile(filepath.Join(mailbox, "mail-1"))
	if err != nil || strings.Contains(string(alarm), "the old backup is at") {
		t.Fatalf("want a mail that names no old backup, got %v\n%s\n%s", err, alarm, out)
	}
	if !strings.Contains(string(alarm), oldBackupLog(cityPath)) {
		t.Errorf("the mail that holds the next ones back does not say where their word on an old backup is kept:\n%s", alarm)
	}

	// 2. A later sync works, and the same run renews the backup.
	out = run()
	checkBackups(t, artifactDir, renewed, out)
	first := swappedAgo(time.Hour)
	writeFiles(t, artifactDir, map[string]string{".renew/swapped-prod": first})

	// 3. A sync fails again while the old backup is there.
	out = run(syncAlwaysFails)
	if !strings.Contains(out, "escalate: incident dolt-backup:required-sync not mailed: its mail mail-1 to human is still unread") {
		t.Fatalf("the second mail was not held back:\n%s", out)
	}
	checkWordIsLeft(t, "a mail was held back", cityPath, mailbox, "prod", first)

	// 4. Three days after the swap, the first sync that works removes it.
	writeFiles(t, artifactDir, map[string]string{".renew/swapped-prod": swappedAgo(72 * time.Hour)})
	out = run()
	checkBackups(t, artifactDir, map[string]string{"prod/manifest": "fresh\n"}, out)
	checkWordIsLeft(t, "the old backup has gone", cityPath, mailbox, "prod", first)

	// 5. The backup outgrows its store once more. Mail 1 is still unread.
	writeGrownBackup(t, cityPath, 1000, 4200)
	out = run()
	checkBackups(t, artifactDir, renewed, out)
	second, err := os.ReadFile(filepath.Join(artifactDir, ".renew", "swapped-prod"))
	if err != nil {
		t.Fatal(err)
	}
	checkWordIsLeft(t, "the next one is there", cityPath, mailbox, "prod", first)
	checkWordIsLeft(t, "the next one is there", cityPath, mailbox, "prod", string(second))
}

// TestBackupOrderNamesOldBackupsWhileAnotherDatabaseFails: the alarm about a
// database that fails in every run stays unread, and meanwhile the backups of two
// others are replaced, one after the other.
func TestBackupOrderNamesOldBackupsWhileAnotherDatabaseFails(t *testing.T) {
	cityPath, binDir, mailbox := resolvedTempDir(t), t.TempDir(), t.TempDir()
	artifactDir := filepath.Join(cityPath, ".dolt-backup")
	writeBackupFakeGC(t, binDir)
	run := func() string {
		t.Helper()
		return mustRunBackupOrder(t, binDir, cityPath, "FAKE_MAILBOX="+mailbox, "FAKE_LOCAL_BACKUP="+artifactDir,
			`FAKE_RIG_LIST_JSON={"rigs":[{"name":"api","hq":false},{"name":"ops","hq":false}]}`,
			"FAKE_SCOPE_DBS=city=prod rig:api=apidb", "FAKE_UNREACHABLE_SCOPES=rig:ops")
	}
	prod, apidb := swappedAgo(2*time.Hour), swappedAgo(time.Hour)

	run()
	writeReplacedBackup(t, artifactDir, "prod", prod)
	run()
	checkWordIsLeft(t, "one old backup", cityPath, mailbox, "prod", prod)
	writeReplacedBackup(t, artifactDir, "apidb", apidb)
	out := run()
	checkWordIsLeft(t, "two old backups", cityPath, mailbox, "prod", prod)
	checkWordIsLeft(t, "two old backups", cityPath, mailbox, "apidb", apidb)

	// The same two once more add nothing.
	both := readOldBackupLog(t, cityPath)
	out += run()
	if again := readOldBackupLog(t, cityPath); again != both {
		t.Errorf("a run with nothing new changed the log from\n%s\nto\n%s", both, again)
	}
	// When one of them has gone, the last entry names the other one alone.
	writeFiles(t, artifactDir, map[string]string{".renew/swapped-apidb": swappedAgo(72 * time.Hour)})
	out += run()
	if left := readOldBackupLog(t, cityPath); !regexp.MustCompile(`\nIf the disk is full, .*\n.*Z\nprod: .*\nIf the disk is full, .*\n$`).MatchString(left) {
		t.Errorf("one old backup has gone, and the log does not end with the other one alone:\n%s", left)
	}
	if mails, err := os.ReadDir(mailbox); err != nil || len(mails) != 1 {
		t.Errorf("want the one unread mail, got %v, %v\n%s", mails, err, out)
	}
}

// TestBackupOrderWritesDownEachChangeOnce: the log grows when the order has
// something new to say and not with every run, and no run takes anything away.
func TestBackupOrderWritesDownEachChangeOnce(t *testing.T) {
	cityPath, binDir := resolvedTempDir(t), t.TempDir()
	artifactDir := filepath.Join(cityPath, ".dolt-backup")
	writeBackupFakeGC(t, binDir)
	const (
		keeps = "The backup job keeps it until "
		stuck = "The backup job does not delete it, because "
		over  = "Its time ended on "
	)
	timeFile := filepath.Join(artifactDir, ".renew", "swapped-prod")
	swapped := swappedAgo(time.Hour)
	before := ""
	for _, step := range []struct {
		name string
		lay  func() error
		adds string // what the run adds to the log; empty when it adds nothing
	}{
		{"no old backup", func() error { return nil }, ""},
		{"an old backup", func() error { writeReplacedBackup(t, artifactDir, "prod", swapped); return nil }, keeps},
		{"nothing new", func() error { return nil }, ""},
		{"its time is gone", func() error { return os.Remove(timeFile) }, stuck},
		{"still gone", func() error { return nil }, ""},
		{"its time is back", func() error { return os.WriteFile(timeFile, []byte(swapped), 0o600) }, keeps},
		// The run writes before its syncs, and the one that works removes the backup.
		{"its days are over", func() error { return os.WriteFile(timeFile, []byte(swappedAgo(72*time.Hour)), 0o600) }, over},
		{"it has gone", func() error { return nil }, ""},
	} {
		if err := step.lay(); err != nil {
			t.Fatal(err)
		}
		// With the lock elsewhere, nothing else makes the folder of the log.
		out := mustRunBackupOrder(t, binDir, cityPath, "FAKE_LOCAL_BACKUP="+artifactDir, "GC_DOLT_BACKUP_LOCK_FILE="+filepath.Join(binDir, "lock"))
		log := readOldBackupLog(t, cityPath)
		adds := "^$"
		if step.adds != "" {
			adds = `^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ\nprod: the old backup is at .* KB\)\. ` + step.adds +
				`.*\nIf the disk is full, write to the people who run this city for you before you delete it; never delete the other folder\.\n$`
		}
		added, kept := strings.CutPrefix(log, before)
		if !kept || !regexp.MustCompile(adds).MatchString(added) {
			t.Fatalf("%s: the run added %q to the log and kept the rest: %v; want %q\n%s", step.name, added, kept, adds, out)
		}
		before = log
	}
	checkNothingAside(t, artifactDir, before)
}

// TestBackupOrderRunsOnWithoutItsLog: what the order does with the backups does
// not depend on whether it can write its word down.
func TestBackupOrderRunsOnWithoutItsLog(t *testing.T) {
	cityPath, binDir := resolvedTempDir(t), t.TempDir()
	artifactDir := filepath.Join(cityPath, ".dolt-backup")
	writeReplacedBackup(t, artifactDir, "prod", swappedAgo(72*time.Hour))
	writeBackupFakeGC(t, binDir)
	if err := os.MkdirAll(oldBackupLog(cityPath), 0o755); err != nil { // a folder has its name
		t.Fatal(err)
	}

	out := mustRunBackupOrder(t, binDir, cityPath, "FAKE_LOCAL_BACKUP="+artifactDir)
	checkBackups(t, artifactDir, map[string]string{"prod/manifest": "fresh"}, out)
	checkNothingAside(t, artifactDir, out)
	if !strings.Contains(out, "backup: cannot write to "+oldBackupLog(cityPath)) || !strings.Contains(out, "synced: 1/1") {
		t.Errorf("the order does not name the log, or it did not go on:\n%s", out)
	}
}

// TestBackupOrderSyncsBeforeItLooksBehindALink: an old backup that was moved
// away may lie on a disk that does not answer. That must not hold up the syncs.
func TestBackupOrderSyncsBeforeItLooksBehindALink(t *testing.T) {
	cityPath, binDir := resolvedTempDir(t), t.TempDir()
	artifactDir := filepath.Join(cityPath, ".dolt-backup")
	writeFiles(t, artifactDir, map[string]string{"prod/manifest": "fresh", "kept/manifest": "old", ".renew/swapped-prod": swappedAgo(time.Hour)})
	if err := os.Symlink("../kept", filepath.Join(artifactDir, ".renew", "old-prod")); err != nil {
		t.Fatal(err)
	}
	gc := writeBackupFakeGC(t, binDir)
	writeExecutable(t, filepath.Join(binDir, "du"), "#!/bin/sh\necho du >> "+shellQuote(gc.logPath)+"\nexec /usr/bin/du \"$@\"\n")

	out := mustRunBackupOrder(t, binDir, cityPath, "FAKE_LOCAL_BACKUP="+artifactDir)
	if before, _, synced := strings.Cut(gc.log(t), " backup sync "); !synced || strings.Contains(before, "du\n") {
		t.Errorf("the order looked at the old backup before its sync:\n%s", gc.log(t))
	}
	if log := readOldBackupLog(t, cityPath); !strings.Contains(log, "The backup job does not delete it, because of the link at ") {
		t.Errorf("the log lacks the word on the old backup:\n%s\n%s", log, out)
	}
}

// TestBackupOrderReadsTheNumberOfDays covers the setting. Each row has two
// databases, whose old backups are just short of the days and just past them.
func TestBackupOrderReadsTheNumberOfDays(t *testing.T) {
	for value, days := range map[string]time.Duration{
		"1": 1, "10": 10, "010": 10, "08": 8,
		"0": 3, "000": 3, "000003": 3, "-1": 3, "": 3, "soon": 3, "1.5": 3, "2 days": 3,
	} {
		t.Run("days="+value, func(t *testing.T) {
			cityPath, binDir := resolvedTempDir(t), t.TempDir()
			artifactDir := filepath.Join(cityPath, ".dolt-backup")
			writeReplacedBackup(t, artifactDir, "prod", swappedAgo(days*24*time.Hour-time.Hour))
			writeReplacedBackup(t, artifactDir, "apidb", swappedAgo(days*24*time.Hour))
			writeBackupFakeGC(t, binDir)

			out := mustRunBackupOrder(t, binDir, cityPath, "FAKE_LOCAL_BACKUP="+artifactDir,
				`FAKE_RIG_LIST_JSON={"rigs":[{"name":"api","hq":false}]}`, "FAKE_SCOPE_DBS=city=prod rig:api=apidb",
				"GC_DOLT_BACKUP_RENEW_KEEP_DAYS="+value)
			checkBackups(t, artifactDir, map[string]string{
				"prod/manifest": "fresh", ".renew/old-prod/manifest": "old", ".renew/old-prod/piece": "old piece", ".renew/swapped-prod": "<time>",
				"apidb/manifest": "fresh",
			}, out)
		})
	}
}

// writeRenewingDolt installs a dolt that serves a whole renewal: it makes the
// fresh backup it is asked for and restores it.
func writeRenewingDolt(t *testing.T, binDir string) {
	t.Helper()
	writeExecutable(t, filepath.Join(binDir, "dolt"), `#!/bin/sh
case "$*" in
*sync-url*)
  fresh=$(printf '%s' "$*" | sed "s/.*file:\/\///; s/'.*//")
  mkdir -p "$fresh" && echo fresh > "$fresh/manifest" ;;
"backup restore "*) mkdir restored && echo proof > restored/store ;;
esac
`)
}

// TestBackupOrderKilledAroundTheSwap kills the run at each step of the swap.
// The next run must leave one whole backup in use, and an old one beside it
// only with the time that lets it go.
func TestBackupOrderKilledAroundTheSwap(t *testing.T) {
	inUse := func(more map[string]string) map[string]string {
		files := map[string]string{"prod/manifest": "manifest", "prod/table": "<big>"}
		for name, body := range more {
			files[name] = body
		}
		return files
	}
	swapped := map[string]string{
		"prod/manifest": "fresh\n", ".renew/old-prod/manifest": "manifest", ".renew/old-prod/table": "<big>", ".renew/swapped-prod": "<time>",
	}
	for _, tc := range []struct {
		name       string
		renames    int               // how many renames the renewal makes before the kill
		left, next map[string]string // the files after the kill, and after the next run
	}{
		{"before the time is written", 0, inUse(map[string]string{
			".renew/fresh-prod/manifest": "fresh\n", ".renew/proof-prod/restored/store": "proof\n", ".renew/swapping-prod": "<time>",
		}), inUse(nil)},
		{"between the time and the first rename", 1, inUse(map[string]string{
			".renew/fresh-prod/manifest": "fresh\n", ".renew/proof-prod/restored/store": "proof\n", ".renew/swapped-prod": "<time>",
		}), inUse(nil)},
		{"between the two renames", 2, map[string]string{
			".renew/fresh-prod/manifest": "fresh\n", ".renew/proof-prod/restored/store": "proof\n", ".renew/swapped-prod": "<time>",
			".renew/old-prod/manifest": "manifest", ".renew/old-prod/table": "<big>",
		}, inUse(nil)},
		{"after the second rename", 3, map[string]string{
			"prod/manifest": "fresh\n", ".renew/proof-prod/restored/store": "proof\n", ".renew/swapped-prod": "<time>",
			".renew/old-prod/manifest": "manifest", ".renew/old-prod/table": "<big>",
		}, swapped},
		{"not at all", 9, swapped, swapped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cityPath, binDir := resolvedTempDir(t), t.TempDir()
			artifactDir := filepath.Join(cityPath, ".dolt-backup")
			writeGrownBackup(t, cityPath, 1000, 4200)
			writeBackupFakeGC(t, binDir)
			writeRenewingDolt(t, binDir)
			realMv, err := exec.LookPath("mv")
			if err != nil {
				t.Fatal(err)
			}
			writeExecutable(t, filepath.Join(binDir, "mv"), fmt.Sprintf(`#!/bin/sh
[ -n "${RENAMES:-}" ] || exec %[1]s "$@"
echo x >> %[2]s/renames
made=$(grep -c x %[2]s/renames)
[ "$made" -gt "$RENAMES" ] || %[1]s "$@" || exit
[ "$made" -lt "$RENAMES" ] || { kill -KILL "$(cat %[2]s/order.pid)"; exit 1; }
`, shellQuote(realMv), shellQuote(binDir)))
			env := []string{"FAKE_LOCAL_BACKUP=" + artifactDir, "GC_DOLT_PORT=23306", "GC_DOLT_BACKUP_RENEW_FLOOR_BYTES=1"}

			start := time.Now().Unix()
			out, err := runBackupOrder(t, binDir, cityPath, append(env, "RENAMES="+strconv.Itoa(tc.renames))...)
			if killed := tc.renames < 4; (err != nil) != killed {
				t.Fatalf("the run ended with %v, want a kill: %v\n%s", err, killed, out)
			}
			checkBackups(t, artifactDir, tc.left, out)
			timeFile := filepath.Join(artifactDir, ".renew", "swapped-prod")
			if body, err := os.ReadFile(timeFile); err == nil {
				at, err := strconv.ParseInt(strings.TrimSpace(string(body)), 10, 64)
				if err != nil || at < start || at > time.Now().Unix() {
					t.Errorf("wrote down %q as the time of a swap after %d: %v", body, start, err)
				}
				goes := time.Unix(at, 0).Add(72 * time.Hour).UTC().Format(time.RFC3339)
				if tc.renames > 3 && !strings.Contains(out, "KB). The backup job keeps it until "+goes+",") {
					t.Errorf("the renewal does not say where the old backup lies and that it stays until %s:\n%s", goes, out)
				}
			}

			env = append(env, "GC_DOLT_BACKUP_RENEW_FACTOR=0")
			out = mustRunBackupOrder(t, binDir, cityPath, env...)
			checkBackups(t, artifactDir, tc.next, out)
			last := tc.next
			if _, aside := tc.next[".renew/swapped-prod"]; aside {
				last = map[string]string{"prod/manifest": "fresh\n"}
				writeFiles(t, artifactDir, map[string]string{".renew/swapped-prod": swappedAgo(72 * time.Hour)})
			}
			out = mustRunBackupOrder(t, binDir, cityPath, env...)
			checkBackups(t, artifactDir, last, out)
			checkNothingAside(t, artifactDir, out)
		})
	}
}

// TestBackupOrderDoesNotSwapWithoutATime: an old backup whose time was never
// written down would stay for good, so the swap is not made at all.
func TestBackupOrderDoesNotSwapWithoutATime(t *testing.T) {
	for _, tc := range []struct{ name, tool, body string }{
		{"no clock", "date", "exit 1"},
		{"a clock that starts in 1970", "date", "echo 86400"},
		{"the file cannot get its name", "mv", "exit 1"},
		{"the file stays empty on a full disk", "cat", `case "$*" in */swapping-prod) ;; *) exec /bin/cat "$@" ;; esac`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cityPath, binDir := resolvedTempDir(t), t.TempDir()
			artifactDir := filepath.Join(cityPath, ".dolt-backup")
			writeGrownBackup(t, cityPath, 1000, 4200)
			writeBackupFakeGC(t, binDir)
			writeRenewingDolt(t, binDir)
			writeExecutable(t, filepath.Join(binDir, tc.tool), "#!/bin/sh\n"+tc.body+"\n")

			out := mustRunBackupOrder(t, binDir, cityPath, "FAKE_LOCAL_BACKUP="+artifactDir, "GC_DOLT_PORT=23306", "GC_DOLT_BACKUP_RENEW_FLOOR_BYTES=1")
			checkBackups(t, artifactDir, map[string]string{"prod/manifest": "manifest", "prod/table": "<big>"}, out)
			checkNothingAside(t, artifactDir, out)
			if !strings.Contains(out, "not renewed: the time of the swap cannot be written down") {
				t.Errorf("the order does not say why it did not renew:\n%s", out)
			}
		})
	}
}

// TestBackupOrderRenewsAgainInTheRunThatRemovesTheOldBackup: the time of the
// backup that has just gone must not stand in the way of the next swap.
func TestBackupOrderRenewsAgainInTheRunThatRemovesTheOldBackup(t *testing.T) {
	cityPath, binDir := resolvedTempDir(t), t.TempDir()
	artifactDir := filepath.Join(cityPath, ".dolt-backup")
	writeGrownBackup(t, cityPath, 1000, 4200)
	gone := swappedAgo(72 * time.Hour)
	writeFiles(t, artifactDir, map[string]string{".renew/old-prod/manifest": "older", ".renew/swapped-prod": gone})
	writeBackupFakeGC(t, binDir)
	writeRenewingDolt(t, binDir)

	out := mustRunBackupOrder(t, binDir, cityPath, "FAKE_LOCAL_BACKUP="+artifactDir, "GC_DOLT_PORT=23306", "GC_DOLT_BACKUP_RENEW_FLOOR_BYTES=1")
	checkBackups(t, artifactDir, map[string]string{
		"prod/manifest": "fresh\n", ".renew/old-prod/manifest": "manifest", ".renew/old-prod/table": "<big>", ".renew/swapped-prod": "<time>",
	}, out)
	if body, err := os.ReadFile(filepath.Join(artifactDir, ".renew", "swapped-prod")); err != nil || string(body) == gone {
		t.Errorf("the new old backup has the time of the one before it: %q, %v\n%s", body, err, out)
	}
}

// TestBackupOrderDoesNotRenewWhenAFolderHasTheNameOfTheTime: no time could be
// written down in the end, so the server is not asked for a fresh backup.
func TestBackupOrderDoesNotRenewWhenAFolderHasTheNameOfTheTime(t *testing.T) {
	for _, name := range []string{"swapped-prod", "swapping-prod"} {
		t.Run(name, func(t *testing.T) {
			cityPath, binDir := resolvedTempDir(t), t.TempDir()
			artifactDir := filepath.Join(cityPath, ".dolt-backup")
			writeGrownBackup(t, cityPath, 1000, 4200)
			writeFiles(t, artifactDir, map[string]string{".renew/" + name + "/note": "made by hand"})
			writeBackupFakeGC(t, binDir)
			writeRenewingDolt(t, binDir)

			out := mustRunBackupOrder(t, binDir, cityPath, "FAKE_LOCAL_BACKUP="+artifactDir, "GC_DOLT_PORT=23306", "GC_DOLT_BACKUP_RENEW_FLOOR_BYTES=1")
			checkBackups(t, artifactDir, map[string]string{
				"prod/manifest": "manifest", "prod/table": "<big>", ".renew/" + name + "/note": "made by hand",
			}, out)
			if !strings.Contains(out, "not renewed: an unfinished renewal is still in ") {
				t.Errorf("the order does not say why it did not renew:\n%s", out)
			}
		})
	}
}

// TestBackupOrderTouchesNothingBesideALink: no renewal makes a link at or in
// .renew, but somebody short of disk may move an old backup, or all of .renew,
// and leave one. What is removed through a link is gone where it leads.
func TestBackupOrderTouchesNothingBesideALink(t *testing.T) {
	over := swappedAgo(72 * time.Hour)
	for _, tc := range []struct {
		name, link, leadsTo string
		files               map[string]string // beside prod, the backup in use, and kept
	}{
		{"fresh, to the backup in use", ".renew/fresh-prod", "../prod", nil},
		{"fresh, beside a real leftover", ".renew/fresh-prod", "../prod", map[string]string{".renew/proof-prod/store": "proof"}},
		{"old, moved away, its days are over", ".renew/old-prod", "../kept", map[string]string{".renew/swapped-prod": over}},
		{"old, of a database without a backup in use", ".renew/old-gone", "../kept", nil},
		{"proof", ".renew/proof-prod", "../kept", nil},
		{"the time", ".renew/swapped-prod", "../kept/manifest", nil},
		{"a link that leads nowhere", ".renew/old-prod", "../nowhere", nil},
		{"one that is no database", ".renew/note", "../kept", nil},
		{"one of another database", ".renew/fresh-other", "../kept", map[string]string{".renew/old-prod/manifest": "old", ".renew/swapped-prod": over}},
		{"all of .renew, moved away, the days are over", ".renew", "disk2", map[string]string{"disk2/old-prod/manifest": "old", "disk2/swapped-prod": over}},
		{"all of .renew, moved away, a renewal cut off", ".renew", "disk2", map[string]string{"disk2/old-gone/manifest": "old", "disk2/fresh-gone/manifest": "fresh"}},
		{".renew leads to the backups themselves", ".renew", ".", map[string]string{"fresh-foo/manifest": "in use", "old-bar/manifest": "in use"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cityPath, binDir := resolvedTempDir(t), t.TempDir()
			artifactDir := filepath.Join(cityPath, ".dolt-backup")
			files := map[string]string{"prod/manifest": "in use", "prod/piece": "piece", "kept/manifest": "kept", "kept/piece": "kept piece"}
			for name, body := range tc.files {
				files[name] = body
			}
			writeFiles(t, artifactDir, files)
			link := filepath.Join(artifactDir, tc.link)
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(tc.leadsTo, link); err != nil {
				t.Fatal(err)
			}
			writeBackupFakeGC(t, binDir)

			out := mustRunBackupOrder(t, binDir, cityPath, "FAKE_LOCAL_BACKUP="+artifactDir)
			files[tc.link] = "<link>"
			for name, body := range files {
				if body == over {
					files[name] = "<time>"
				}
			}
			checkBackups(t, artifactDir, files, out)
			if !strings.Contains(out, "backup: a link is at "+link+":") || strings.Contains(out, "deletes it by itself") {
				t.Errorf("the link is not named, or the order promises to delete beside it:\n%s", out)
			}
			olds, err := filepath.Glob(filepath.Join(artifactDir, ".renew", "old-*", "manifest"))
			if err != nil {
				t.Fatal(err)
			}
			if says := strings.Contains(out, "The backup job does not delete it, because of the link at "+link+"."); says != (len(olds) > 0) {
				t.Errorf("old backups beside the link: %v, but the order speaks of one: %v\n%s", olds, says, out)
			}
			if strings.Contains(out, "(0 KB)") {
				t.Errorf("the size is that of a link, not of the backup:\n%s", out)
			}
		})
	}
}

// TestBackupOrderPublishesBesideALink: a link made by hand hides no backup, so
// the offsite copy goes on. A real old backup without its name holds it up, also
// when a link keeps the order from giving the name back.
func TestBackupOrderPublishesBesideALink(t *testing.T) {
	for _, tc := range []struct {
		name, link, leadsTo string
		files               map[string]string
		status              string
	}{
		{"an old backup that is a link", ".renew/old-gone", "../kept", map[string]string{"kept/manifest": "kept"}, "ok"},
		{"a cut-off renewal beside a link", ".renew/note", "../kept", map[string]string{".renew/old-gone/manifest": "old"}, "unsettled-renewal"},
		{"a cut-off renewal in a linked .renew", ".renew", "disk2", map[string]string{"disk2/old-gone/manifest": "old"}, "unsettled-renewal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cityPath, binDir := resolvedTempDir(t), t.TempDir()
			artifactDir := filepath.Join(cityPath, ".dolt-backup")
			writeFiles(t, artifactDir, tc.files)
			link := filepath.Join(artifactDir, tc.link)
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(tc.leadsTo, link); err != nil {
				t.Fatal(err)
			}
			writeBackupFakeGC(t, binDir)
			rsyncLog := writeBackupFakeRsyncTool(t, binDir, 0)

			out := mustRunBackupOrder(t, binDir, cityPath, "FAKE_LOCAL_BACKUP="+artifactDir, "GC_BACKUP_OFFSITE_PATH="+t.TempDir())
			if !strings.Contains(out, "offsite: "+tc.status) {
				t.Errorf("want the offsite copy to end with %q:\n%s", tc.status, out)
			}
			if _, err := os.Stat(rsyncLog); (err == nil) != (tc.status == "ok") {
				t.Errorf("rsync was called: %v, want it only when nothing is held up", err == nil)
			}
		})
	}
}

// TestBackupOrderDoesNotRenewThroughALink: with .renew itself on another disk a
// rename would be a copy, and a run killed in it could leave half a backup in use.
func TestBackupOrderDoesNotRenewThroughALink(t *testing.T) {
	for _, link := range []string{".renew", ".renew/old-prod"} {
		t.Run(link, func(t *testing.T) {
			cityPath, binDir := resolvedTempDir(t), t.TempDir()
			artifactDir := filepath.Join(cityPath, ".dolt-backup")
			writeGrownBackup(t, cityPath, 1000, 4200)
			leadsTo := t.TempDir()
			if link != ".renew" {
				leadsTo = "../nowhere"
				if err := os.Mkdir(filepath.Join(artifactDir, ".renew"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(leadsTo, filepath.Join(artifactDir, link)); err != nil {
				t.Fatal(err)
			}
			gc := writeBackupFakeGC(t, binDir)
			writeExecutable(t, filepath.Join(binDir, "dolt"), "#!/bin/sh\nprintf 'dolt %s\\n' \"$*\" >> "+shellQuote(gc.logPath)+"\n")

			out := mustRunBackupOrder(t, binDir, cityPath, "FAKE_LOCAL_BACKUP="+artifactDir, "GC_DOLT_PORT=23306", "GC_DOLT_BACKUP_RENEW_FLOOR_BYTES=1")
			checkBackups(t, artifactDir, map[string]string{"prod/manifest": "manifest", "prod/table": "<big>", link: "<link>"}, out)
			if log := gc.log(t); strings.Contains(log, "sync-url") || !strings.Contains(out, "not renewed: a link that no renewal made is at ") {
				t.Errorf("want no fresh backup, and the link as the reason:\n%s\n%s", out, log)
			}
		})
	}
}

// TestBackupOrderDeletesNothingToGiveABackupItsNameBack: the name of an old
// backup may be taken by an empty folder, which the order itself makes. A folder
// with something in it stays, also without a manifest.
func TestBackupOrderDeletesNothingToGiveABackupItsNameBack(t *testing.T) {
	for _, tc := range []struct {
		name        string
		files, left map[string]string
	}{
		{
			"an empty folder",
			map[string]string{".renew/old-rig/manifest": "old"},
			map[string]string{"rig/manifest": "old"},
		},
		{
			"a folder with pieces",
			map[string]string{".renew/old-rig/manifest": "old", "rig/piece": "no manifest here"},
			map[string]string{".renew/old-rig/manifest": "old", "rig/piece": "no manifest here"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cityPath, binDir := resolvedTempDir(t), t.TempDir()
			artifactDir := filepath.Join(cityPath, ".dolt-backup")
			if err := os.MkdirAll(filepath.Join(artifactDir, "rig"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFiles(t, artifactDir, tc.files)
			writeBackupFakeGC(t, binDir)

			out := mustRunBackupOrder(t, binDir, cityPath, "FAKE_LOCAL_BACKUP="+artifactDir)
			checkBackups(t, artifactDir, tc.left, out)
		})
	}
}

// TestBackupOrderFinishesACutOffRemoval covers a run that was killed while it
// removed an old backup, or while it wrote down a time. A time without a backup
// goes also when its database is not part of the next run.
func TestBackupOrderFinishesACutOffRemoval(t *testing.T) {
	const notInTheRun = "GC_BACKUP_DATABASES=other"
	for _, tc := range []struct {
		name string
		left map[string]string
		env  string
	}{
		{"the pieces are left", map[string]string{".renew/old-prod/piece": "old piece", ".renew/swapped-prod": swappedAgo(72 * time.Hour)}, "GC_BACKUP_DATABASES=prod"},
		{"the time is left", map[string]string{".renew/swapped-prod": swappedAgo(72 * time.Hour)}, notInTheRun},
		{"half a time is left", map[string]string{".renew/swapping-prod": "17"}, notInTheRun},
		{"both times, no backup", map[string]string{".renew/swapping-prod": "17", ".renew/swapped-prod": swappedAgo(time.Hour)}, notInTheRun},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cityPath, binDir := resolvedTempDir(t), t.TempDir()
			artifactDir := filepath.Join(cityPath, ".dolt-backup")
			writeFiles(t, artifactDir, map[string]string{"prod/manifest": "fresh"})
			writeFiles(t, artifactDir, tc.left)
			writeBackupFakeGC(t, binDir)

			out := mustRunBackupOrder(t, binDir, cityPath, "FAKE_LOCAL_BACKUP="+artifactDir, tc.env)
			checkBackups(t, artifactDir, map[string]string{"prod/manifest": "fresh"}, out)
			checkNothingAside(t, artifactDir, out)
		})
	}
}

// TestBackupOrderKeepsTheOldBackupWhenItMust covers two runs after the three
// days in which a tool fails. While no backup is in use, the old one is the only
// one. And when its removal stops halfway, the time must outlive it, or what is
// left would never go.
func TestBackupOrderKeepsTheOldBackupWhenItMust(t *testing.T) {
	for _, tc := range []struct {
		name, tool, fails string
		files, left       map[string]string
	}{
		{
			"no backup is in use and the old one cannot get its name", "mv", "*",
			map[string]string{".renew/old-prod/manifest": "old", ".renew/old-prod/piece": "old piece"},
			map[string]string{".renew/old-prod/manifest": "old", ".renew/old-prod/piece": "old piece", ".renew/swapped-prod": "<time>"},
		},
		{
			"the removal stops halfway", "rm", "*-rf*/old-prod",
			map[string]string{"prod/manifest": "fresh", ".renew/old-prod/manifest": "old", ".renew/old-prod/piece": "old piece"},
			map[string]string{"prod/manifest": "fresh", ".renew/old-prod/piece": "old piece", ".renew/swapped-prod": "<time>"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cityPath, binDir := resolvedTempDir(t), t.TempDir()
			artifactDir := filepath.Join(cityPath, ".dolt-backup")
			writeFiles(t, artifactDir, tc.files)
			writeFiles(t, artifactDir, map[string]string{".renew/swapped-prod": swappedAgo(72 * time.Hour)})
			writeBackupFakeGC(t, binDir)
			shim := filepath.Join(binDir, tc.tool)
			writeExecutable(t, shim, "#!/bin/sh\ncase \"$*\" in "+tc.fails+") exit 1 ;; esac\nexec /bin/"+tc.tool+" \"$@\"\n")

			out := mustRunBackupOrder(t, binDir, cityPath, "FAKE_LOCAL_BACKUP="+artifactDir)
			checkBackups(t, artifactDir, tc.left, out)

			if err := os.Remove(shim); err != nil {
				t.Fatal(err)
			}
			out = mustRunBackupOrder(t, binDir, cityPath, "FAKE_LOCAL_BACKUP="+artifactDir)
			checkNothingAside(t, artifactDir, out)
			if _, err := os.Stat(filepath.Join(artifactDir, "prod", "manifest")); err != nil {
				t.Errorf("no backup is in use after the next run: %v\n%s", err, out)
			}
		})
	}
}

// TestBackupOrderPassesOverNamesThatAreNoDatabase: a name under .renew that no
// renewal made, by a hand or a script, must not lead to a backup. The offsite
// copy goes on, because such a folder hides no backup of this order.
func TestBackupOrderPassesOverNamesThatAreNoDatabase(t *testing.T) {
	for _, name := range []string{
		"old-", "old-a.b", "old-a b", "old-..", "old-\u00e9", "fresh-", "fresh-a.b", "proof-a b", "swapped-", "swapping-a.b", "prod", "old", "old_prod",
	} {
		t.Run(name, func(t *testing.T) {
			cityPath, binDir := resolvedTempDir(t), t.TempDir()
			artifactDir := filepath.Join(cityPath, ".dolt-backup")
			files := map[string]string{
				"prod/manifest": "in use", "other/piece": "no manifest here", "a.b/piece": "nor here", "a b/piece": "nor here",
				".renew/" + name + "/manifest": "made by hand",
			}
			writeFiles(t, artifactDir, files)
			writeBackupFakeGC(t, binDir)
			writeBackupFakeRsyncTool(t, binDir, 0)

			out := mustRunBackupOrder(t, binDir, cityPath, "FAKE_LOCAL_BACKUP="+artifactDir, "GC_BACKUP_OFFSITE_PATH="+t.TempDir(),
				"LC_ALL=en_US.UTF-8") // where bash 3.2 has more letters between a and z
			checkBackups(t, artifactDir, files, out)
			if named := "passed over " + artifactDir + "/.renew/" + name + ":"; !strings.Contains(out, named) {
				t.Errorf("the output lacks %q:\n%s", named, out)
			}
			if !strings.Contains(out, "offsite: ok") || strings.Contains(out, "the old backup is at") {
				t.Errorf("a folder that no renewal made stopped the offsite copy or was called an old backup:\n%s", out)
			}
		})
	}
}

// TestBackupOrderDoesNotRenewOnShakyGround covers what must stop a renewal
// before the server is asked for anything.
func TestBackupOrderDoesNotRenewOnShakyGround(t *testing.T) {
	for _, tc := range []struct{ name, tool, body, says string }{
		{"free space unreadable", "df", "echo 'df: no such mount' >&2\n", "the free space cannot be read"},
		{"no room on a share with a space in its name", "df", "printf 'Filesystem 1024-blocks Used Available Capacity Mounted\\n//nas/my share 9 99999999 1000 99%% /mnt/my share\\n'\n", "only 1000 KB are free"},
		{"leftovers that cannot be removed", "rm", "case \"$*\" in *fresh-prod*) exit 1 ;; esac\nexec /bin/rm \"$@\"\n", "unfinished renewal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cityPath, binDir := resolvedTempDir(t), t.TempDir()
			artifactDir := filepath.Join(cityPath, ".dolt-backup")
			gc := writeBackupFakeGC(t, binDir)
			writeExecutable(t, filepath.Join(binDir, "dolt"), "#!/bin/sh\nprintf 'dolt %s\\n' \"$*\" >> "+shellQuote(gc.logPath)+"\n")
			writeExecutable(t, filepath.Join(binDir, tc.tool), "#!/bin/sh\n"+tc.body)
			writeGrownBackup(t, cityPath, 1000, 4200)
			if err := os.MkdirAll(filepath.Join(artifactDir, ".renew", "fresh-prod"), 0o755); err != nil {
				t.Fatal(err)
			}
			out := mustRunBackupOrder(t, binDir, cityPath, "FAKE_LOCAL_BACKUP="+artifactDir, "GC_DOLT_PORT=23306", "GC_DOLT_BACKUP_RENEW_FLOOR_BYTES=1")
			if strings.Contains(gc.log(t), "sync-url") || !strings.Contains(out, tc.says) || !strings.Contains(out, "not renewed: prod") {
				t.Fatalf("want no fresh backup and a reason that says %q:\n%s\n%s", tc.says, out, gc.log(t))
			}
		})
	}
}

// TestBackupOrderPublishesPiecesBeforeManifests pins the order of an offsite
// publication: a renewal replaces every piece of a backup, so the manifest may
// follow only when all new pieces are there, and the old ones go last.
func TestBackupOrderPublishesPiecesBeforeManifests(t *testing.T) {
	cityPath, binDir := resolvedTempDir(t), t.TempDir()
	artifactDir, offsiteDir := filepath.Join(cityPath, ".dolt-backup"), t.TempDir()
	if err := os.MkdirAll(artifactDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeBackupFakeGC(t, binDir)
	rsyncLog := writeBackupFakeRsyncTool(t, binDir, 0)

	out := mustRunBackupOrder(t, binDir, cityPath, "FAKE_CONFIGURED_DBS=prod", "GC_BACKUP_OFFSITE_PATH="+offsiteDir)
	got, err := os.ReadFile(rsyncLog)
	if err != nil {
		t.Fatal(err)
	}
	paths := artifactDir + "/ " + offsiteDir + "/\n"
	want := "rsync -a --exclude=/.renew --exclude=manifest " + paths +
		"rsync -a --delete --delete-after --exclude=/.renew " + paths
	if string(got) != want {
		t.Fatalf("offsite publication ran\n%swant\n%s%s", got, want, out)
	}
}

func TestBackupOrderSyncsEveryScopeThroughGCBdAndPublishesOffsite(t *testing.T) {
	cityPath := resolvedTempDir(t)
	artifactDir := filepath.Join(cityPath, ".dolt-backup")
	offsiteDir := filepath.Join(t.TempDir(), "offsite")
	for _, dir := range []string{artifactDir, offsiteDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	binDir := t.TempDir()
	gc := writeBackupFakeGC(t, binDir)
	rsyncLog := writeBackupFakeRsyncTool(t, binDir, 0)
	// A dolt binary that fails loudly proves the order never dials Dolt itself.
	writeExecutable(t, filepath.Join(binDir, "dolt"), "#!/bin/sh\necho 'dolt must not be called' >&2\nexit 97\n")

	out := mustRunBackupOrder(t, binDir, cityPath,
		`FAKE_RIG_LIST_JSON={"rigs":[{"name":"hq","hq":true},{"name":"api","hq":false}]}`,
		"FAKE_SCOPE_DBS=city=prod rig:api=apidb",
		"FAKE_CONFIGURED_DBS=prod apidb",
		"GC_BACKUP_OFFSITE_PATH="+offsiteDir,
	)
	if !strings.Contains(out, "synced: 2/2") || !strings.Contains(out, "offsite: ok") {
		t.Fatalf("unexpected backup summary:\n%s", out)
	}
	log := gc.log(t)
	for _, want := range []string{
		"gc bd --city " + cityPath + " backup sync --json",
		"gc bd --city " + cityPath + " --rig api backup sync --json",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("gc log missing %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "--rig hq") {
		t.Fatalf("the HQ row is the city scope, not a rig:\n%s", log)
	}
	rsync, err := os.ReadFile(rsyncLog)
	if err != nil {
		t.Fatalf("read rsync log: %v", err)
	}
	if !strings.Contains(string(rsync), artifactDir+"/ "+offsiteDir+"/") {
		t.Fatalf("offsite rsync should publish the artifact dir:\n%s", rsync)
	}
}

func TestBackupOrderRegistersMissingDestinationUnderArtifactDir(t *testing.T) {
	cityPath := resolvedTempDir(t)
	binDir := t.TempDir()
	gc := writeBackupFakeGC(t, binDir)

	out := mustRunBackupOrder(t, binDir, cityPath,
		`FAKE_RIG_LIST_JSON={"rigs":[{"name":"archive","hq":false}]}`,
		"FAKE_SCOPE_DBS=city=prod rig:archive=archive",
		"FAKE_CONFIGURED_DBS=prod",
	)
	if !strings.Contains(out, "synced: 2/2") {
		t.Fatalf("unexpected backup summary:\n%s", out)
	}
	if !strings.Contains(out, "auto-configured missing backup destination") {
		t.Fatalf("auto-configuration must be logged loudly:\n%s", out)
	}
	log := gc.log(t)
	artifactURL := "file://" + filepath.Join(cityPath, ".dolt-backup", "archive")
	if !strings.Contains(log, "--rig archive backup init "+artifactURL+" --json") {
		t.Fatalf("gc log missing backup init for archive -> %s:\n%s", artifactURL, log)
	}
	if strings.Contains(log, "gc bd --city "+cityPath+" backup init") {
		t.Fatalf("the city scope already has a destination; init must not run for it:\n%s", log)
	}
	if _, err := os.Stat(filepath.Join(cityPath, ".dolt-backup", "archive")); err != nil {
		t.Fatalf("backup artifact dir for archive should be created: %v", err)
	}
}

func TestBackupOrderCountsFailedDestinationRegistration(t *testing.T) {
	cityPath := resolvedTempDir(t)
	binDir := t.TempDir()
	gc := writeBackupFakeGC(t, binDir)
	outcomeFile := filepath.Join(t.TempDir(), "outcome.json")

	out := mustRunBackupOrder(t, binDir, cityPath,
		`FAKE_RIG_LIST_JSON={"rigs":[{"name":"archive","hq":false}]}`,
		"FAKE_SCOPE_DBS=city=prod rig:archive=archive",
		"FAKE_CONFIGURED_DBS=prod",
		"FAKE_INIT_FAIL_DBS=archive",
		"GC_ORDER_OUTCOME_FILE="+outcomeFile,
	)
	if !strings.Contains(out, "synced: 1/2") {
		t.Fatalf("unexpected backup summary:\n%s", out)
	}
	if got := syncAttempts(t, binDir, "archive"); got != 0 {
		t.Fatalf("sync must not run for a scope whose destination could not be registered (ran %d times)", got)
	}
	log := gc.log(t)
	for _, want := range []string{"1/2 databases failed to sync", "archive(backup init failed)", "failed to add backup destination for archive"} {
		if !strings.Contains(log, want) {
			t.Fatalf("failure escalation missing %q:\n%s", want, log)
		}
	}
	outcome, ok := readBackupOutcome(t, outcomeFile)
	if !ok || outcome.Outcome != "partial" || len(outcome.Scopes) != 1 || outcome.Scopes[0].Scope != "rig:archive" {
		t.Fatalf("outcome = %+v (declared %v), want partial naming rig:archive", outcome, ok)
	}
}

func TestBackupOrderEscalatesFailedSyncWithDiagnostic(t *testing.T) {
	cityPath := resolvedTempDir(t)
	binDir := t.TempDir()
	gc := writeBackupFakeGC(t, binDir)

	out := mustRunBackupOrder(t, binDir, cityPath,
		"FAKE_CONFIGURED_DBS=prod",
		"FAKE_SYNC_FAIL_UNTIL=99",
		"GC_DOLT_BACKUP_SYNC_ATTEMPTS=2",
	)
	if !strings.Contains(out, "synced: 0/1") {
		t.Fatalf("unexpected backup summary:\n%s", out)
	}
	if got := syncAttempts(t, binDir, "prod"); got != 2 {
		t.Fatalf("backup sync attempted %d times, want GC_DOLT_BACKUP_SYNC_ATTEMPTS=2", got)
	}
	log := gc.log(t)
	for _, want := range []string{
		"mail send human -s Dolt backup: 1/1 databases failed to sync [MEDIUM]",
		"connection was closed",
		"read_timeout_millis",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("failure escalation missing %q:\n%s", want, log)
		}
	}
}

func TestBackupOrderEscalatesFirstSyncFailureWithCredentialsRedacted(t *testing.T) {
	cityPath := resolvedTempDir(t)
	binDir := t.TempDir()
	gc := writeBackupFakeGC(t, binDir)

	out := mustRunBackupOrder(t, binDir, cityPath,
		"FAKE_CONFIGURED_DBS=prod",
		"FAKE_SYNC_FAIL_UNTIL=99",
		"GC_DOLT_BACKUP_SYNC_ATTEMPTS=2",
		`FAKE_SYNC_FIRST_STDERR=sync failed Password=first-secret postgres://user:first-url-secret@example.test/repo {"token":"json-secret"} --password cli-secret Authorization: Bearer bearer-secret`,
		"FAKE_SYNC_STDERR=later failure TOKEN=second-secret",
	)
	if got := syncAttempts(t, binDir, "prod"); got != 2 {
		t.Fatalf("backup sync attempted %d times, want GC_DOLT_BACKUP_SYNC_ATTEMPTS=2", got)
	}
	log := gc.log(t)
	if !strings.Contains(log, "mail send human -s Dolt backup: 1/1 databases failed to sync [MEDIUM]") {
		t.Fatalf("sync failure did not escalate:\n%s", log)
	}
	for _, secret := range []string{"first-secret", "first-url-secret", "json-secret", "cli-secret", "bearer-secret", "second-secret"} {
		if strings.Contains(log, secret) || strings.Contains(out, secret) {
			t.Fatalf("sync stderr credential %q leaked into the order output or escalation:\nlog:\n%s\noutput:\n%s", secret, log, out)
		}
	}
	for _, want := range []string{
		"sync failed Password=[redacted]",
		"postgres://[redacted]@example.test/repo",
		`"token":"[redacted]"`,
		"--password [redacted]",
		"Authorization: [redacted]",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("escalation missing the first attempt's redacted diagnostic %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "later failure") {
		t.Fatalf("escalation must report the first failed attempt, not a later one:\n%s", log)
	}
}

func TestBackupOrderRaisesUnchangedSyncFailureAsOneIncident(t *testing.T) {
	cityPath := resolvedTempDir(t)
	binDir := t.TempDir()
	gc := writeBackupFakeGC(t, binDir)
	failing := []string{"FAKE_CONFIGURED_DBS=prod", "FAKE_SYNC_FAIL_UNTIL=99", "GC_DOLT_BACKUP_SYNC_ATTEMPTS=1"}
	const notified = "mail send human -s Dolt backup: 1/1 databases failed to sync [MEDIUM]"

	mustRunBackupOrder(t, binDir, cityPath, failing...)
	mustRunBackupOrder(t, binDir, cityPath, failing...)
	if got := strings.Count(gc.log(t), notified); got != 1 {
		t.Fatalf("an unchanged sync failure notified %d times over two runs, want 1:\n%s", got, gc.log(t))
	}
	states, err := filepath.Glob(filepath.Join(cityPath, ".gc", "incidents", "*.state"))
	if err != nil {
		t.Fatalf("glob incident state: %v", err)
	}
	if len(states) != 1 {
		t.Fatalf("incident state files = %v, want one incident for the sync failure", states)
	}

	mustRunBackupOrder(t, binDir, cityPath, append(failing, "FAKE_SYNC_STDERR=Error: backup sync failed: remote rejected the push")...)
	if got := strings.Count(gc.log(t), notified); got != 2 {
		t.Fatalf("a changed sync failure notified %d times in total, want a second notification:\n%s", got, gc.log(t))
	}
}

// TestBackupOrderAlertsWhenASyncFailureReturnsAfterRecovery pins the recovery
// half of the incident. A clean run resolves it, so the same failure coming
// back inside the reminder interval notifies again rather than being
// suppressed as unchanged.
func TestBackupOrderAlertsWhenASyncFailureReturnsAfterRecovery(t *testing.T) {
	cityPath := resolvedTempDir(t)
	binDir := t.TempDir()
	gc := writeBackupFakeGC(t, binDir)
	const notified = "mail send human -s Dolt backup: 1/1 databases failed to sync [MEDIUM]"
	// The fake counts sync attempts across runs, so FAKE_SYNC_FAIL_UNTIL=99
	// fails every later run and 0 lets the next one succeed.
	run := func(failUntil string) {
		t.Helper()
		mustRunBackupOrder(t, binDir, cityPath,
			"FAKE_CONFIGURED_DBS=prod", "GC_DOLT_BACKUP_SYNC_ATTEMPTS=1", "FAKE_SYNC_FAIL_UNTIL="+failUntil)
	}

	run("99")
	run("0")
	if got := strings.Count(gc.log(t), notified); got != 1 {
		t.Fatalf("fail then recover notified %d times, want 1:\n%s", got, gc.log(t))
	}
	run("99")
	if got := strings.Count(gc.log(t), notified); got != 2 {
		t.Fatalf("a failure that returned after a clean run notified %d times in total, want 2:\n%s", got, gc.log(t))
	}
}

// Argument parsers an escalate.sh override written to the 1.5.0 contract,
// before incident keys, can have. Each is the shell an override runs for an
// argument it does not take, which it sees as $1.
const (
	// The 1.5.0 escalate.sh's own parser, which overrides were copied from.
	escalateRefusalV150 = `echo "escalate: unknown argument $1" >&2; exit 2`
	// A GNU getopt parser names the option it does not know and exits 1.
	escalateRefusalGetopt = `echo "escalate: unrecognized option '$1'" >&2; exit 1`
	// A usage message that names no flag, under the usage-error status.
	escalateRefusalUsage = `echo "usage: escalate.sh --subject S [--message M]" >&2; exit 2`
	// A lenient parser skips what it does not take.
	escalateSkipsUnknown = `shift`
)

// What an override does once it has read its arguments.
const (
	escalateDelivers  = `printf 'SENT %s\n' "$subject" >> "$ESCALATE_OVERRIDE_LOG"`
	escalateSendFails = `echo "escalate: pager unreachable" >&2; exit 1`
)

// writeEscalateOverride writes an escalate.sh override and returns its path,
// its log, and the environment that points the order at it. The override
// takes the 1.5.0 contract's flags (--subject, --message, --severity), runs
// refusal for any other argument, then runs deliver. Its log holds a
// "CALL <flags>" line per call and a "SENT <subject>" line per delivered
// alert.
func writeEscalateOverride(t *testing.T, refusal, deliver string) (script, log string, env []string) {
	t.Helper()
	dir := t.TempDir()
	script = filepath.Join(dir, "escalate.sh")
	log = filepath.Join(dir, "escalate.log")
	writeExecutable(t, script, `#!/usr/bin/env bash
flags=""
for arg in "$@"; do
    case "$arg" in --*) flags="$flags $arg" ;; esac
done
printf 'CALL%s\n' "$flags" >> "$ESCALATE_OVERRIDE_LOG"
subject=""
while [ "$#" -gt 0 ]; do
    case "$1" in
        --subject) subject="$2"; shift 2 ;;
        --message|-m|--severity) shift 2 ;;
        *) `+refusal+` ;;
    esac
done
`+deliver+"\n")
	return script, log, []string{"GC_ESCALATE_SCRIPT=" + script, "ESCALATE_OVERRIDE_LOG=" + log}
}

func readEscalateLog(t *testing.T, log string) string {
	t.Helper()
	data, err := os.ReadFile(log)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatalf("read escalate override log: %v", err)
	}
	return string(data)
}

// failingSyncRun is the environment of a backup run whose one database fails
// its one sync attempt, followed by extra.
func failingSyncRun(extra ...string) []string {
	return append([]string{"FAKE_CONFIGURED_DBS=prod", "FAKE_SYNC_FAIL_UNTIL=99", "GC_DOLT_BACKUP_SYNC_ATTEMPTS=1"}, extra...)
}

// TestBackupOrderAlertsThroughAnEscalateOverrideThatPredatesIncidentKeys
// covers a city whose escalate.sh override was written before incident keys
// and refuses --incident-key as a usage error. The order sends the sync
// failure again in the 1.5.0 form, so it still arrives, undeduplicated, and
// the run says so in one line.
func TestBackupOrderAlertsThroughAnEscalateOverrideThatPredatesIncidentKeys(t *testing.T) {
	cases := []struct {
		name    string
		refusal string
	}{
		{"1.5.0 escalate.sh parser, exit 2", escalateRefusalV150},
		{"getopt parser naming the flag, exit 1", escalateRefusalGetopt},
		{"usage error naming no flag, exit 2", escalateRefusalUsage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cityPath := resolvedTempDir(t)
			binDir := t.TempDir()
			writeBackupFakeGC(t, binDir)
			script, log, env := writeEscalateOverride(t, tc.refusal, escalateDelivers)

			out := mustRunBackupOrder(t, binDir, cityPath, failingSyncRun(env...)...)

			want := "CALL --subject --message --incident-key --fingerprint\n" +
				"CALL --subject --message\n" +
				"SENT Dolt backup: 1/1 databases failed to sync [MEDIUM]\n"
			if got := readEscalateLog(t, log); got != want {
				t.Fatalf("override calls:\n%s\nwant the refused keyed call, then one call in the 1.5.0 form that delivers:\n%s", got, want)
			}
			if got := strings.Count(out, "predates incident keys"); got != 1 {
				t.Fatalf("%d warnings that the override predates incident keys, want 1:\n%s", got, out)
			}
			if !strings.Contains(out, script+" predates incident keys") {
				t.Fatalf("the warning must name the override:\n%s", out)
			}
		})
	}
}

// TestBackupOrderClearsNoIncidentOnAnEscalateOverrideThatPredatesIncidentKeys:
// such an override refuses a clean run's --resolve-incident too. It keeps no
// incidents, so there is nothing to clear or resend: the run sends nothing
// and reports the override in one line instead of its usage error.
func TestBackupOrderClearsNoIncidentOnAnEscalateOverrideThatPredatesIncidentKeys(t *testing.T) {
	cityPath := resolvedTempDir(t)
	binDir := t.TempDir()
	writeBackupFakeGC(t, binDir)
	_, log, env := writeEscalateOverride(t, escalateRefusalV150, escalateDelivers)

	out := mustRunBackupOrder(t, binDir, cityPath, append([]string{"FAKE_CONFIGURED_DBS=prod"}, env...)...)

	if !strings.Contains(out, "synced: 1/1") {
		t.Fatalf("want a clean run:\n%s", out)
	}
	if got, want := readEscalateLog(t, log), "CALL --resolve-incident\n"; got != want {
		t.Fatalf("override calls:\n%s\nwant only the clean run's resolve:\n%s", got, want)
	}
	if got := strings.Count(out, "predates incident keys"); got != 1 {
		t.Fatalf("%d warnings that the override predates incident keys, want 1:\n%s", got, out)
	}
	if strings.Contains(out, "unknown argument") {
		t.Fatalf("the override's usage error must be replaced by the warning:\n%s", out)
	}
}

// TestBackupOrderDoesNotResendWhenAnEscalateOverrideFailsToSend: an override
// that fails for a reason other than the incident flags is not sent the
// alert again, and its own error reaches the order log.
func TestBackupOrderDoesNotResendWhenAnEscalateOverrideFailsToSend(t *testing.T) {
	cityPath := resolvedTempDir(t)
	binDir := t.TempDir()
	writeBackupFakeGC(t, binDir)
	_, log, env := writeEscalateOverride(t, escalateSkipsUnknown, escalateSendFails)

	out := mustRunBackupOrder(t, binDir, cityPath, failingSyncRun(env...)...)

	if got, want := readEscalateLog(t, log), "CALL --subject --message --incident-key --fingerprint\n"; got != want {
		t.Fatalf("override calls:\n%s\nwant the one keyed call:\n%s", got, want)
	}
	if strings.Contains(out, "predates incident keys") {
		t.Fatalf("a failed send is not a refusal of the incident flags:\n%s", out)
	}
	if !strings.Contains(out, "escalate: pager unreachable") {
		t.Fatalf("the override's error must reach the order log:\n%s", out)
	}
}

// TestBackupOrderNeverResendsThroughTheCoreEscalateScript: the core
// escalate.sh takes the incident flags, so its failure, even under the
// usage-error status, is a failed send and the alert is not sent again
// without them.
func TestBackupOrderNeverResendsThroughTheCoreEscalateScript(t *testing.T) {
	cityPath := resolvedTempDir(t)
	binDir := t.TempDir()
	gc := writeBackupFakeGC(t, binDir)

	out := mustRunBackupOrder(t, binDir, cityPath, failingSyncRun("FAKE_MAIL_EXIT=2")...)

	if got := strings.Count(gc.log(t), "gc mail send "); got != 1 {
		t.Fatalf("%d mail sends, want the one failed keyed escalation:\n%s", got, gc.log(t))
	}
	if strings.Contains(out, "predates incident keys") {
		t.Fatalf("the core escalate.sh takes the incident flags:\n%s", out)
	}
}

// TestBackupOrderRedactsEveryCredentialShape pins the redactor against each
// credential shape a sync error can carry. Each shape runs in its own city so
// a match in one row cannot mask a miss in another, and both the escalation
// and the order log must keep the key and lose the value.
func TestBackupOrderRedactsEveryCredentialShape(t *testing.T) {
	cases := []struct {
		name     string
		stderr   string
		secret   string
		redacted string
	}{
		{"authorization with any scheme", "Authorization: Basic basic-cred-sentinel", "basic-cred-sentinel", "Authorization: [redacted]"},
		{"quoted multi-word value", `password: "two-word secret-sentinel-dq"`, "secret-sentinel-dq", "password: [redacted]"},
		{"spaces around the separator", "token = space-sentinel", "space-sentinel", "token = [redacted]"},
		{"prefixed JSON token key", `{"access_token":"json-prefix-sentinel"}`, "json-prefix-sentinel", `"access_token":"[redacted]"`},
		{"prefixed JSON secret key", `{"client_secret": "json-secret-sentinel"}`, "json-secret-sentinel", `"client_secret": "[redacted]"`},
		{"secret access key", "aws_secret_access_key=aws-sentinel", "aws-sentinel", "aws_secret_access_key=[redacted]"},
		{"prefixed flag", "--db-password cli-prefix-sentinel", "cli-prefix-sentinel", "--db-password [redacted]"},
		{"JSON authorization", `"Authorization": "Bearer json-auth-sentinel"`, "json-auth-sentinel", `"Authorization": "[redacted]"`},
		{"URL userinfo with @ in the password", "https://user:p@ss-sentinel@example.test/repo", "ss-sentinel", "https://[redacted]@example.test/repo"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cityPath := resolvedTempDir(t)
			binDir := t.TempDir()
			gc := writeBackupFakeGC(t, binDir)

			out := mustRunBackupOrder(t, binDir, cityPath,
				"FAKE_CONFIGURED_DBS=prod",
				"FAKE_SYNC_FAIL_UNTIL=99",
				"GC_DOLT_BACKUP_SYNC_ATTEMPTS=1",
				"FAKE_SYNC_STDERR=Error: backup sync failed: "+tc.stderr,
			)
			log := gc.log(t)
			if strings.Contains(log, tc.secret) || strings.Contains(out, tc.secret) {
				t.Fatalf("credential %q leaked:\nlog:\n%s\noutput:\n%s", tc.secret, log, out)
			}
			if !strings.Contains(log, tc.redacted) || !strings.Contains(out, tc.redacted) {
				t.Fatalf("want %q in both the escalation and the order log:\nlog:\n%s\noutput:\n%s", tc.redacted, log, out)
			}
		})
	}
}

// TestBackupOrderRedactsEveryFailureDiagnostic pins that redaction covers
// every diagnostic the escalation carries, not only sync stderr. A failed
// backup status, an unreachable scope, and a failed destination registration
// each reach the mail through the same filter.
func TestBackupOrderRedactsEveryFailureDiagnostic(t *testing.T) {
	cityPath := resolvedTempDir(t)
	binDir := t.TempDir()
	gc := writeBackupFakeGC(t, binDir)

	out := mustRunBackupOrder(t, binDir, cityPath,
		`FAKE_RIG_LIST_JSON={"rigs":[{"name":"api","hq":false},{"name":"archive","hq":false}]}`,
		"FAKE_SCOPE_DBS=city=prod rig:api=apidb rig:archive=archive",
		"FAKE_STATUS_FAIL_DBS=prod",
		"FAKE_UNREACHABLE_SCOPES=rig:api",
		"FAKE_INIT_FAIL_DBS=archive",
		"FAKE_FAILURE_DETAIL=token=diag-token-sentinel Authorization: Basic diag-basic-sentinel",
	)
	if !strings.Contains(out, "synced: 0/3") {
		t.Fatalf("unexpected backup summary:\n%s", out)
	}
	log := gc.log(t)
	for _, secret := range []string{"diag-token-sentinel", "diag-basic-sentinel"} {
		if strings.Contains(log, secret) || strings.Contains(out, secret) {
			t.Fatalf("diagnostic credential %q leaked:\nlog:\n%s\noutput:\n%s", secret, log, out)
		}
	}
	for _, want := range []string{
		"backup status failed for prod token=[redacted] Authorization: [redacted]",
		"rig:api unreachable token=[redacted] Authorization: [redacted]",
		"failed to add backup destination for archive token=[redacted] Authorization: [redacted]",
		"common credential shapes redacted",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("escalation missing %q:\n%s", want, log)
		}
	}
}

func TestBackupOrderRetriesMarginalSyncFailure(t *testing.T) {
	cityPath := resolvedTempDir(t)
	binDir := t.TempDir()
	gc := writeBackupFakeGC(t, binDir)

	out := mustRunBackupOrder(t, binDir, cityPath, "FAKE_CONFIGURED_DBS=prod", "FAKE_SYNC_FAIL_UNTIL=1")
	if !strings.Contains(out, "synced: 1/1") {
		t.Fatalf("a sync that succeeds on retry must count as synced:\n%s", out)
	}
	if got := syncAttempts(t, binDir, "prod"); got != 2 {
		t.Fatalf("backup sync attempted %d times, want 2 (one failure then one success)", got)
	}
	if strings.Contains(gc.log(t), "databases failed to sync") {
		t.Fatalf("a scope that succeeded on retry must not escalate:\n%s", gc.log(t))
	}
}

func TestBackupOrderReportsUnsupportedBackupAsSkippedWithoutEscalating(t *testing.T) {
	cityPath := resolvedTempDir(t)
	binDir := t.TempDir()
	gc := writeBackupFakeGC(t, binDir)
	outcomeFile := filepath.Join(t.TempDir(), "outcome.json")

	out := mustRunBackupOrder(t, binDir, cityPath,
		`FAKE_RIG_LIST_JSON={"rigs":[{"name":"api","hq":false}]}`,
		"FAKE_SCOPE_DBS=city=prod rig:api=apidb",
		"FAKE_CONFIGURED_DBS=apidb",
		"FAKE_UNSUPPORTED_SCOPES=city",
		"GC_ORDER_OUTCOME_FILE="+outcomeFile,
	)
	if !strings.Contains(out, "synced: 1/2") || !strings.Contains(out, "unsupported: 1") {
		t.Fatalf("unexpected backup summary:\n%s", out)
	}
	if strings.Contains(gc.log(t), "mail send") {
		t.Fatalf("a scope bd cannot back up yet must not escalate every run:\n%s", gc.log(t))
	}
	outcome, ok := readBackupOutcome(t, outcomeFile)
	if !ok || outcome.Outcome != "partial" || len(outcome.Scopes) != 1 ||
		outcome.Scopes[0].Scope != "city" || outcome.Scopes[0].Reason != "bd-backup-unsupported" {
		t.Fatalf("outcome = %+v (declared %v), want partial with city bd-backup-unsupported", outcome, ok)
	}
}

func TestBackupOrderUnreachableScopeIsFailedAndDeclared(t *testing.T) {
	cityPath := resolvedTempDir(t)
	binDir := t.TempDir()
	gc := writeBackupFakeGC(t, binDir)
	outcomeFile := filepath.Join(t.TempDir(), "outcome.json")

	out := mustRunBackupOrder(t, binDir, cityPath,
		`FAKE_RIG_LIST_JSON={"rigs":[{"name":"api","hq":false}]}`,
		"FAKE_SCOPE_DBS=city=prod rig:api=apidb",
		"FAKE_CONFIGURED_DBS=prod apidb",
		"FAKE_UNREACHABLE_SCOPES=rig:api",
		"GC_ORDER_OUTCOME_FILE="+outcomeFile,
	)
	if !strings.Contains(out, "synced: 1/2") {
		t.Fatalf("unexpected backup summary:\n%s", out)
	}
	if !strings.Contains(gc.log(t), "rig:api(unreachable)") {
		t.Fatalf("failure escalation should name the unreachable scope:\n%s", gc.log(t))
	}
	outcome, ok := readBackupOutcome(t, outcomeFile)
	if !ok || outcome.Outcome != "partial" || outcome.Scopes[0].Scope != "rig:api" {
		t.Fatalf("outcome = %+v (declared %v), want partial naming rig:api", outcome, ok)
	}
}

func TestBackupOrderHonorsDatabaseFilter(t *testing.T) {
	cityPath := resolvedTempDir(t)
	binDir := t.TempDir()
	_ = writeBackupFakeGC(t, binDir)

	out := mustRunBackupOrder(t, binDir, cityPath,
		`FAKE_RIG_LIST_JSON={"rigs":[{"name":"api","hq":false}]}`,
		"FAKE_SCOPE_DBS=city=prod rig:api=apidb",
		"FAKE_CONFIGURED_DBS=prod apidb",
		"GC_BACKUP_DATABASES=apidb",
	)
	if !strings.Contains(out, "synced: 1/1") {
		t.Fatalf("unexpected backup summary:\n%s", out)
	}
	if got := syncAttempts(t, binDir, "prod"); got != 0 {
		t.Fatalf("GC_BACKUP_DATABASES=apidb must not sync prod (synced %d times)", got)
	}
}

func TestBackupOrderEscalatesOffsiteFailureWithConfiguredBound(t *testing.T) {
	cityPath := resolvedTempDir(t)
	offsiteDir := filepath.Join(t.TempDir(), "offsite")
	if err := os.MkdirAll(filepath.Join(cityPath, ".dolt-backup"), 0o755); err != nil {
		t.Fatalf("mkdir artifact dir: %v", err)
	}
	binDir := t.TempDir()
	gc := writeBackupFakeGC(t, binDir)
	_ = writeBackupFakeRsyncTool(t, binDir, 1)
	timeoutLog := writeRecordingTimeout(t, binDir)

	out := mustRunBackupOrder(t, binDir, cityPath,
		"FAKE_CONFIGURED_DBS=prod",
		"GC_BACKUP_OFFSITE_PATH="+offsiteDir,
		"GC_BACKUP_OFFSITE_TIMEOUT=17",
	)
	if !strings.Contains(out, "synced: 1/1") || !strings.Contains(out, "offsite: failed") {
		t.Fatalf("offsite failure should stay non-fatal and visible in the summary:\n%s", out)
	}
	timeoutData, err := os.ReadFile(timeoutLog)
	if err != nil {
		t.Fatalf("read timeout log: %v", err)
	}
	if !strings.Contains(string(timeoutData), "--kill-after=2 17 rsync -a ") {
		t.Fatalf("offsite rsync did not use GC_BACKUP_OFFSITE_TIMEOUT=17:\n%s", timeoutData)
	}
	log := gc.log(t)
	for _, want := range []string{
		"mail send human -s Dolt backup: offsite publication failed [MEDIUM]",
		"Status: failed. Bound: 17s (raise with GC_BACKUP_OFFSITE_TIMEOUT).",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("offsite failure escalation missing %q:\n%s", want, log)
		}
	}
}

func TestBackupOrderRejectsUnusableOffsiteTimeout(t *testing.T) {
	// 0 is the dangerous one: GNU `timeout 0` drops the bound entirely while
	// the python3 fallback expires immediately. Both it and a non-numeric value
	// must fall back to the documented 300s default.
	for _, configured := range []string{"0", "not-a-number"} {
		t.Run(configured, func(t *testing.T) {
			cityPath := resolvedTempDir(t)
			offsiteDir := filepath.Join(t.TempDir(), "offsite")
			if err := os.MkdirAll(filepath.Join(cityPath, ".dolt-backup"), 0o755); err != nil {
				t.Fatalf("mkdir artifact dir: %v", err)
			}
			binDir := t.TempDir()
			_ = writeBackupFakeGC(t, binDir)
			_ = writeBackupFakeRsyncTool(t, binDir, 0)
			timeoutLog := writeRecordingTimeout(t, binDir)

			out := mustRunBackupOrder(t, binDir, cityPath,
				"FAKE_CONFIGURED_DBS=prod",
				"GC_BACKUP_OFFSITE_PATH="+offsiteDir,
				"GC_BACKUP_OFFSITE_TIMEOUT="+configured,
			)
			if !strings.Contains(out, "offsite: ok") {
				t.Fatalf("offsite rsync should still run with an unusable bound:\n%s", out)
			}
			timeoutData, err := os.ReadFile(timeoutLog)
			if err != nil {
				t.Fatalf("read timeout log: %v", err)
			}
			if !strings.Contains(string(timeoutData), "--kill-after=2 300 rsync -a --delete") {
				t.Fatalf("GC_BACKUP_OFFSITE_TIMEOUT=%q should fall back to 300s:\n%s", configured, timeoutData)
			}
		})
	}
}

func TestBackupOrderSkipsConcurrentRunBeforeBackupSync(t *testing.T) {
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("flock not installed; skipping")
	}
	cityPath := resolvedTempDir(t)
	binDir := t.TempDir()
	_ = writeBackupFakeGC(t, binDir)
	startedFile := filepath.Join(binDir, "sync-started")
	releaseFile := filepath.Join(binDir, "sync-release")

	firstDone := make(chan struct{})
	var firstOut string
	var firstErr error
	go func() {
		firstOut, firstErr = runBackupOrder(t, binDir, cityPath,
			"FAKE_CONFIGURED_DBS=prod",
			"FAKE_SYNC_STARTED="+startedFile,
			"FAKE_SYNC_RELEASE="+releaseFile,
		)
		close(firstDone)
	}()

	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(startedFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first backup run did not reach backup sync")
		}
		time.Sleep(25 * time.Millisecond)
	}

	secondOut, secondErr := runBackupOrder(t, binDir, cityPath,
		"FAKE_CONFIGURED_DBS=prod",
		"GC_DOLT_BACKUP_LOCK_WAIT_SECONDS=0",
	)
	if err := os.WriteFile(releaseFile, []byte("ok\n"), 0o644); err != nil {
		t.Fatalf("release first backup run: %v", err)
	}
	if secondErr != nil {
		t.Fatalf("second backup run failed: %v\n%s", secondErr, secondOut)
	}
	if !strings.Contains(secondOut, "already running") {
		t.Fatalf("second backup run should skip while the lock is held:\n%s", secondOut)
	}
	select {
	case <-firstDone:
	case <-time.After(10 * time.Second):
		t.Fatal("first backup run did not finish after release")
	}
	if firstErr != nil {
		t.Fatalf("first backup run failed: %v\n%s", firstErr, firstOut)
	}
	if got := syncAttempts(t, binDir, "prod"); got != 1 {
		t.Fatalf("backup sync count = %d, want 1 while the concurrent run skipped", got)
	}
}

func writeBackupFakeRsyncTool(t *testing.T, binDir string, exitCode int) string {
	t.Helper()
	logPath := filepath.Join(binDir, "rsync.log")
	writeExecutable(t, filepath.Join(binDir, "rsync"), fmt.Sprintf(`#!/bin/sh
printf 'rsync %%s\n' "$*" >> %s
exit %d
`, shellQuote(logPath), exitCode))
	return logPath
}

func writeRecordingTimeout(t *testing.T, binDir string) string {
	t.Helper()
	logPath := filepath.Join(binDir, "timeout.log")
	body := fmt.Sprintf(`#!/bin/sh
printf 'timeout %%s\n' "$*" >> %s
[ "$1" = "--kill-after=2" ] && shift
shift
exec "$@"
`, shellQuote(logPath))
	// runtime.sh prefers gtimeout; shadow both names regardless of host tools.
	for _, name := range []string{"gtimeout", "timeout"} {
		writeExecutable(t, filepath.Join(binDir, name), body)
	}
	return logPath
}

func TestBackupOrderSkipsNonBdStoresQuietly(t *testing.T) {
	cityPath := resolvedTempDir(t)
	binDir := t.TempDir()
	gc := writeBackupFakeGC(t, binDir)
	outcomeFile := filepath.Join(t.TempDir(), "outcome.json")

	out := mustRunBackupOrder(t, binDir, cityPath, "FAKE_NOT_BD_SCOPES=city", "GC_ORDER_OUTCOME_FILE="+outcomeFile)
	if !strings.Contains(out, "synced: 0/0") {
		t.Fatalf("unexpected backup summary:\n%s", out)
	}
	if strings.Contains(gc.log(t), "mail send") {
		t.Fatalf("a non-bd city must not escalate:\n%s", gc.log(t))
	}
	outcome, ok := readBackupOutcome(t, outcomeFile)
	if !ok || outcome.Outcome != "skipped" || outcome.Scopes[0].Reason != "not a bd bead store" {
		t.Fatalf("outcome = %+v (declared %v), want skipped with not a bd bead store", outcome, ok)
	}
}

// resolvedTempDir returns a t.TempDir with symlinks resolved: the order
// resolves the city path physically (pwd -P), and macOS temp dirs live under
// the /var -> /private/var symlink.
func resolvedTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(temp dir): %v", err)
	}
	return dir
}
