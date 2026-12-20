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
