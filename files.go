package main

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log"
	"os"
	"path"
	"strings"

	"crypto/rand"
)

var (
	errIsRoot  = errors.New("not allowed on the top folder")
	errBadMove = errors.New("cannot move a folder into itself")
	errNotDir  = errors.New("not a folder")
	errNotFile = errors.New("not a regular file")
	errRO      = errors.New("read-only account")
)

// tmpPrefix starts the name of a file that is still being uploaded.
const tmpPrefix = ".hako-"

// store is one account's view of the files. The web API and MCP both go
// through it, so its checks apply to every way in.
//
// root is limited to the account's folder: os.Root lets neither ".." nor
// symlinks reach anything outside it.
type store struct {
	root     *os.Root
	top      bool // root is the top folder, not one in it
	readOnly bool

	current    *current
	generation int // of the files when root was opened
}

// hides reports whether p is where replaced files are kept.
func (st *store) hides(p string) bool { return st.top && isRestoreDir(p) }

// path is clean for a path that is about to be used.
func (st *store) path(p string) (string, error) {
	if p = clean(p); st.hides(p) {
		return p, fs.ErrNotExist
	}
	return p, nil
}

// change does something to the files, unless they were replaced since the
// request began: it would end up in the files that were put aside.
func (st *store) change(do func() error) error {
	st.current.RLock()
	defer st.current.RUnlock()
	if st.current.broken {
		return errHalf
	}
	if st.current.generation != st.generation {
		return errRestored
	}
	return do()
}

// clean turns user input into a path relative to the root ("." = root).
func clean(p string) string {
	if p = path.Clean("/" + p)[1:]; p != "" {
		return p
	}
	return "."
}

type entry struct {
	Name  string `json:"name"`
	Dir   bool   `json:"dir"`
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"` // Unix milliseconds
}

func (st *store) list(p string) ([]entry, error) {
	p, err := st.path(p)
	if err != nil {
		return nil, err
	}
	info, err := st.root.Stat(p)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errNotDir
	}
	d, err := st.root.Open(p)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	items, err := d.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	entries := make([]entry, 0, len(items))
	for _, it := range items {
		if p == "." && st.hides(it.Name()) {
			continue
		}
		entries = append(entries, st.entry(path.Join(p, it.Name()), it.Name()))
	}
	return entries, nil
}

// entry describes what is at p. Stat follows symlinks but refuses those
// leaving the root; such entries are still listed so that they can be deleted.
func (st *store) entry(p, name string) entry {
	e := entry{Name: name}
	if fi, err := st.root.Stat(p); err == nil {
		e.Dir, e.MTime = fi.IsDir(), fi.ModTime().UnixMilli()
		if !e.Dir {
			e.Size = fi.Size()
		}
	}
	return e
}

type folder struct {
	Name   string `json:"name"`
	Parent bool   `json:"parent"` // has folders in it
}

// folders lists the folders in p, for a tree that is opened level by level.
func (st *store) folders(p string) ([]folder, error) {
	entries, err := st.list(p)
	if err != nil {
		return nil, err
	}
	folders := []folder{}
	for _, e := range entries {
		if e.Dir {
			folders = append(folders, folder{e.Name, st.hasFolder(path.Join(clean(p), e.Name))})
		}
	}
	return folders, nil
}

// hasFolder reports whether there is a folder in p. One that cannot be read
// has none to show.
func (st *store) hasFolder(p string) bool {
	d, err := st.root.Open(p)
	if err != nil {
		return false
	}
	defer d.Close()
	for {
		items, err := d.ReadDir(256)
		for _, it := range items {
			if it.IsDir() || it.Type()&fs.ModeSymlink != 0 && st.entry(path.Join(p, it.Name()), "").Dir {
				return true
			}
		}
		if err != nil {
			return false
		}
	}
}

// search finds what has query in its name, ignoring case, in the folder p and
// everything below it. The names it returns are paths relative to p. more
// reports that there were matches beyond limit.
func (st *store) search(ctx context.Context, p, query string, limit int) (found []entry, more bool, err error) {
	top, err := st.path(p)
	if err != nil {
		return nil, false, err
	}
	query = strings.ToLower(query)
	found = []entry{}
	err = fs.WalkDir(st.root.FS(), top, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if p == top {
				return err
			}
			return nil // unreadable or just deleted
		}
		if st.hides(p) {
			return skip(d)
		}
		if p == top || !strings.Contains(strings.ToLower(path.Base(p)), query) {
			return nil
		}
		if len(found) == limit {
			more = true
			return fs.SkipAll
		}
		name := p
		if top != "." {
			name = strings.TrimPrefix(p, top+"/")
		}
		found = append(found, st.entry(p, name))
		return nil
	})
	return found, more, err
}

func (st *store) open(p string) (*os.File, fs.FileInfo, error) {
	p, err := st.path(p)
	if err != nil {
		return nil, nil, err
	}
	info, err := st.root.Stat(p)
	if err != nil {
		return nil, nil, err
	}
	// Checked before opening: opening a FIFO would block.
	if !info.Mode().IsRegular() {
		return nil, nil, errNotFile
	}
	f, err := st.root.Open(p)
	return f, info, err
}

// write streams src to a temporary file next to the target and only then puts
// it in place, so an interrupted upload never leaves a partial file.
func (st *store) write(p string, src io.Reader, overwrite bool) error {
	if st.readOnly {
		return errRO
	}
	p, err := st.path(p)
	if err != nil {
		return err
	}
	if p == "." {
		return errIsRoot
	}
	tmp := path.Join(path.Dir(p), tmpPrefix+rand.Text())
	f, err := st.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	defer st.root.Remove(tmp) // no-op once renamed
	_, err = io.Copy(f, src)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return st.change(func() error { return st.place(tmp, p, overwrite) })
}

// place gives an uploaded file its final name.
func (st *store) place(tmp, p string, overwrite bool) error {
	if overwrite {
		if old, err := st.root.Stat(p); err == nil {
			if err := st.root.Chmod(tmp, old.Mode().Perm()); err != nil {
				log.Printf("keeping mode of %q: %v", p, err)
			}
		}
		return st.root.Rename(tmp, p)
	}
	// Link fails atomically if p exists, but some filesystems lack it.
	if err := st.root.Link(tmp, p); err == nil || errors.Is(err, fs.ErrExist) {
		return err
	}
	return st.renameNew(tmp, p)
}

// renameNew renames without replacing an existing target. The check and the
// rename are two steps, so a target created in between would be replaced.
func (st *store) renameNew(from, to string) error {
	if _, err := st.root.Lstat(to); err == nil {
		return fs.ErrExist
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return st.root.Rename(from, to)
}

func (st *store) mkdir(p string) error {
	if st.readOnly {
		return errRO
	}
	p, err := st.path(p)
	if err != nil {
		return err
	}
	return st.change(func() error { return st.root.Mkdir(p, 0o755) })
}

func (st *store) move(from, to string) error {
	if st.readOnly {
		return errRO
	}
	from, err := st.path(from)
	if err != nil {
		return err
	}
	if to, err = st.path(to); err != nil {
		return err
	}
	if from == "." || to == "." {
		return errIsRoot
	}
	if strings.HasPrefix(to, from+"/") {
		return errBadMove
	}
	return st.change(func() error { return st.renameNew(from, to) })
}

func (st *store) remove(p string) error {
	if st.readOnly {
		return errRO
	}
	p, err := st.path(p)
	if err != nil {
		return err
	}
	if p == "." {
		return errIsRoot
	}
	return st.change(func() error {
		if _, err := st.root.Lstat(p); err != nil {
			return err
		}
		return st.root.RemoveAll(p)
	})
}
