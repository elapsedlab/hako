package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Restoring on the web page never deletes what was there. A backup is unpacked
// and verified next to the files in use, and only then do the two change
// places. The replaced files are kept until the admin deletes them, so that
// they can be put back the same way.
//
// All of this happens in restoreDir at the top of the data folder: moving
// files is only instant, and needs no extra space, on the same filesystem.
const (
	restoreDir   = ".hako-restore"
	restoreNew   = restoreDir + "/new"   // being unpacked; may be deleted at any time
	restoreTrash = restoreDir + "/trash" // being deleted
	restoreKept  = restoreDir + "/kept-" // and a time: files that were replaced
)

var (
	errRestored = errors.New("the files were restored from a backup in the meantime")
	errBusy     = errors.New("a backup or restore is already running")
	errKept     = errors.New("the replaced files must be put back or deleted first")
	errNoSpace  = errors.New("not enough space in the data folder")
	errMount    = errors.New("a folder at the top is a mount of its own and cannot be replaced")
	errHalf     = errors.New("a restore could not be undone completely; restart hako to try again")
)

// isRestoreDir reports whether p, a clean path from the top folder, is
// restoreDir or in it. Some disks ignore case.
func isRestoreDir(p string) bool {
	top, _, _ := strings.Cut(p, "/")
	return strings.EqualFold(top, restoreDir)
}

// current guards the files in use against being replaced during a change.
type current struct {
	sync.RWMutex
	generation int  // counts the replacements
	broken     bool // the files in use are not complete; a restart will move them
}

// restoreState is kept in restore.json, next to the accounts.
type restoreState struct {
	Backup string `json:"backup,omitempty"` // what the files in use were restored from, as long as others are kept
	Kept   *kept  `json:"kept,omitempty"`
	Swap   *swap  `json:"swap,omitempty"` // only while files are being replaced
}

// kept describes files that were replaced.
type kept struct {
	Dir      string    `json:"dir"`
	Backup   string    `json:"backup,omitempty"` // what they had been restored from
	Replaced time.Time `json:"replaced"`
	Accounts []account `json:"accounts"`
}

// swap says how far replacing has come, so that it can be taken back even
// after hako was killed.
type swap struct {
	In       string    `json:"in"`      // holds the files to be used
	Out      string    `json:"out"`     // takes the files in use
	Emptied  bool      `json:"emptied"` // all are in Out, those of In may follow
	Accounts []account `json:"accounts"`
}

// restoreJob is what runs, or what ran last.
type restoreJob struct {
	Action   string    `json:"action"` // restore, undo or discard
	Backup   string    `json:"backup,omitempty"`
	Finished time.Time `json:"finished"`
	Error    string    `json:"error"`
}

type restorer struct {
	root     *os.Root
	accounts *accounts
	file     string // restore.json
	current  current

	read, size atomic.Int64 // progress of unpacking, in bytes of the backup

	mu    sync.Mutex
	state restoreState
	job   *restoreJob
}

func newRestorer(root *os.Root, acc *accounts, stateDir string) *restorer {
	return &restorer{root: root, accounts: acc, file: filepath.Join(stateDir, "restore.json")}
}

func readRestoreState(file string) (st restoreState, err error) {
	b, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	} else if err != nil {
		return st, err
	}
	if err = json.Unmarshal(b, &st); err != nil {
		err = fmt.Errorf("%s: %w", file, err)
	}
	return st, err
}

// open continues after a restart. It takes back a replacement that was
// interrupted, which it reports. Only the server may call it.
func (r *restorer) open() (interrupted bool, err error) {
	if r.state, err = readRestoreState(r.file); err != nil {
		return false, err
	}
	if interrupted = r.state.Swap != nil; interrupted {
		if err := r.rollBack(); err != nil {
			return true, err
		}
	}
	if k := r.state.Kept; k != nil {
		if _, err := r.root.Stat(k.Dir); errors.Is(err, fs.ErrNotExist) {
			if err := r.save(restoreState{}); err != nil {
				return interrupted, err
			}
		}
	}
	r.tidy()
	return interrupted, nil
}

// tidy deletes what no longer has a use. Folders it does not know stay, unless
// they are empty.
func (r *restorer) tidy() {
	if r.state.Swap != nil {
		return // all of it is needed to undo that
	}
	for _, dir := range []string{restoreNew, restoreTrash} {
		if err := removeTree(r.root, dir); err != nil {
			log.Printf("deleting %s: %v", dir, err)
		}
	}
	items, _ := fs.ReadDir(r.root.FS(), restoreDir)
	for _, d := range items {
		if dir := restoreDir + "/" + d.Name(); r.state.Kept == nil || r.state.Kept.Dir != dir {
			r.root.Remove(dir)
		}
	}
	r.root.Remove(restoreDir)
}

// save makes st the state, on disk first.
func (r *restorer) save(st restoreState) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := r.file + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp, r.file); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(r.file)); err == nil {
		d.Sync() // not possible everywhere
		d.Close()
	}
	r.mu.Lock()
	r.state = st
	r.mu.Unlock()
	return nil
}

// usable returns an error if the files in use are not complete.
func (r *restorer) usable() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state.Swap != nil {
		return errHalf
	}
	return nil
}

// replace puts the files in the folder in, and the accounts, in place of those
// in use, which are kept. If anything fails, all is as before.
func (r *restorer) replace(in, backup string, list []account) error {
	r.current.Lock() // waits for running changes
	defer r.current.Unlock()

	now := time.Now().Round(0)
	before := r.state
	w := swap{In: in, Out: restoreKept + now.UTC().Format("20060102-150405.000000000"), Accounts: r.accounts.all()}
	step := func(w swap) error {
		st := before
		st.Swap = &w
		return r.save(st)
	}
	if err := r.root.Mkdir(w.Out, 0o700); err != nil {
		return err
	}
	if err := step(w); err != nil {
		r.root.Remove(w.Out)
		return err
	}
	err := r.moveAll(".", w.Out)
	if err == nil {
		w.Emptied = true
		err = step(w)
	}
	if err == nil {
		err = r.moveAll(in, ".")
	}
	if err == nil {
		err = r.setAccounts(list)
	}
	if err == nil {
		err = r.save(restoreState{Backup: backup,
			Kept: &kept{Dir: w.Out, Backup: before.Backup, Replaced: now, Accounts: w.Accounts}})
	}
	if err != nil {
		if errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.EBUSY) {
			err = errMount
		}
		if undo := r.rollBack(); undo != nil {
			r.current.broken = true
			log.Printf("undoing the restore: %v", undo)
			return fmt.Errorf("%w (%v)", errHalf, err)
		}
		return err
	}
	r.current.generation++
	r.root.Remove(in) // empty now
	return nil
}

// rollBack takes back what replace did up to any point. It may be interrupted
// and started again.
func (r *restorer) rollBack() error {
	st := r.state
	w := *st.Swap
	if w.Emptied {
		// The top folder was empty, so whatever is there came from In.
		if err := r.moveAll(".", w.In); err != nil {
			return err
		}
		w.Emptied = false
		st.Swap = &w
		if err := r.save(st); err != nil {
			return err
		}
	}
	if err := r.moveAll(w.Out, "."); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := r.setAccounts(w.Accounts); err != nil {
		return err
	}
	st.Swap = nil
	if err := r.save(st); err != nil {
		return err
	}
	r.root.Remove(w.Out)
	return nil
}

func (r *restorer) setAccounts(list []account) error {
	r.accounts.mu.Lock()
	defer r.accounts.mu.Unlock()
	return r.accounts.save(list)
}

// moveAll moves everything in one folder to another and makes sure that this
// is on disk. It leaves running uploads where they are, as they clean up after
// themselves, and never replaces anything.
func (r *restorer) moveAll(from, to string) error {
	items, err := fs.ReadDir(r.root.FS(), from)
	if err != nil {
		return err
	}
	for _, d := range items {
		if from == "." && isRestoreDir(d.Name()) || isUpload(d) {
			continue
		}
		if err := r.move(path.Join(from, d.Name()), path.Join(to, d.Name()), d.IsDir()); err != nil {
			return err
		}
	}
	for _, dir := range []string{to, from} {
		if f, err := r.root.Open(dir); err == nil {
			f.Sync() // not possible everywhere
			f.Close()
		}
	}
	return nil
}

func (r *restorer) move(from, to string, dir bool) error {
	if _, err := r.root.Lstat(to); err == nil {
		return fmt.Errorf("%q: %w", to, fs.ErrExist)
	}
	err := r.root.Rename(from, to)
	if !dir || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	// A folder can only be moved elsewhere if it is writable itself.
	info, serr := r.root.Lstat(from)
	if serr != nil || r.root.Chmod(from, info.Mode().Perm()|0o700) != nil {
		return err
	}
	at := to
	if err = r.root.Rename(from, to); err != nil {
		at = from
	}
	return errors.Join(err, r.root.Chmod(at, info.Mode().Perm()))
}

// removeTree also deletes folders that forbid writing.
func removeTree(root *os.Root, dir string) error {
	fs.WalkDir(root.FS(), dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			root.Chmod(p, 0o700)
		}
		return nil
	})
	return root.RemoveAll(dir)
}

type countingReader struct {
	io.Reader
	n *atomic.Int64
}

func (c countingReader) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// restore unpacks a backup while the files stay in use, and then replaces them.
func (r *restorer) restore(file, passphrase string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	r.read.Store(0)
	r.size.Store(info.Size())
	// It takes at least about as much space as the backup, usually more.
	if d, err := diskSpace(r.root.Name()); err == nil && d.Total > 0 && d.Free < uint64(info.Size()) {
		return errNoSpace
	}
	r.tidy()
	defer r.tidy()
	if err := r.root.MkdirAll(restoreNew, 0o700); err != nil {
		return err
	}
	dir, err := r.root.OpenRoot(restoreNew)
	if err != nil {
		return err
	}
	files, list, err := unpackBackup(countingReader{f, &r.read}, dir, passphrase)
	dir.Close()
	if errors.Is(err, syscall.ENOSPC) {
		return errNoSpace
	} else if err != nil {
		return err
	}
	if err := r.replace(restoreNew, filepath.Base(file), list); err != nil {
		return err
	}
	log.Printf("restored %d files and %d accounts from %s", files, len(list), filepath.Base(file))
	return nil
}

// undo exchanges the files in use and the kept ones.
func (r *restorer) undo() error {
	k := r.state.Kept
	if _, err := r.root.Stat(k.Dir); err != nil {
		return err
	}
	return r.replace(k.Dir, k.Backup, k.Accounts)
}

// discard deletes the kept files.
func (r *restorer) discard() error {
	dir := r.state.Kept.Dir
	r.tidy() // the name must be free
	if err := r.root.Rename(dir, restoreTrash); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := r.save(restoreState{}); err != nil {
		return errors.Join(err, r.root.Rename(restoreTrash, dir))
	}
	err := removeTree(r.root, restoreTrash)
	r.tidy()
	return err
}

// --- requests ---

func (s *server) backupRestore(w http.ResponseWriter, r *http.Request, a *access) {
	var in struct{ Name, Passphrase string }
	if !readJSON(w, r, &in) {
		return
	}
	c := s.schedule
	if c == nil {
		fail(w, fs.ErrNotExist)
		return
	}
	if in.Passphrase == "" {
		in.Passphrase = c.passphrase
	}
	s.startRestore(w, r, a, "restore", in.Name, func() error {
		return s.restorer.restore(filepath.Join(c.dir, in.Name), in.Passphrase)
	})
}

func (s *server) backupUndo(w http.ResponseWriter, r *http.Request, a *access) {
	s.startRestore(w, r, a, "undo", "", s.restorer.undo)
}

func (s *server) backupDiscard(w http.ResponseWriter, r *http.Request, a *access) {
	s.startRestore(w, r, a, "discard", "", s.restorer.discard)
}

// startRestore does the work in the background, as it can take long. The page
// follows it with backupStatus.
func (s *server) startRestore(w http.ResponseWriter, req *http.Request, a *access, action, backup string, do func() error) {
	r := s.restorer
	if a.store.readOnly {
		fail(w, errRO)
		return
	}
	if !s.backupMu.TryLock() {
		fail(w, errBusy)
		return
	}
	// With the lock held, nothing else changes the state or the backups.
	err := r.usable()
	if err == nil && (action == "restore") == (r.state.Kept != nil) {
		if err = fs.ErrNotExist; action == "restore" {
			err = errKept
		}
	}
	if err == nil && action == "restore" {
		files, lerr := s.schedule.files()
		if lerr != nil {
			err = lerr
		} else if !slices.ContainsFunc(files, func(d fs.DirEntry) bool { return d.Name() == backup }) {
			err = fs.ErrNotExist
		}
	}
	if err != nil {
		s.backupMu.Unlock()
		fail(w, err)
		return
	}
	job := &restoreJob{Action: action, Backup: backup}
	r.mu.Lock()
	r.job = job
	r.mu.Unlock()
	e := newEvent(req, a, "backup."+action, backup, nil)
	log.Printf("%s started backup.%s %s", a.Name, action, backup)
	go func() {
		defer s.backupMu.Unlock()
		err := do()
		if err != nil {
			e.Error = err.Error()
			log.Printf("backup.%s failed: %v", action, err)
		}
		s.audit.add(e)
		s.usageMu.Lock()
		clear(s.usages)
		s.usageMu.Unlock()
		r.mu.Lock()
		job.Finished, job.Error = time.Now(), e.Error
		r.mu.Unlock()
	}()
	w.WriteHeader(http.StatusAccepted)
}

type keptView struct {
	Backup   string    `json:"backup"` // "" = these were in use before restoring
	Replaced time.Time `json:"replaced"`
}

// status is the part of the backup status about restoring.
func (r *restorer) status() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]any{"backup": r.state.Backup}
	if k := r.state.Kept; k != nil {
		out["kept"] = keptView{k.Backup, k.Replaced}
	}
	if r.job != nil {
		out["job"] = *r.job
		if r.job.Action == "restore" && r.job.Finished.IsZero() {
			out["read"], out["size"] = r.read.Load(), r.size.Load()
		}
	}
	return out
}
