//go:build (linux && !android) || (darwin && !ios)

package dashboardproxy

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testEntryURL = "http://gc-abc.localhost:41234/__gc_dashboard/enter?token=SECRET&x=<y>"

func TestTheOpenPageLivesInANewOwnerOnlyFolderAndForwardsToTheAddress(t *testing.T) {
	parent := t.TempDir()
	page, err := WriteOpenPage(parent, testEntryURL)
	if err != nil {
		t.Fatalf("WriteOpenPage: %v", err)
	}
	t.Cleanup(func() { _ = page.Remove() })

	if strings.Contains(page.Path(), "SECRET") {
		t.Fatalf("the page's path %q carries the token", page.Path())
	}
	dir := filepath.Dir(page.Path())
	if filepath.Dir(dir) != parent {
		t.Fatalf("the page's folder %q is not a new folder inside %q", dir, parent)
	}
	dirInfo, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !dirInfo.IsDir() || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("the page's folder mode = %v, want a 0700 folder", dirInfo.Mode())
	}
	fileInfo, err := os.Lstat(page.Path())
	if err != nil {
		t.Fatal(err)
	}
	if !fileInfo.Mode().IsRegular() || fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("the page's mode = %v, want a 0600 file", fileInfo.Mode())
	}
	data, err := os.ReadFile(page.Path())
	if err != nil {
		t.Fatal(err)
	}
	html := string(data)
	if !strings.Contains(html, `content="0;url=http://gc-abc.localhost:41234/__gc_dashboard/enter?token=SECRET&amp;x=&lt;y&gt;"`) {
		t.Fatalf("the page = %q, want a meta refresh to the escaped entry address", html)
	}
	// In the script the URL is a JSON string, so &, < and > are written as
	// backslash-u escapes.
	bs := string(rune(0x5c))
	wantScript := `location.replace("http://gc-abc.localhost:41234/__gc_dashboard/enter?token=SECRET` +
		bs + `u0026x=` + bs + `u003cy` + bs + `u003e")`
	if !strings.Contains(html, wantScript) {
		t.Fatalf("the page = %q, want location.replace to the escaped entry address", html)
	}

	if err := page.Remove(); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the page's folder after Remove: %v, want it gone", err)
	}
	if err := page.Remove(); err != nil {
		t.Fatalf("a second Remove = %v, want nil", err)
	}
}

func TestEachOpenPageGetsAFolderOfItsOwn(t *testing.T) {
	parent := t.TempDir()
	a, err := WriteOpenPage(parent, testEntryURL)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Remove() //nolint:errcheck
	b, err := WriteOpenPage(parent, testEntryURL)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Remove() //nolint:errcheck
	if filepath.Dir(a.Path()) == filepath.Dir(b.Path()) {
		t.Fatalf("two pages share the folder %q", filepath.Dir(a.Path()))
	}
}

// useMadeFolder makes WriteOpenPage receive dir as the folder it made.
func useMadeFolder(t *testing.T, dir string) {
	t.Helper()
	old := mkdirTemp
	mkdirTemp = func(string, string) (string, error) { return dir, nil }
	t.Cleanup(func() { mkdirTemp = old })
}

func TestTheOpenPageRefusesAFolderItDidNotMake(t *testing.T) {
	parent := t.TempDir()
	target := filepath.Join(parent, "elsewhere")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	open := filepath.Join(parent, "open")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(parent, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	for name, dir := range map[string]string{"a symlink": link, "a folder others can open": open, "a file": file} {
		useMadeFolder(t, dir)
		if page, err := WriteOpenPage(parent, testEntryURL); err == nil {
			_ = page.Remove()
			t.Errorf("WriteOpenPage used %s, want a refusal", name)
		}
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("a page was written through the symlink: %v", entries)
	}
	entries, err = os.ReadDir(open)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("a page was written into the open folder: %v", entries)
	}
}
