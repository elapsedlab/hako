package main

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type restoreReply struct {
	Busy    bool
	Backups []struct {
		Name string
		Time time.Time
		Size int64
	}
	Restore struct {
		Backup string
		Kept   *keptView
		Job    *restoreJob
	}
}

func (c *client) restoreStatus() (out restoreReply) {
	c.t.Helper()
	if err := json.Unmarshal([]byte(c.want(200, "GET", "/api/backup", "")), &out); err != nil {
		c.t.Fatal(err)
	}
	return out
}

// wait returns the error of the running job.
func (c *client) wait() string {
	c.t.Helper()
	for range 500 {
		if st := c.restoreStatus(); !st.Busy && !st.Restore.Job.Finished.IsZero() {
			return st.Restore.Job.Error
		}
		time.Sleep(10 * time.Millisecond)
	}
	c.t.Fatal("still running")
	return ""
}

func (c *client) read(name string) string {
	b, err := os.ReadFile(filepath.Join(c.dir, name))
	if err != nil {
		return "-"
	}
	return string(b)
}

// tree describes all files, kept ones included, and the accounts.
func (c *client) tree() string {
	c.t.Helper()
	var out strings.Builder
	filepath.WalkDir(c.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			c.t.Fatal(err)
		}
		rel, _ := filepath.Rel(c.dir, p)
		info, _ := d.Info()
		out.WriteString(rel + " " + info.Mode().String())
		if d.Type().IsRegular() {
			out.WriteString(" " + c.read(rel))
		}
		out.WriteString("\n")
		return nil
	})
	for _, a := range c.s.accounts.all() {
		out.WriteString("account " + a.Name + "\n")
	}
	return out.String()
}

func TestRestoreOnThePage(t *testing.T) {
	c := setup(t)
	dir := c.schedule("7")
	os.Mkdir(filepath.Join(c.dir, "amy"), 0o755)
	c.put("both", "old")
	c.put("amy/deleted", "back again")
	os.Mkdir(filepath.Join(c.dir, "locked"), 0o755)
	c.put("locked/file", "x")
	os.Chmod(filepath.Join(c.dir, "locked"), 0o555) // must be moved all the same
	t.Cleanup(func() { os.Chmod(filepath.Join(c.dir, "locked"), 0o755) })
	c.create(accountView{Name: "amy", Password: "amy-password", Home: "amy"})
	amy := c.login("amy", "amy-password")
	c.s.autoBackup()
	name := c.restoreStatus().Backups[0].Name

	os.Remove(filepath.Join(c.dir, "amy/deleted"))
	c.put("both", "new")
	c.put("added", "later")
	c.create(accountView{Name: "ben", Password: "ben-password", Home: "ben"})
	ben := c.login("ben", "ben-password")
	before := c.tree()

	body := toJSON(map[string]string{"name": name})
	c.want(202, "POST", "/api/backup/restore", body)
	if e := c.wait(); e != "" {
		t.Fatal(e)
	}
	if c.read("both") != "old" || c.read("amy/deleted") != "back again" || c.read("added") != "-" || c.read("locked/file") != "x" {
		t.Errorf("after restoring:\n%s", c.tree())
	}
	amy.want(200, "GET", "/api/file?path=deleted", "")
	ben.want(401, "GET", "/api/list", "")
	st := c.restoreStatus()
	if st.Restore.Backup != name || st.Restore.Kept == nil || st.Restore.Kept.Backup != "" {
		t.Errorf("%+v", st.Restore)
	}

	// Nobody can see or reach what is kept.
	for _, path := range []string{restoreDir, "/.HAKO-restore/x", "x/../" + restoreDir} {
		c.want(404, "GET", "/api/list?path="+path, "")
		c.want(404, "GET", "/api/file?path="+path, "")
		c.want(404, "PUT", "/api/file?path="+path+"/f", "x")
		c.want(404, "POST", "/api/mkdir?path="+path, "")
		c.want(404, "DELETE", "/api/file?path="+path, "")
		c.want(404, "POST", "/api/move?from=both&to="+path, "")
		c.want(404, "POST", "/api/move?to=b&from="+path, "")
		c.want(404, "GET", "/api/search?q=a&path="+path, "")
	}
	c.want(403, "POST", "/api/accounts", toJSON(accountView{Name: "eve", Password: testPassword, Home: restoreDir}))
	if s := c.want(200, "GET", "/api/list", "") + c.want(200, "GET", "/api/search?q=", ""); strings.Contains(s, "restore") || strings.Contains(s, "added") {
		t.Error(s)
	}
	if s := c.want(200, "GET", "/api/storage", ""); !strings.Contains(s, `"files":3,"folders":2`) {
		t.Error(s)
	}
	pr, pw := io.Pipe()
	go func() {
		pw.CloseWithError(writeBackup(pw, c.s.root, nil, testPassphrase))
	}()
	copied, root, _ := target(t)
	t.Cleanup(func() { os.Chmod(filepath.Join(copied, "locked"), 0o755) })
	if n, _, err := unpackBackup(pr, root, testPassphrase); err != nil || n != 3 {
		t.Errorf("a new backup has %d files, %v", n, err)
	}

	// Another restore must not push out the kept files.
	c.want(423, "POST", "/api/backup/restore", body)

	c.put("since", "restoring")
	c.want(202, "POST", "/api/backup/undo", "")
	if e := c.wait(); e != "" {
		t.Fatal(e)
	}
	kept := c.s.restorer.state.Kept.Dir
	if c.read(kept+"/since") != "restoring" || c.read(kept+"/both") != "old" {
		t.Error("the restored files were not kept")
	}
	if st := c.restoreStatus().Restore; st.Backup != "" || st.Kept.Backup != name {
		t.Errorf("%+v", st)
	}
	ben.want(200, "GET", "/api/list", "")
	c.want(202, "POST", "/api/backup/discard", "")
	if e := c.wait(); e != "" {
		t.Fatal(e)
	}
	if after := c.tree(); after != before {
		t.Errorf("not as before:\n%s\nbefore:\n%s", after, before)
	}
	c.want(404, "POST", "/api/backup/undo", "")
	if names(t, dir) != name {
		t.Error("backups changed")
	}
	want := "admin web backup.discard\nadmin web backup.undo\nadmin web backup.restore | " + name + "\n"
	if got := brief(c.audit("action=backup.discard&action=backup.undo&action=backup.restore").Events); got != want {
		t.Errorf("got %s want %s", got, want)
	}
}

func TestFailedRestoreChangesNothing(t *testing.T) {
	c := setup(t)
	dir := c.schedule("7")
	c.put("a", strings.Repeat("x", 200_000))
	c.s.autoBackup()
	good := c.restoreStatus().Backups[0].Name
	blob, _ := os.ReadFile(filepath.Join(dir, good))
	cut := "hako-auto-20200101-030000.tar.gz.age"
	os.WriteFile(filepath.Join(dir, cut), blob[:len(blob)-1], 0o600)
	os.WriteFile(filepath.Join(dir, "other"), blob, 0o600)
	c.put("a", "new")
	c.create(accountView{Name: "amy", Password: "amy-password", Home: "amy"})
	before := c.tree()

	try := func(name, passphrase string) string {
		c.want(202, "POST", "/api/backup/restore", toJSON(map[string]string{"name": name, "passphrase": passphrase}))
		return c.wait()
	}
	if e := try(good, "another passphrase"); e != "wrong passphrase" {
		t.Error(e)
	}
	if e := try(cut, ""); e == "" {
		t.Error("restored a damaged backup")
	}
	for _, name := range []string{"other", "../" + filepath.Base(dir) + "/" + good, "", "hako-auto-20210101-030000.tar.gz.age"} {
		c.want(404, "POST", "/api/backup/restore", toJSON(map[string]string{"name": name}))
	}
	// Fails when the files in use have already been moved away.
	if err := c.s.restorer.replace(restoreNew, good, nil); !errors.Is(err, fs.ErrNotExist) {
		t.Error(err)
	}
	c.s.restorer.tidy()
	if after := c.tree(); after != before {
		t.Errorf("changed:\n%s\nbefore:\n%s", after, before)
	}
	c.s.readOnly = true
	c.want(403, "POST", "/api/backup/restore", toJSON(map[string]string{"name": good}))
	c.s.readOnly = false
	amy := c.login("amy", "amy-password")
	for _, do := range []string{"restore", "undo", "discard"} {
		amy.want(403, "POST", "/api/backup/"+do, toJSON(map[string]string{"name": good}))
	}
	c.s.backupMu.Lock()
	c.want(423, "POST", "/api/backup/restore", toJSON(map[string]string{"name": good}))
	c.s.backupMu.Unlock()
}

// Stops replacing after every possible step, as if hako was killed.
func TestInterruptedRestoreIsTakenBack(t *testing.T) {
	for step := range 7 {
		c := setup(t)
		c.put("a", "a now")
		c.put("b", "b now")
		c.create(accountView{Name: "amy", Password: "amy-password", Home: "."})
		before := c.tree()

		r := c.s.restorer
		os.MkdirAll(filepath.Join(c.dir, restoreNew), 0o700)
		c.put(restoreNew+"/a", "a then")
		c.put(restoreNew+"/c", "c then")
		w := swap{In: restoreNew, Out: restoreKept + "x", Accounts: c.s.accounts.all()}
		emptied := w
		emptied.Emptied = true
		rename := func(from, to string) func() error {
			return func() error { return r.root.Rename(from, to) }
		}
		for _, do := range []func() error{
			func() error { return errors.Join(r.root.Mkdir(w.Out, 0o700), r.save(restoreState{Swap: &w})) },
			rename("a", w.Out+"/a"),
			rename("b", w.Out+"/b"),
			func() error { return r.save(restoreState{Swap: &emptied}) },
			rename(w.In+"/a", "a"),
			rename(w.In+"/c", "c"),
			func() error { return r.setAccounts(nil) },
		}[:step+1] {
			if err := do(); err != nil {
				t.Fatal(err)
			}
		}
		again := newRestorer(r.root, r.accounts, filepath.Dir(r.file))
		if interrupted, err := again.open(); err != nil || !interrupted {
			t.Errorf("step %d: %t, %v", step, interrupted, err)
		}
		if after := c.tree(); after != before {
			t.Errorf("step %d:\n%s\nbefore:\n%s", step, after, before)
		}
		if again.usable() != nil {
			t.Errorf("step %d: not usable", step)
		}
	}
}

func TestKeptFilesSurviveARestart(t *testing.T) {
	c := setup(t)
	c.schedule("7")
	c.put("a", "then")
	c.s.autoBackup()
	c.put("a", "now")
	c.want(202, "POST", "/api/backup/restore", toJSON(map[string]string{"name": c.restoreStatus().Backups[0].Name}))
	if e := c.wait(); e != "" {
		t.Fatal(e)
	}
	os.Mkdir(filepath.Join(c.dir, restoreNew), 0o700) // left over
	again := newRestorer(c.s.root, c.s.accounts, filepath.Dir(c.s.restorer.file))
	if _, err := again.open(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(c.dir, restoreNew)); err == nil {
		t.Error("leftovers stay")
	}
	if err := again.undo(); err != nil || c.read("a") != "now" {
		t.Errorf("%v, %s", err, c.read("a"))
	}
}

// slow is an upload that ends when told.
type slow struct {
	started, finish chan struct{}
	sent            bool
}

func (s *slow) Read(p []byte) (int, error) {
	if !s.sent {
		s.sent = true
		return copy(p, "data"), nil
	}
	close(s.started)
	<-s.finish
	return 0, io.EOF
}

func TestUploadDuringRestoreIsRefused(t *testing.T) {
	c := setup(t)
	os.Mkdir(filepath.Join(c.dir, "amy"), 0o755)
	r := c.s.restorer
	for _, home := range []string{".", "amy"} {
		root, err := c.s.root.OpenRoot(home)
		if err != nil {
			t.Fatal(err)
		}
		st := &store{root: root, top: home == ".", current: &r.current, generation: r.current.generation}
		body := &slow{started: make(chan struct{}), finish: make(chan struct{})}
		done := make(chan error)
		go func() { done <- st.write("up", body, true) }()
		<-body.started
		os.MkdirAll(filepath.Join(c.dir, restoreNew, "amy"), 0o755)
		if err := r.replace(restoreNew, "b", nil); err != nil {
			t.Fatal(err)
		}
		close(body.finish)
		if err := <-done; !errors.Is(err, errRestored) {
			t.Errorf("home %s: %v", home, err)
		}
		root.Close()
		if s := c.tree(); strings.Contains(s, " data\n") {
			t.Errorf("home %s: left behind\n%s", home, s)
		}
	}
}
