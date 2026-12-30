package dolt_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestDoltAlarmsAreOneIncidentEach pins that each alarm of the Dolt orders is
// raised under a key of its own: an unchanged alarm is mailed once, and where
// the order can tell that the condition is over, the next one is mailed at
// once.
func TestDoltAlarmsAreOneIncidentEach(t *testing.T) {
	const unreachableDolt = "#!/bin/sh\nexit 1\n"
	backup := func(env ...string) func(t *testing.T, binDir, city string) {
		return func(t *testing.T, binDir, city string) {
			// Without flock the order fails after it raised its alarm.
			_, _ = runBackupOrder(t, binDir, city, append([]string{"FAKE_CONFIGURED_DBS=prod", "GC_DOLT_BACKUP_SYNC_ATTEMPTS=1"}, env...)...)
		}
	}
	offsite := func(exitCode int) func(t *testing.T, binDir, city string) {
		return func(t *testing.T, binDir, city string) {
			if err := os.MkdirAll(filepath.Join(city, ".dolt-backup"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeBackupFakeRsyncTool(t, binDir, exitCode)
			backup("GC_BACKUP_OFFSITE_PATH="+filepath.Join(city, "offsite"))(t, binDir, city)
		}
	}
	noFlock := filepath.Join(t.TempDir(), "no-flock.sh")
	writeTestFile(t, noFlock, `command() { [ "$*" != "-v flock" ] && builtin command "$@"; }`+"\n")

	for _, tc := range []struct {
		key, subject  string
		raise, repair func(t *testing.T, binDir, city string)
	}{
		{
			key: "dolt-backup:required-sync", subject: "Dolt backup: 1/1 databases failed to sync [MEDIUM]",
			raise: backup("FAKE_SYNC_FAIL_UNTIL=99"), repair: backup(),
		},
		{
			key: "dolt-backup:offsite", subject: "Dolt backup: offsite publication failed [MEDIUM]",
			raise: offsite(1), repair: offsite(0),
		},
		{
			key: "dolt-backup:flock-missing", subject: "Dolt backup: flock missing for backup sync [HIGH]",
			raise: backup("BASH_ENV=" + noFlock),
		},
		{
			key: "dolt-health:unreachable", subject: "ESCALATION: Dolt server unreachable on port 3307 [CRITICAL]",
			raise: func(t *testing.T, binDir, city string) {
				writeExecutable(t, filepath.Join(binDir, "dolt"), unreachableDolt)
				runDogScript(t, "mol-dog-doctor.sh", binDir, city, city)
			},
			repair: func(t *testing.T, binDir, city string) {
				writeDogHealthyFakeDolt(t, binDir)
				runDogScript(t, "mol-dog-doctor.sh", binDir, city, city)
			},
		},
		{
			key: "dolt-health:advisory", subject: "Dolt health advisory [MEDIUM]",
			raise: func(t *testing.T, binDir, city string) {
				writeDogHealthyFakeDolt(t, binDir)
				runDogScript(t, "mol-dog-doctor.sh", binDir, city, city, "GC_DOCTOR_CONN_WARN_PCT=0")
			},
			repair: func(t *testing.T, binDir, city string) {
				writeDogHealthyFakeDolt(t, binDir)
				runDogScript(t, "mol-dog-doctor.sh", binDir, city, city)
			},
		},
		{
			key: "dolt-phantom-db:unservable", subject: "ESCALATION: Unservable Dolt databases detected [HIGH]",
			raise: func(t *testing.T, binDir, city string) {
				if err := os.MkdirAll(filepath.Join(city, "data", "phantom", ".dolt"), 0o755); err != nil {
					t.Fatal(err)
				}
				runDogScript(t, "mol-dog-phantom-db.sh", binDir, city, filepath.Join(city, "data"))
			},
			repair: func(t *testing.T, binDir, city string) {
				if err := os.RemoveAll(filepath.Join(city, "data", "phantom")); err != nil {
					t.Fatal(err)
				}
				runDogScript(t, "mol-dog-phantom-db.sh", binDir, city, filepath.Join(city, "data"))
			},
		},
	} {
		t.Run(tc.key, func(t *testing.T) {
			if strings.HasPrefix(tc.key, "dolt-backup:") && tc.repair != nil {
				if _, err := exec.LookPath("flock"); err != nil {
					t.Skip("flock not installed; skipping")
				}
			}
			city := resolvedTempDir(t)
			binDir := t.TempDir()
			gc := writeBackupFakeGC(t, binDir)
			mails := func() int {
				t.Helper()
				sent := 0
				for call := range strings.SplitSeq("\n"+gc.log(t), "\ngc ") {
					if !strings.HasPrefix(call, "mail send human -s "+tc.subject) {
						continue
					}
					if !strings.HasSuffix(strings.TrimSpace(call), " --dedup "+tc.key) {
						t.Fatalf("alarm not sent under %s:\n%s", tc.key, call)
					}
					sent++
				}
				return sent
			}

			tc.raise(t, binDir, city)
			tc.raise(t, binDir, city)
			if got := mails(); got != 1 {
				t.Fatalf("two unchanged alarms sent %d mails, want 1:\n%s", got, gc.log(t))
			}
			if tc.repair == nil {
				return
			}
			tc.repair(t, binDir, city)
			if got := mails(); got != 1 {
				t.Fatalf("a clean run sent a mail:\n%s", gc.log(t))
			}
			tc.raise(t, binDir, city)
			if got := mails(); got != 2 {
				t.Fatalf("the alarm after a recovery sent %d mails in all, want 2:\n%s", got, gc.log(t))
			}
		})
	}
}

// TestDoctorCountsAHeldBackOutageAlarmAsRaised pins the doctor's report when an
// earlier outage mail is still unread: escalate.sh mails nothing and exits 3,
// which is no failed escalation.
func TestDoctorCountsAHeldBackOutageAlarmAsRaised(t *testing.T) {
	city, binDir := t.TempDir(), t.TempDir()
	writeExecutable(t, filepath.Join(binDir, "gc"), `#!/bin/sh
case "$*" in
"mail send "*) echo 'Suppressed duplicate of hq-1 to human (dedup key "dolt-health:unreachable")' ;;
"mail archive "*) echo '{"count":1,"ids":["hq-1"]}' ;;
esac
`)
	writeExecutable(t, filepath.Join(binDir, "dolt"), "#!/bin/sh\nexit 1\n")
	out := runDogScript(t, "mol-dog-doctor.sh", binDir, city, city)
	if !strings.Contains(out, "server unreachable on port 3307 (escalated)") || strings.Contains(out, "escalation failed") {
		t.Fatalf("a held-back alarm was reported as a failed one:\n%s", out)
	}
}

// TestDoctorReplacesTheAdvisoryItSwept pins that the doctor never archives an
// advisory without mailing the next one. When it cannot record what it sent,
// each run sweeps the standing advisory, so each run has to send again.
func TestDoctorReplacesTheAdvisoryItSwept(t *testing.T) {
	city, binDir := t.TempDir(), t.TempDir()
	gcLogPath := writeDogFakeGC(t, binDir)
	writeDogHealthyFakeDolt(t, binDir)
	// A regular file in the path stands in for any state that cannot be written.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	writeTestFile(t, blocker, "")
	for range 2 {
		runDogScript(t, "mol-dog-doctor.sh", binDir, city, city,
			"GC_DOCTOR_CONN_WARN_PCT=0", "GC_DOCTOR_ADVISORY_STATE_FILE="+filepath.Join(blocker, "state"))
	}
	log := readDogGCLog(t, gcLogPath)
	sweeps := strings.Count(log, dogAdvisorySweepInvocation)
	sends := strings.Count(log, "gc mail send human -s Dolt health advisory [MEDIUM]")
	if sweeps != 2 || sends != 2 {
		t.Fatalf("two runs swept %d and sent %d advisories, want 2 and 2:\n%s", sweeps, sends, log)
	}
}

// TestCompactAlertNamesTheOrderThatCompacts pins the sender of the quarantine
// alert when an order runs the compaction: the alert goes out without --from, so
// gc names the order, or the caller when no order of the city has that name.
func TestCompactAlertNamesTheOrderThatCompacts(t *testing.T) {
	fixture := newCompactScriptFixture(t)
	env := []string{"GC_DOLT_COMPACT_ALLOW_FEDERATED=1", "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500", "BEADS_ACTOR=order:mol-dog-compactor"}
	if out, err := fixture.run(t, "remote_push_failure", env...); err != nil {
		t.Fatalf("first compact: %v\n%s", err, out)
	}
	pendingPush := filepath.Join(fixture.cityPath, ".gc", "runtime", "packs", "dolt", "compact-pending-push", "beads")
	replaceCompactMarkerCreatedAt(t, pendingPush, "1970-01-01T00:00:00Z")
	resetCompactGCLog(t, fixture)
	if out, err := fixture.run(t, "remote_success", env...); err == nil {
		t.Fatalf("stale pending push succeeded without a review:\n%s", out)
	}
	log := readCompactGCLog(t, fixture)
	if got := compactGCLogLinesWithPrefix(log, "gc mail send mayor -s "); len(got) != 1 {
		t.Fatalf("alerts that leave the sender to gc = %q, want 1:\n%s", got, log)
	}
}
