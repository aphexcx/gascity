package dashboardproxy

import (
	"encoding/json"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"sync"
)

// mkdirTemp is os.MkdirTemp; tests replace it.
var mkdirTemp = os.MkdirTemp

// OpenPage is a small page that sends the browser on to the entry address.
// The browser is opened on the page's path rather than on the address, so the
// token is never in a process's arguments. The page lives in a folder made new
// for this run that only this account can open.
type OpenPage struct {
	path string
	once sync.Once
	err  error
}

// WriteOpenPage makes a new folder inside parent and writes the page for
// entryURL into it. It refuses to write into anything but the folder it just
// made: a folder of this account's that no other account can open.
func WriteOpenPage(parent, entryURL string) (*OpenPage, error) {
	dir, err := mkdirTemp(parent, "gc-dashboard-")
	if err != nil {
		return nil, fmt.Errorf("making the folder for the page that opens the dashboard: %w", err)
	}
	if err := checkOwnFolder(dir); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "open.html")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("writing the page that opens the dashboard: %w", err)
	}
	page := &OpenPage{path: path}
	if _, err := f.WriteString(openPageHTML(entryURL)); err != nil {
		_ = f.Close()
		_ = page.Remove()
		return nil, fmt.Errorf("writing the page that opens the dashboard: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = page.Remove()
		return nil, fmt.Errorf("writing the page that opens the dashboard: %w", err)
	}
	return page, nil
}

// Path is the page's path, the argument the browser is opened with.
func (p *OpenPage) Path() string { return p.path }

// Remove deletes the page and its folder. It is safe to call more than once.
func (p *OpenPage) Remove() error {
	p.once.Do(func() {
		if err := os.Remove(p.path); err != nil && !os.IsNotExist(err) {
			p.err = err
			return
		}
		if err := os.Remove(filepath.Dir(p.path)); err != nil && !os.IsNotExist(err) {
			p.err = err
		}
	})
	return p.err
}

// checkOwnFolder refuses anything at dir but a real folder that belongs to
// this account and that no other account can open.
func checkOwnFolder(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("checking the folder for the page that opens the dashboard: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("the folder for the page that opens the dashboard, %s, is not a folder this run made", dir)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("the folder for the page that opens the dashboard, %s, can be opened by other accounts (mode %v)", dir, info.Mode().Perm())
	}
	if !ownedByThisAccount(info) {
		return fmt.Errorf("the folder for the page that opens the dashboard, %s, belongs to another account", dir)
	}
	return nil
}

func openPageHTML(entryURL string) string {
	js, _ := json.Marshal(entryURL) // a string always marshals
	return `<!doctype html><html><head><meta charset="utf-8">` +
		`<meta name="referrer" content="no-referrer">` +
		`<meta http-equiv="refresh" content="0;url=` + html.EscapeString(entryURL) + `">` +
		`<title>gc dashboard</title></head><body>` +
		`<script>location.replace(` + string(js) + `)</script>` +
		`<p>Opening the gc dashboard.</p></body></html>`
}
