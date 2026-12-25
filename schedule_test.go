package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func (c *client) schedule(keep string) string {
	c.t.Helper()
	dir := c.t.TempDir()
	for k, v := range map[string]string{
		"HAKO_BACKUP_AT": "03:00", "HAKO_BACKUP_KEEP": keep, "HAKO_BACKUP_DIR": dir,
		"HAKO_BACKUP_PASSPHRASE": testPassphrase, "TZ": "Asia/Taipei",
	} {
		c.t.Setenv(k, v)
	}
	c.reload()
	return dir
}

func (c *client) reload() {
	c.t.Helper()
	var err error
	if c.s.schedule, err = loadSchedule(filepath.Dir(c.s.audit.file), c.dir); err != nil {
		c.t.Fatal(err)
	}
}

func names(t *testing.T, dir string) string {
	t.Helper()
	items, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range items {
		out = append(out, d.Name())
	}
	return strings.Join(out, " ")
}

func TestAutoBackup(t *testing.T) {
	c := setup(t)
	if s := c.want(200, "GET", "/api/backup", ""); !strings.Contains(s, `"automatic":false`) {
		t.Error(s)
	}
	dir := c.schedule("2")
	c.put("a", "content")
	for _, name := range []string{ // two that may go, three that must stay
		"hako-auto-20200101-030000.tar.gz.age", "hako-auto-20200102-030000.tar.gz.age",
		"hako-20200101-030000.tar.gz.age", "hako-auto-mine.tar.gz.age", "photo.jpg",
	} {
		os.WriteFile(filepath.Join(dir, name), nil, 0o600)
	}
	c.s.autoBackup()

	files, _ := c.s.schedule.files()
	if len(files) != 2 || files[0].Name() != "hako-auto-20200102-030000.tar.gz.age" {
		t.Errorf("kept %v", files)
	}
	if s := names(t, dir); len(strings.Fields(s)) != 5 || !strings.Contains(s, "hako-20200101-030000") {
		t.Errorf("folder has %s", s)
	}
	made := files[1].Name()
	f, err := os.Open(filepath.Join(dir, made))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	_, root, acc := target(t)
	if n, err := restoreBackup(f, root, acc, testPassphrase); err != nil || n != 1 {
		t.Errorf("restored %d, %v", n, err)
	}
	if got := brief(c.audit("action=backup").Events); got != " system backup.auto | "+made+"\n" {
		t.Error(got)
	}

	c.reload() // as after a restart
	now := time.Now()
	if next := c.s.schedule.next(now); !next.After(now) {
		t.Errorf("would run again at %v", next)
	}
	var st struct {
		Last  lastBackup
		Files int
	}
	json.Unmarshal([]byte(c.want(200, "GET", "/api/backup", "")), &st)
	if st.Files != 2 || st.Last.Size == 0 || st.Last.Error != "" {
		t.Errorf("status %+v", st)
	}
}

func TestAutoBackupFailure(t *testing.T) {
	c := setup(t)
	dir := c.schedule("1")
	old := "hako-auto-20200101-030000.tar.gz.age"
	os.WriteFile(filepath.Join(dir, old), nil, 0o600)
	os.WriteFile(filepath.Join(c.dir, "locked"), nil, 0)
	if _, err := os.ReadFile(filepath.Join(c.dir, "locked")); err == nil { // root can read it
		c.s.schedule.dir = filepath.Join(dir, "missing")
	}
	c.s.autoBackup()
	if s := names(t, dir); s != old {
		t.Errorf("folder has %s", s)
	}
	c.reload()
	last := c.s.schedule.last
	if last.Error == "" || !last.OK.IsZero() {
		t.Errorf("%+v", last)
	}
	if e := c.audit("action=backup&result=failed").Events; len(e) != 1 {
		t.Errorf("events %v", e)
	}
	if next := c.s.schedule.next(time.Now()); !next.Equal(last.Started.Add(autoRetry)) {
		t.Errorf("retry at %v", next)
	}
}

func TestScheduleTimes(t *testing.T) {
	zone, err := time.LoadLocation("Asia/Taipei")
	if err != nil {
		t.Fatal(err)
	}
	at := func(s string) time.Time {
		v, err := time.ParseInLocation("01-02 15:04", s, zone)
		if err != nil {
			t.Fatal(err)
		}
		return v.AddDate(2026, 0, 0)
	}
	for _, x := range []struct{ name, now, ok, started, err, want string }{
		{"first start", "05-02 12:00", "", "", "", "05-02 12:00"},
		{"done today", "05-02 12:00", "05-02 03:00", "05-02 03:00", "", "05-03 03:00"},
		{"before today's time", "05-02 02:59", "05-01 03:00", "05-01 03:00", "", "05-02 03:00"},
		{"time has come", "05-02 03:00", "05-01 03:00", "05-01 03:00", "", "05-02 03:00"},
		{"slept through", "05-04 09:00", "05-01 03:00", "05-01 03:00", "", "05-04 09:00"},
		{"failed just now", "05-02 03:10", "05-01 03:00", "05-02 03:00", "x", "05-02 04:00"},
		{"failed a while ago", "05-02 04:00", "05-01 03:00", "05-02 03:00", "x", "05-02 04:00"},
		{"clock was wrong", "05-02 12:00", "06-01 03:00", "06-01 03:00", "", "05-02 12:00"},
	} {
		c := &schedule{hour: 3}
		if x.ok != "" {
			c.last.OK = at(x.ok)
		}
		if x.started != "" {
			c.last.Started = at(x.started)
		}
		c.last.Error = x.err
		if got := c.next(at(x.now)); !got.Equal(at(x.want)) {
			t.Errorf("%s: %v, want %s", x.name, got, x.want)
		}
	}
}

func TestScheduleSettings(t *testing.T) {
	c := setup(t)
	c.schedule("7")
	state := t.TempDir()
	os.Mkdir(filepath.Join(c.dir, "backups"), 0o755)
	for key, bad := range map[string]string{
		"HAKO_BACKUP_AT": "3am", "HAKO_BACKUP_KEEP": "0", "HAKO_BACKUP_PASSPHRASE": "short",
		"HAKO_BACKUP_DIR": filepath.Join(c.dir, "backups"), "TZ": "Taipei",
	} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, bad)
			if _, err := loadSchedule(state, c.dir); err == nil {
				t.Error("accepted")
			}
		})
	}
	t.Setenv("HAKO_BACKUP_DIR", "/no/such/disk")
	if _, err := loadSchedule(state, c.dir); err != nil {
		t.Errorf("a missing disk stops hako: %v", err)
	}
}
