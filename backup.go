package main

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"strings"
	"time"

	"filippo.io/age"
)

// A backup is a .tar.gz encrypted with age and a passphrase. It can be opened
// without hako: age -d backup.tar.gz.age | tar xz
//
//	config/accounts.json   accounts, with hashed credentials
//	data/...               every file and folder

const (
	minPassphrase = 12
	backupData    = "data/"
	backupConfig  = "config/accounts.json"
)

var errBadPassphrase = errors.New("passphrase too short")

// scryptWorkFactor is age's own default. Tests lower it.
var scryptWorkFactor = 18

func writeBackup(w io.Writer, root *os.Root, list []account, passphrase string) error {
	recipient, err := age.NewScryptRecipient(passphrase)
	if err != nil {
		return err
	}
	recipient.SetWorkFactor(scryptWorkFactor)
	enc, err := age.Encrypt(w, recipient)
	if err != nil {
		return err
	}
	debug.FreeOSMemory() // the 256 MB used to derive the key
	gz, err := gzip.NewWriterLevel(enc, gzip.BestSpeed)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(gz)

	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{
		Name: backupConfig, Mode: 0o600, Size: int64(len(b)), ModTime: time.Now(),
	}); err != nil {
		return err
	}
	if _, err := tw.Write(b); err != nil {
		return err
	}
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && isRestoreDir(p) {
			return skip(d) // files that were replaced
		}
		if err == nil && p != "." && !isUpload(d) {
			err = addToBackup(tw, root, p)
		}
		if err != nil && p != "." && errors.Is(err, fs.ErrNotExist) {
			return nil // deleted while the backup runs
		}
		return err // anything else would leave the backup incomplete
	})
	if err != nil {
		return err
	}
	// The last bytes written authenticate the whole file: a backup that was
	// cut short does not decrypt.
	return errors.Join(tw.Close(), gz.Close(), enc.Close())
}

// skip leaves out what d is, with all that is in it, while walking.
func skip(d fs.DirEntry) error {
	if d.IsDir() {
		return fs.SkipDir
	}
	return nil
}

// isUpload reports whether d is the temporary file of a running upload.
func isUpload(d fs.DirEntry) bool {
	return d.Type().IsRegular() && strings.HasPrefix(d.Name(), tmpPrefix) && len(d.Name()) == len(tmpPrefix)+26
}

func addToBackup(tw *tar.Writer, root *os.Root, p string) error {
	info, err := root.Lstat(p)
	if err != nil {
		return err
	}
	var link string
	var f *os.File
	switch mode := info.Mode(); {
	case mode.IsDir():
	case mode.IsRegular():
		if f, err = root.Open(p); err != nil {
			return err
		}
		defer f.Close()
		if info, err = f.Stat(); err != nil {
			return err
		}
	case mode&fs.ModeSymlink != 0:
		if link, err = root.Readlink(p); err != nil {
			return err
		}
	default:
		log.Printf("backup: skipping special file %q", p)
		return nil
	}
	h, err := tar.FileInfoHeader(info, link)
	if err != nil {
		return err
	}
	h.Name = backupData + p
	if info.IsDir() {
		h.Name += "/"
	}
	h.Format = tar.FormatPAX // keeps any name, and times below a second
	h.AccessTime, h.ChangeTime = time.Time{}, time.Time{}
	if err := tw.WriteHeader(h); err != nil {
		return err
	}
	if f != nil {
		if _, err := io.CopyN(tw, f, info.Size()); err == io.EOF {
			return fmt.Errorf("%q shrank while it was read", p)
		} else if err != nil {
			return err
		}
	}
	return nil
}

// restoreBackup unpacks into an empty folder. Accounts are written last, so
// that a failed restore is never mistaken for a complete one.
func restoreBackup(r io.Reader, root *os.Root, acc *accounts, passphrase string) (files int, err error) {
	if items, err := fs.ReadDir(root.FS(), "."); err != nil {
		return 0, err
	} else if len(items) > 0 || len(acc.all()) > 0 {
		return 0, errors.New("restoring needs an empty data folder and no accounts; choose a new HAKO_DATA and HAKO_CONFIG")
	}
	files, list, err := unpackBackup(r, root, passphrase)
	if err != nil {
		return files, err
	}
	acc.mu.Lock()
	defer acc.mu.Unlock()
	return files, acc.save(list)
}

// unpackBackup unpacks the files into an empty folder and returns the
// accounts. Without an error, the backup was complete and unchanged.
func unpackBackup(r io.Reader, root *os.Root, passphrase string) (files int, list []account, err error) {
	id, err := age.NewScryptIdentity(passphrase)
	if err != nil {
		return 0, nil, err
	}
	dec, err := age.Decrypt(r, id)
	if noMatch := new(age.NoIdentityMatchError); errors.As(err, &noMatch) {
		return 0, nil, errors.New("wrong passphrase")
	} else if err != nil {
		return 0, nil, err
	}
	debug.FreeOSMemory() // as in writeBackup
	gz, err := gzip.NewReader(dec)
	if err != nil {
		return 0, nil, err
	}
	var dirs []*tar.Header
	found := false
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		} else if err != nil {
			return files, nil, err
		}
		if h.Name == backupConfig {
			if err := json.NewDecoder(tr).Decode(&list); err != nil {
				return files, nil, err
			}
			found = true
			continue
		}
		name, ok := strings.CutPrefix(h.Name, backupData)
		name = strings.TrimSuffix(name, "/")
		if !ok || !filepath.IsLocal(name) {
			return files, nil, fmt.Errorf("unexpected entry %q", h.Name)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			// The real mode comes last: it may forbid writing.
			if err := root.MkdirAll(name, 0o700); err != nil {
				return files, nil, err
			}
			h.Name = name
			dirs = append(dirs, h)
		case tar.TypeSymlink:
			if err := root.Symlink(h.Linkname, name); err != nil {
				return files, nil, err
			}
		case tar.TypeReg:
			if err := restoreFile(root, name, h, tr); err != nil {
				return files, nil, err
			}
			files++
		default:
			return files, nil, fmt.Errorf("unexpected type of entry %q", h.Name)
		}
	}
	// Read to the very end, which verifies the checksums.
	if _, err := io.Copy(io.Discard, gz); err != nil {
		return files, nil, err
	}
	if n, err := io.Copy(io.Discard, dec); err != nil || n > 0 {
		return files, nil, errors.Join(errors.New("damaged end of backup"), err)
	}
	if !found {
		return files, nil, errors.New("not a hako backup")
	}
	for i := len(dirs) - 1; i >= 0; i-- { // children before parents
		h := dirs[i]
		if err := errors.Join(root.Chtimes(h.Name, h.ModTime, h.ModTime),
			root.Chmod(h.Name, h.FileInfo().Mode().Perm())); err != nil {
			return files, nil, err
		}
	}
	return files, list, nil
}

func restoreFile(root *os.Root, name string, h *tar.Header, src io.Reader) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, src)
	return errors.Join(err, f.Close(), root.Chtimes(name, h.ModTime, h.ModTime),
		root.Chmod(name, h.FileInfo().Mode().Perm()))
}

func (s *server) backup(w http.ResponseWriter, r *http.Request, a *access) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	passphrase := r.PostFormValue("passphrase")
	if len(passphrase) < minPassphrase {
		fail(w, errBadPassphrase)
		return
	}
	// One at a time: deriving the key takes 256 MB of memory.
	if !s.backupMu.TryLock() {
		http.Error(w, "a backup is already running", http.StatusTooManyRequests)
		return
	}
	defer s.backupMu.Unlock()
	if err := s.restorer.usable(); err != nil {
		fail(w, err)
		return
	}
	log.Printf("%s started a backup", a.Name)
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", `attachment; filename="`+time.Now().Format("hako-20060102-150405")+`.tar.gz.age"`)
	err := writeBackup(w, s.root, s.accounts.all(), passphrase)
	s.record(r, a, "backup.download", "", err)
	if err != nil {
		log.Printf("backup failed: %v", err)
		panic(http.ErrAbortHandler) // makes the browser report a failed download
	}
	log.Print("backup finished")
}

// command runs "hako backup" and "hako restore".
func command(name string, root *os.Root, acc *accounts, state string, log *audit) error {
	err := runCommand(name, root, acc, state)
	if name == "backup" || name == "restore" {
		e := event{Via: "command", Action: "backup." + name}
		if err != nil {
			e.Error = err.Error()
		}
		log.add(e)
	}
	return err
}

func runCommand(name string, root *os.Root, acc *accounts, state string) error {
	passphrase := os.Getenv("HAKO_BACKUP_PASSPHRASE")
	if len(passphrase) < minPassphrase {
		return fmt.Errorf("set HAKO_BACKUP_PASSPHRASE to at least %d characters", minPassphrase)
	}
	switch name {
	case "backup":
		if fi, err := os.Stdout.Stat(); err == nil && fi.Mode()&fs.ModeCharDevice != 0 {
			return errors.New("redirect the output to a file")
		}
		// The server may be restoring a backup at the same time.
		file := filepath.Join(state, "restore.json")
		before, err := readRestoreState(file)
		if err != nil {
			return err
		} else if before.Swap != nil {
			return errBusy
		}
		if err := writeBackup(os.Stdout, root, acc.all(), passphrase); err != nil {
			return err
		}
		if after, err := readRestoreState(file); err != nil || !reflect.DeepEqual(before, after) {
			return errors.Join(errRestored, err)
		}
		return nil
	case "restore":
		files, err := restoreBackup(os.Stdin, root, acc, passphrase)
		if err != nil {
			if files > 0 {
				return fmt.Errorf("restore incomplete, the data folder now holds part of the backup (%d files): %w", files, err)
			}
			return fmt.Errorf("restore failed: %w", err)
		}
		log.Printf("restored %d files and %d accounts", files, len(acc.all()))
		return nil
	}
	return fmt.Errorf("unknown command %q, use backup or restore", name)
}
