package fsys

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// IsOSBacked reports whether fsys reads the operating system's files: [OSFS]
// itself, or an [Overlay] whose base is OS-backed. Loaders use it to decide
// whether host-only content (bundled packs in the user-global cache, the
// durability of a rig path) applies; a test fake answers false.
func IsOSBacked(fsys FS) bool {
	switch v := fsys.(type) {
	case OSFS, *OSFS:
		return true
	case *Overlay:
		return v != nil && IsOSBacked(v.base)
	default:
		return false
	}
}

// IsStaged reports whether fsys is a staged view: an [Overlay], whose reads
// show writes that are not on disk. A load through a staged view composes a
// state that may never exist, so a loader must adopt nothing process-wide from
// it (the config loader neither publishes a city's cache scope nor registers
// checkouts for execution from such a load).
func IsStaged(fsys FS) bool {
	_, ok := fsys.(*Overlay)
	return ok
}

// Overlay is a file system that reads through to a base and keeps every
// write in memory. A caller composes a would-be state of a directory (the
// files a command is about to write) and reads it back through the same
// interface the loaders use, without touching the base. It never writes,
// removes, renames or changes the mode of a base file: those calls fail for
// paths it does not hold, with a not-exist error when the base lacks the path
// too, as the OS would answer. [Overlay.Pending] reports the files it holds.
//
// Paths are held by their form with the base's symlinks resolved, so a writer
// that resolves a link before it writes and a reader that does not see the
// same file.
type Overlay struct {
	base FS

	resolveMu sync.Mutex
	resolved  map[string]string

	mu    sync.Mutex
	files map[string]overlayFile
	dirs  map[string]os.FileMode
}

type overlayFile struct {
	data    []byte
	mode    os.FileMode
	modTime time.Time
}

// PendingFile is one file an [Overlay] holds in memory, at its resolved path.
type PendingFile struct {
	Path string
	Data []byte
	Mode os.FileMode
}

// NewOverlay returns an empty overlay over base.
func NewOverlay(base FS) *Overlay {
	return &Overlay{
		base:     base,
		resolved: map[string]string{},
		files:    map[string]overlayFile{},
		dirs:     map[string]os.FileMode{},
	}
}

// Pending returns the files the overlay holds, sorted by path.
func (o *Overlay) Pending() []PendingFile {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]PendingFile, 0, len(o.files))
	for path, f := range o.files {
		out = append(out, PendingFile{Path: path, Data: append([]byte(nil), f.data...), Mode: f.mode})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// key returns path with the base's symlinks resolved. Components missing from
// the base are kept as written, so paths under directories the overlay
// created key as themselves.
func (o *Overlay) key(path string) string {
	path = filepath.Clean(path)
	o.resolveMu.Lock()
	defer o.resolveMu.Unlock()
	if k, ok := o.resolved[path]; ok {
		return k
	}
	k, err := ResolveSymlinks(o.base, path)
	if err != nil {
		k = path
	}
	o.resolved[path] = k
	return k
}

func overlayPathError(op, path string, err error) error {
	return &fs.PathError{Op: op, Path: path, Err: err}
}

// isDirLocked reports whether the resolved path k is a directory in the
// overlay or the base.
func (o *Overlay) isDirLocked(k string) bool {
	if _, ok := o.dirs[k]; ok {
		return true
	}
	if _, ok := o.files[k]; ok {
		return false
	}
	info, err := o.base.Stat(k)
	return err == nil && info.IsDir()
}

// MkdirAll records path and its missing parents as directories in memory.
func (o *Overlay) MkdirAll(path string, perm os.FileMode) error {
	k := o.key(path)
	o.mu.Lock()
	defer o.mu.Unlock()
	for p := k; ; p = filepath.Dir(p) {
		if _, ok := o.files[p]; ok {
			return overlayPathError("mkdir", p, errors.New("not a directory"))
		}
		if info, err := o.base.Stat(p); err == nil {
			if !info.IsDir() {
				return overlayPathError("mkdir", p, errors.New("not a directory"))
			}
			break
		}
		if _, ok := o.dirs[p]; !ok {
			o.dirs[p] = perm.Perm()
		}
		if filepath.Dir(p) == p {
			break
		}
	}
	return nil
}

// WriteFile stores data for name in memory. The parent must exist in the
// overlay or the base, and an existing file's mode is kept.
func (o *Overlay) WriteFile(name string, data []byte, perm os.FileMode) error {
	k := o.key(name)
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.isDirLocked(filepath.Dir(k)) {
		return overlayPathError("open", name, os.ErrNotExist)
	}
	if o.isDirLocked(k) {
		return overlayPathError("open", name, errors.New("is a directory"))
	}
	mode := perm.Perm()
	if existing, ok := o.files[k]; ok {
		mode = existing.mode
	} else if info, err := o.base.Stat(k); err == nil {
		mode = info.Mode().Perm()
	}
	o.files[k] = overlayFile{data: append([]byte(nil), data...), mode: mode, modTime: time.Now()}
	return nil
}

// ReadFile returns the overlay's bytes for name, or the base's.
func (o *Overlay) ReadFile(name string) ([]byte, error) {
	k := o.key(name)
	o.mu.Lock()
	f, ok := o.files[k]
	o.mu.Unlock()
	if ok {
		return append([]byte(nil), f.data...), nil
	}
	return o.base.ReadFile(name)
}

// Stat describes name as the overlay holds it, falling back to the base.
func (o *Overlay) Stat(name string) (os.FileInfo, error) {
	if info, ok := o.held(o.key(name)); ok {
		return info, nil
	}
	return o.base.Stat(name)
}

// Lstat is Stat without following a final symlink: a base link the overlay
// writes through still reads as the link, as it does on disk.
func (o *Overlay) Lstat(name string) (os.FileInfo, error) {
	clean := filepath.Clean(name)
	if info, ok := o.held(clean); ok {
		return info, nil
	}
	if parent := o.key(filepath.Dir(clean)); parent != filepath.Dir(clean) {
		if info, ok := o.held(filepath.Join(parent, filepath.Base(clean))); ok {
			return info, nil
		}
	}
	return o.base.Lstat(name)
}

func (o *Overlay) held(k string) (os.FileInfo, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if f, ok := o.files[k]; ok {
		return overlayInfo{name: filepath.Base(k), size: int64(len(f.data)), mode: f.mode, modTime: f.modTime}, true
	}
	if mode, ok := o.dirs[k]; ok {
		return overlayInfo{name: filepath.Base(k), mode: mode, dir: true}, true
	}
	return nil, false
}

// Readlink reads a link from the base; files the overlay holds are not links.
func (o *Overlay) Readlink(name string) (string, error) {
	rl, ok := o.base.(readlinkFS)
	if !ok {
		return "", overlayPathError("readlink", name, errors.New("base does not support Readlink"))
	}
	return rl.Readlink(name)
}

// ReadDir merges the base's entries with the overlay's, sorted by name.
func (o *Overlay) ReadDir(name string) ([]os.DirEntry, error) {
	k := o.key(name)
	byName := map[string]os.DirEntry{}
	baseEntries, baseErr := o.base.ReadDir(name)
	for _, e := range baseEntries {
		byName[e.Name()] = e
	}
	o.mu.Lock()
	_, heldDir := o.dirs[k]
	for path, f := range o.files {
		if filepath.Dir(path) == k {
			info := overlayInfo{name: filepath.Base(path), size: int64(len(f.data)), mode: f.mode, modTime: f.modTime}
			byName[info.name] = fs.FileInfoToDirEntry(info)
		}
	}
	for path, mode := range o.dirs {
		if filepath.Dir(path) == k && path != k {
			info := overlayInfo{name: filepath.Base(path), mode: mode, dir: true}
			byName[info.name] = fs.FileInfoToDirEntry(info)
		}
	}
	o.mu.Unlock()
	if baseErr != nil && !heldDir && len(byName) == 0 {
		return nil, baseErr
	}
	out := make([]os.DirEntry, 0, len(byName))
	for _, e := range byName {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out, nil
}

// Rename moves a file the overlay holds. Renaming a base file fails.
func (o *Overlay) Rename(oldpath, newpath string) error {
	oldKey, newKey := o.key(oldpath), o.key(newpath)
	o.mu.Lock()
	defer o.mu.Unlock()
	f, ok := o.files[oldKey]
	if !ok {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: o.notHeldLocked(oldKey)}
	}
	if !o.isDirLocked(filepath.Dir(newKey)) {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: os.ErrNotExist}
	}
	if o.isDirLocked(newKey) {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: errors.New("is a directory")}
	}
	delete(o.files, oldKey)
	o.files[newKey] = f
	return nil
}

// Remove drops a file or empty directory the overlay holds. Removing a base
// file fails.
func (o *Overlay) Remove(name string) error {
	k := o.key(name)
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, ok := o.files[k]; ok {
		delete(o.files, k)
		return nil
	}
	if _, ok := o.dirs[k]; ok {
		if o.holdsUnderLocked(k) {
			return overlayPathError("remove", name, errors.New("directory not empty"))
		}
		delete(o.dirs, k)
		return nil
	}
	return overlayPathError("remove", name, o.notHeldLocked(k))
}

// holdsUnderLocked reports whether the overlay holds a file or a directory
// below the directory k.
func (o *Overlay) holdsUnderLocked(k string) bool {
	prefix := k + string(filepath.Separator)
	for path := range o.files {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	for path := range o.dirs {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// Causes of a refused change to a path the overlay holds no file at.
var (
	errBaseUnchanged = errors.New("the overlay never changes a file of its base")
	errHeldDirectory = errors.New("the overlay changes no directory it holds but by Remove")
)

// notHeldLocked is the cause of a refused change to the resolved path k,
// where the overlay holds no file: errHeldDirectory for a directory it made,
// not-exist when the base lacks k too, as the OS would answer, and
// errBaseUnchanged when the base has it.
func (o *Overlay) notHeldLocked(k string) error {
	if _, ok := o.dirs[k]; ok {
		return errHeldDirectory
	}
	if _, err := o.base.Lstat(k); os.IsNotExist(err) {
		return os.ErrNotExist
	}
	return errBaseUnchanged
}

// Chmod changes the mode of a file the overlay holds.
func (o *Overlay) Chmod(name string, mode os.FileMode) error {
	k := o.key(name)
	o.mu.Lock()
	defer o.mu.Unlock()
	f, ok := o.files[k]
	if !ok {
		return overlayPathError("chmod", name, o.notHeldLocked(k))
	}
	f.mode = mode.Perm()
	o.files[k] = f
	return nil
}

type overlayInfo struct {
	name    string
	size    int64
	mode    os.FileMode
	modTime time.Time
	dir     bool
}

func (i overlayInfo) Name() string { return i.name }
func (i overlayInfo) Size() int64  { return i.size }
func (i overlayInfo) Mode() os.FileMode {
	if i.dir {
		return i.mode | os.ModeDir
	}
	return i.mode
}
func (i overlayInfo) ModTime() time.Time { return i.modTime }
func (i overlayInfo) IsDir() bool        { return i.dir }
func (i overlayInfo) Sys() any           { return nil }
