package main

import (
	"context"
	"io/fs"
	"time"
)

// disk describes a whole filesystem in bytes. Used and Free can add up to
// less than Total: some systems reserve space for the administrator.
type disk struct {
	Total uint64 `json:"diskTotal"` // 0 if unknown
	Used  uint64 `json:"diskUsed"`
	Free  uint64 `json:"diskFree"`
}

func newDisk(blocks, free, available, unit uint64) disk {
	return disk{Total: blocks * unit, Used: (blocks - free) * unit, Free: available * unit}
}

type usage struct {
	disk
	Size  int64 `json:"filesSize"` // what this account can see
	Files int   `json:"files"`
	Dirs  int   `json:"folders"`

	at   time.Time
	took time.Duration
}

// usage counts the files in an account's folder. The result is reused for 20
// times as long as counting took: small trees are always fresh, and huge ones
// do not keep the disk busy.
func (s *server) usage(ctx context.Context, a *access) (usage, error) {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	u, ok := s.usages[a.Home]
	if !ok || time.Since(u.at) > 20*u.took {
		u = usage{}
		start := time.Now()
		err := fs.WalkDir(a.store.root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				if p == "." {
					return err
				}
				return nil // unreadable or just deleted
			}
			if a.store.hides(p) {
				return skip(d)
			}
			if d.IsDir() {
				if p != "." {
					u.Dirs++
				}
			} else if info, err := d.Info(); err == nil && info.Mode().IsRegular() {
				u.Files++
				u.Size += info.Size()
			}
			return nil
		})
		if err != nil {
			return u, err
		}
		u.at, u.took = time.Now(), time.Since(start)
		s.usages[a.Home] = u
	}
	u.disk, _ = diskSpace(s.root.Name())
	return u, nil
}
