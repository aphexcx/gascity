package scripts_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The module-boundary check reads the imports of pkg/eventexport from go list.
// The lists here are longer than a pipe holds: a reader that ends at the first
// match then always leaves the writer behind, which must not read as "clean".
func TestCheckEventExportIsolationModuleBoundary(t *testing.T) {
	t.Parallel()
	const script = "scripts/check-eventexport-isolation.sh"
	body, err := os.ReadFile(filepath.Join(repoRoot(t), script))
	if err != nil {
		t.Fatal(err)
	}
	const internalImport = "github.com/gastownhall/gascity/internal/events\n"
	var others strings.Builder
	for i := range 8000 {
		fmt.Fprintf(&others, "example.com/package/that/makes/the/list/long/%d\n", i)
	}

	for _, tt := range []struct {
		name     string
		imports  string
		listExit int
		wantExit int
		want     []string
	}{
		{"an internal import is refused and named", internalImport + others.String(), 0, 1, []string{internalImport, "must import nothing from internal/"}},
		{"other imports pass", others.String(), 0, 0, []string{"check-eventexport-isolation: OK"}},
		{"a list that go cannot make is no pass", others.String(), 1, 1, []string{"go list"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tmp := t.TempDir()
			clone := filepath.Join(tmp, "clone")
			writeTestFile(t, filepath.Join(clone, script), string(body))
			writeTestFile(t, filepath.Join(clone, "pkg", "eventexport", "projection.go"),
				"package eventexport\n\nvar allowedTypes = map[string]bool{}\n\nfunc ActorHash() {}\n\nfunc CityHash() {}\n\nfunc safeRef() {}\n")
			imports := filepath.Join(tmp, "imports")
			writeTestFile(t, imports, tt.imports)
			binDir := t.TempDir()
			writeExecutable(t, filepath.Join(binDir, "go"), fmt.Sprintf("#!/usr/bin/env bash\ncat %s || exit\nexit %d\n", shellQuote(imports), tt.listExit))

			env := []string{"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + tmp, "TMPDIR=" + tmp}
			code, out := runBounded(t, clone, env, "", "bash", filepath.Join(clone, script))
			if code != tt.wantExit {
				t.Fatalf("exit %d, want %d\n%.2000s", code, tt.wantExit, out)
			}
			for _, want := range tt.want {
				if !strings.Contains(out, want) {
					t.Errorf("output lacks %q\n%.2000s", want, out)
				}
			}
		})
	}
}
