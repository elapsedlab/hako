package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // the image has no time zones of its own
)

const (
	autoPrefix  = "hako-auto-" // unlike a downloaded backup, so that those are never deleted
	autoSuffix  = ".tar.gz.age"
	autoTime    = "20060102-150405"
	autoPartial = "hako-auto.partial"
	autoRetry   = time.Hour // after a failure
)

var errInside = errors.New("the backup folder must not be inside HAKO_ROOT")

// lastBackup is kept in backup.json, so that a restart neither repeats a
// backup nor forgets a failure.
type lastBackup struct {
	Started  time.Time `json:"started"` // of the last attempt
	Finished time.Time `json:"finished"`
	Error    string    `json:"error"`     // of the last attempt; "" = it worked
	OK       time.Time `json:"succeeded"` // start of the last one that worked
	Size     int64     `json:"size"`      // of that one
}

// schedule makes a backup every day at the same time.
type schedule struct {
	hour, minute int
	keep         int
	dir          string
	data         string // HAKO_ROOT
	passphrase   string
	file         string // backup.json

	mu      sync.Mutex
	last    lastBackup
	running bool
}

// loadSchedule returns nil if HAKO_BACKUP_AT is not set. Wrong settings are
// errors, but a missing folder is not: it may be a disk that comes back.
func loadSchedule(state, data string) (*schedule, error) {
	at := os.Getenv("HAKO_BACKUP_AT")
	if at == "" {
		return nil, nil
	}
	t, err := time.Parse("15:04", at)
	if err != nil {
		return nil, fmt.Errorf("HAKO_BACKUP_AT must be a time like 03:00, not %q", at)
	}
	c := &schedule{
		hour: t.Hour(), minute: t.Minute(), data: data,
		dir: os.Getenv("HAKO_BACKUP_DIR"), passphrase: os.Getenv("HAKO_BACKUP_PASSPHRASE"),
		file: filepath.Join(state, "backup.json"),
	}
	if c.keep, err = strconv.Atoi(env("HAKO_BACKUP_KEEP", "7")); err != nil || c.keep < 1 {
		return nil, errors.New("HAKO_BACKUP_KEEP must be a number from 1")
	}
	if len(c.passphrase) < minPassphrase {
		return nil, fmt.Errorf("HAKO_BACKUP_AT needs HAKO_BACKUP_PASSPHRASE with at least %d characters", minPassphrase)
	}
	if c.dir == "" {
		return nil, errors.New("HAKO_BACKUP_AT needs HAKO_BACKUP_DIR")
	}
	if tz := os.Getenv("TZ"); tz != "" { // Go would silently use UTC
		if _, err := time.LoadLocation(tz); err != nil {
			return nil, fmt.Errorf("unknown time zone %q, use a name like Asia/Taipei", tz)
		}
	}
	if err := c.checkDir(); errors.Is(err, errInside) {
		return nil, err
	}
	b, err := os.ReadFile(c.file)
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	} else if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &c.last); err != nil {
		log.Printf("ignoring damaged %s: %v", c.file, err)
		c.last = lastBackup{}
	}
	return c, nil
}

// checkDir refuses a folder inside the data: every backup would then contain
// the ones before it, and accounts could delete them.
func (c *schedule) checkDir() error {
	in, err := inside(c.dir, c.data)
	if err == nil && in {
		err = errInside
	}
	return err
}

// planned returns the latest planned time that is not after now, and the one
// that follows it.
func (c *schedule) planned(now time.Time) (latest, next time.Time) {
	y, m, d := now.Date()
	day := func(offset int) time.Time {
		return time.Date(y, m, d+offset, c.hour, c.minute, 0, 0, now.Location())
	}
	if today := day(0); !today.After(now) {
		return today, day(1)
	}
	return day(-1), day(0)
}

// next returns when the next backup starts. A planned time that was missed,
// for instance because the computer slept, is made up for at once; so is the
// very first backup, which shows that the settings work.
// It must be called with mu held.
func (c *schedule) next(now time.Time) time.Time {
	latest, next := c.planned(now)
	if ok := c.last.OK; !ok.Before(latest) && !ok.After(now) {
		return next
	}
	if retry := c.last.Started.Add(autoRetry); c.last.Error != "" && retry.After(now) && !c.last.Started.After(now) {
		return retry
	}
	return now
}

// runSchedule checks the clock every minute instead of waiting for the planned time,
// as long timers stand still while a computer sleeps.
func (s *server) runSchedule(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		now := time.Now().Round(0) // wall clock only
		s.schedule.mu.Lock()
		due := !s.schedule.next(now).After(now)
		s.schedule.mu.Unlock()
		if due {
			s.autoBackup()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *server) autoBackup() {
	c := s.schedule
	s.backupMu.Lock() // waits for a download to finish
	defer s.backupMu.Unlock()

	start := time.Now().Round(0)
	c.mu.Lock()
	c.running = true
	// Saved first: if hako is stopped or killed on the way, that counts as a
	// failure and is tried again later, not over and over.
	c.last.Started, c.last.Finished, c.last.Error = start, time.Time{}, "interrupted"
	c.save()
	c.mu.Unlock()

	log.Print("automatic backup started")
	name, size, err := s.backupToDir(start)
	e := event{Via: "system", Action: "backup.auto", Target: name}

	c.mu.Lock()
	c.running = false
	c.last.Finished, c.last.Error = time.Now().Round(0), ""
	if err != nil {
		c.last.Error = err.Error()
		e.Error = err.Error()
		log.Printf("automatic backup failed: %v", err)
	} else {
		c.last.OK, c.last.Size = start, size
		log.Printf("automatic backup finished: %s", name)
	}
	c.save()
	c.mu.Unlock()
	s.audit.add(e)
	if err == nil {
		if err := c.prune(name); err != nil {
			log.Printf("deleting old backups: %v", err)
		}
	}
}

// save must be called with mu held.
func (c *schedule) save() {
	tmp := c.file + ".tmp"
	if err := os.WriteFile(tmp, []byte(toJSON(c.last)), 0o600); err != nil {
		log.Printf("saving the backup state: %v", err)
	} else if err := os.Rename(tmp, c.file); err != nil {
		log.Printf("saving the backup state: %v", err)
	}
}

// backupToDir writes to a partial file first, so that a file with the final
// name is always complete.
func (s *server) backupToDir(at time.Time) (name string, size int64, err error) {
	c := s.schedule
	if err := c.checkDir(); err != nil {
		return "", 0, err
	}
	if err := s.findBackupDir(); err != nil {
		return "", 0, err
	}
	if err := s.restorer.usable(); err != nil {
		return "", 0, err
	}
	partial := filepath.Join(c.dir, autoPartial)
	f, err := os.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", 0, err
	}
	defer os.Remove(partial) // no-op once renamed
	err = writeBackup(f, s.root, s.accounts.all(), c.passphrase)
	if err == nil {
		err = f.Sync()
	}
	if info, serr := f.Stat(); serr == nil {
		size = info.Size()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return "", 0, err
	}
	name = autoPrefix + at.Format(autoTime) + autoSuffix
	return name, size, os.Rename(partial, filepath.Join(c.dir, name))
}

// findBackupDir does the check of checkDir for a container, where the data and
// the backups are mounts whose paths do not show that one holds the other.
func (s *server) findBackupDir() error {
	dir, err := os.Stat(s.schedule.dir)
	if err != nil {
		return err
	}
	return fs.WalkDir(s.root.FS(), ".", func(_ string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil // writeBackup reports what it cannot read
		}
		if info, err := d.Info(); err == nil && os.SameFile(info, dir) {
			return errInside
		}
		return nil
	})
}

// files lists the automatic backups, oldest first.
func (c *schedule) files() ([]fs.DirEntry, error) {
	items, err := os.ReadDir(c.dir)
	return slices.DeleteFunc(items, func(d fs.DirEntry) bool {
		at, ok := strings.CutPrefix(d.Name(), autoPrefix)
		at, ok2 := strings.CutSuffix(at, autoSuffix)
		_, err := time.Parse(autoTime, at)
		return !ok || !ok2 || err != nil || !d.Type().IsRegular()
	}), err
}

// prune deletes the oldest backups, but never the one just made.
func (c *schedule) prune(made string) error {
	files, err := c.files()
	if err != nil {
		return err
	}
	files = slices.DeleteFunc(files, func(d fs.DirEntry) bool { return d.Name() == made })
	for len(files) > c.keep-1 {
		if err := os.Remove(filepath.Join(c.dir, files[0].Name())); err != nil {
			return err
		}
		log.Printf("deleted old backup %s", files[0].Name())
		files = files[1:]
	}
	return nil
}

func (s *server) backupStatus(w http.ResponseWriter, _ *http.Request, _ *access) {
	c := s.schedule
	busy := !s.backupMu.TryLock()
	if !busy {
		s.backupMu.Unlock()
	}
	if c == nil {
		writeJSON(w, map[string]any{"automatic": false, "busy": busy, "restore": s.restorer.status()})
		return
	}
	files, err := c.files()
	if err != nil {
		log.Printf("listing backups: %v", err)
	}
	type view struct {
		Name string    `json:"name"`
		Time time.Time `json:"time"`
		Size int64     `json:"size"`
	}
	backups := []view{} // newest first
	for _, d := range slices.Backward(files) {
		at := strings.TrimSuffix(strings.TrimPrefix(d.Name(), autoPrefix), autoSuffix)
		t, _ := time.ParseInLocation(autoTime, at, time.Local)
		if info, err := d.Info(); err == nil {
			backups = append(backups, view{d.Name(), t, info.Size()})
		}
	}
	restore := s.restorer.status()
	c.mu.Lock()
	defer c.mu.Unlock()
	writeJSON(w, map[string]any{
		"automatic": true, "busy": busy, "running": c.running, "last": c.last,
		"next": c.next(time.Now().Round(0)), "keep": c.keep, "files": len(files), "folderOK": err == nil,
		"backups": backups, "restore": restore,
	})
}
