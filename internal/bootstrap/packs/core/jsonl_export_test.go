package core

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Use the real order with a local archive. Each fake sleep finishes exactly
// one claim, so even a single wait followed by an unchecked export fails.
func TestJSONLExportYieldsToClaims(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jsonl-export requires jq")
	}
	city := t.TempDir()
	markers := filepath.Join(city, ".gc", "runtime", "hook-claims")
	if err := os.MkdirAll(markers, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		name := filepath.Join(markers, fmt.Sprintf("%d.%d", os.Getpid(), i))
		if err := os.WriteFile(name, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bin, _ := fakeGCBin(t, `
case "$*" in
  "rig list --json") echo '{"rigs":[]}' ;;
  *" sql --csv "*) echo fake ;;
  *" export --all -o "*)
    for claim in "$CLAIMS"/*; do
      if [ -f "$claim" ]; then echo "export during claim" >&2; exit 1; fi
    done
    echo '{"id":"test-1","status":"open"}' > "$7" ;;
  *) exit 42 ;;
esac
`)
	const finish = `#!/bin/sh
for claim in "$CLAIMS"/*; do
  if [ -f "$claim" ]; then
    echo finished >> "$GC_CITY_PATH/finished"
    rm "$claim"
    exit 0
  fi
done
exit 1
`
	if err := os.WriteFile(filepath.Join(bin, "sleep"), []byte(finish), 0o755); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(city, "archive")
	out, err := runPackScript(t, "assets/scripts/jsonl-export.sh", bin, nil, []string{
		"GC_CITY_PATH=" + city, "GC_CITY_RUNTIME_DIR=" + filepath.Dir(markers),
		"GC_PACK_STATE_DIR=" + filepath.Join(city, "state"), "HOME=" + city,
		"GC_JSONL_ARCHIVE_REPO=" + archive, "CLAIMS=" + markers,
	})
	if err != nil {
		t.Fatalf("export: %v: %s", err, out)
	}
	finished, err := os.ReadFile(filepath.Join(city, "finished"))
	if err != nil || strings.Count(string(finished), "finished") != 3 {
		t.Fatalf("export did not wait for all three claims: %v: %s", err, out)
	}
	if _, err := os.Stat(filepath.Join(archive, "fake", "issues.jsonl")); err != nil {
		t.Fatal(err)
	}
}

// Claims that never stop coming must not use up the run: the commit and the
// push follow the last scope. The fake sleep keeps a claim running at every
// look and ends a run that still waits past its limit.
func TestJSONLExportStopsWaitingForClaims(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jsonl-export requires jq")
	}
	const claimWait = `#!/bin/sh
echo look >> "$GC_CITY_PATH/looks"
looks=$(($(wc -l < "$GC_CITY_PATH/looks")))
if [ "$looks" -ge 5 ]; then
  echo "test: still waiting for claims at look $looks, ending the run" >&2
  kill -TERM "$PPID"
  exit 0
fi
if [ "$NEXT_CLAIM" = yes ]; then
  rm -f "$CLAIMS"/*
  : > "$CLAIMS/$CLAIM_PID.$looks"
fi
exec /bin/sleep "$1"
`
	for name, nextClaim := range map[string]string{
		"one claim that never ends":               "no",
		"a new claim each time the last one ends": "yes",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			city := t.TempDir()
			markers := filepath.Join(city, ".gc", "runtime", "hook-claims")
			if err := os.MkdirAll(markers, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(markers, fmt.Sprintf("%d.0", os.Getpid())), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			bin, _ := fakeGCBin(t, `
db=city
case "$*" in *" --rig one "*) db=one ;; *" --rig two "*) db=two ;; esac
case "$*" in
  "rig list --json") echo '{"rigs":[{"name":"one"},{"name":"two"}]}' ;;
  *" sql --csv "*) echo "$db" ;;
  *" export --all -o "*)
    for out; do :; done
    echo '{"id":"test-1","status":"open"}' > "$out" ;;
  *) exit 42 ;;
esac
`)
			if err := os.WriteFile(filepath.Join(bin, "sleep"), []byte(claimWait), 0o755); err != nil {
				t.Fatal(err)
			}
			archive := filepath.Join(city, "archive")
			// Two seconds for the whole run. Three scopes with two seconds
			// each would reach the fifth look.
			out, err := runPackScript(t, "assets/scripts/jsonl-export.sh", bin, nil, []string{
				"GC_JSONL_CLAIM_WAIT_SECONDS=2", "GC_CITY_PATH=" + city,
				"GC_CITY_RUNTIME_DIR=" + filepath.Dir(markers),
				"GC_PACK_STATE_DIR=" + filepath.Join(city, "state"), "HOME=" + city,
				"GC_JSONL_ARCHIVE_REPO=" + archive, "CLAIMS=" + markers,
				fmt.Sprintf("CLAIM_PID=%d", os.Getpid()), "NEXT_CLAIM=" + nextClaim,
			})
			if err != nil {
				t.Fatalf("export: %v: %s", err, out)
			}
			committed, err := runPackScript(t, "-c", bin, nil, nil,
				`git -C "$0" ls-tree -r --name-only HEAD`, archive)
			if err != nil {
				t.Fatalf("read the committed snapshot: %v: %s", err, committed)
			}
			for scope, db := range map[string]string{"city": "city", "rig:one": "one", "rig:two": "two"} {
				if !strings.Contains(committed, db+"/issues.jsonl\n") {
					t.Errorf("scope %s is not in the committed snapshot:\n%s", scope, committed)
				}
				if want := "exporting " + scope + " while a worker claim is running\n"; strings.Count(out, want) != 1 {
					t.Errorf("want one line that ends %q, got:\n%s", want, out)
				}
			}
			if _, err := os.Stat(filepath.Join(city, "looks")); err != nil {
				t.Errorf("the run did not wait for the claim at all: %v\n%s", err, out)
			}
		})
	}
}
