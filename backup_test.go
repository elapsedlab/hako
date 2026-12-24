package main

import (
	"bytes"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testPassphrase = "long test passphrase"

// target returns an empty place to restore to.
func target(t *testing.T) (dir string, root *os.Root, acc *accounts) {
	t.Helper()
	dir = t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	acc, err = loadAccounts(t.TempDir(), testPassword)
	if err != nil {
		t.Fatal(err)
	}
	return
}

func TestBackupRoundTrip(t *testing.T) {
	c := setup(t)
	long := strings.Repeat("長", 60) + ".txt"
	big := strings.Repeat("0123456789abcdef", 20000)
	os.MkdirAll(filepath.Join(c.dir, "a/empty"), 0o755)
	c.put(long, "x")
	c.put("a/big", big)
	c.put("a/run.sh", "#!")
	os.Chmod(filepath.Join(c.dir, "a/run.sh"), 0o750)
	c.put(".hako-ABCDEFGHIJKLMNOPQRSTUVWXYZ", "half an upload")
	c.put(".hako-mine", "a real file")
	os.Symlink("/etc/passwd", filepath.Join(c.dir, "link"))
	when := time.Date(2020, 1, 2, 3, 4, 5, 123456789, time.UTC)
	os.Chtimes(filepath.Join(c.dir, "a/big"), when, when)
	os.Chmod(filepath.Join(c.dir, "a"), 0o555) // restoring must still be able to fill it
	os.Chtimes(filepath.Join(c.dir, "a"), when, when)
	t.Cleanup(func() { os.Chmod(filepath.Join(c.dir, "a"), 0o755) })
	token := c.create(accountView{Name: "bot", Service: true, Home: "/"})

	form := []string{"Content-Type", "application/x-www-form-urlencoded"}
	c.want(400, "POST", "/api/backup", "passphrase=short", form...)
	blob := c.want(200, "POST", "/api/backup", url.Values{"passphrase": {testPassphrase}}.Encode(), form...)
	if strings.Contains(blob, "bot") || !strings.HasPrefix(blob, "age-encryption.org/v1\n") {
		t.Fatal("not encrypted")
	}

	dir, root, acc := target(t)
	if n, err := restoreBackup(strings.NewReader(blob), root, acc, testPassphrase); err != nil || n != 4 {
		t.Fatalf("%d files, %v", n, err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(dir, "a"), 0o755) })
	for name, want := range map[string]string{long: "x", "a/big": big, "a/run.sh": "#!", ".hako-mine": "a real file"} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); string(b) != want {
			t.Errorf("%s: %v", name, err)
		}
	}
	if fi, _ := os.Stat(filepath.Join(dir, "a/run.sh")); fi.Mode().Perm() != 0o750 {
		t.Errorf("mode %v", fi.Mode())
	}
	for _, name := range []string{"a", "a/big"} {
		if fi, _ := os.Stat(filepath.Join(dir, name)); !fi.ModTime().Equal(when) {
			t.Errorf("%s: time %v", name, fi.ModTime())
		}
	}
	if fi, err := os.Stat(filepath.Join(dir, "a/empty")); err != nil || !fi.IsDir() {
		t.Error("empty folder lost")
	}
	if l, _ := os.Readlink(filepath.Join(dir, "link")); l != "/etc/passwd" {
		t.Errorf("link %q", l)
	}
	if _, err := os.Stat(filepath.Join(dir, ".hako-ABCDEFGHIJKLMNOPQRSTUVWXYZ")); err == nil {
		t.Error("temporary file in the backup")
	}
	if a, ok := acc.byToken(token); !ok || a.Name != "bot" {
		t.Error("account lost")
	}
	if _, err := restoreBackup(strings.NewReader(blob), root, acc, testPassphrase); err == nil {
		t.Error("restored over existing files")
	}
}

func TestDamagedBackupIsRefused(t *testing.T) {
	c := setup(t)
	c.put("a", strings.Repeat("x", 300_000))
	c.create(accountView{Name: "amy", Password: "amy-password"})
	var buf bytes.Buffer
	if err := writeBackup(&buf, c.s.root, c.s.accounts.all(), testPassphrase); err != nil {
		t.Fatal(err)
	}
	flipped := bytes.Clone(buf.Bytes())
	flipped[len(flipped)-10] ^= 1
	for name, try := range map[string]struct {
		blob       []byte
		passphrase string
	}{
		"wrong passphrase": {buf.Bytes(), "another passphrase"},
		"cut short":        {buf.Bytes()[:buf.Len()-1], testPassphrase},
		"changed":          {flipped, testPassphrase},
	} {
		_, root, acc := target(t)
		if _, err := restoreBackup(bytes.NewReader(try.blob), root, acc, try.passphrase); err == nil {
			t.Errorf("%s: accepted", name)
		} else if len(acc.all()) != 0 {
			t.Errorf("%s: accounts restored", name)
		}
	}
}

func TestBackupIsForAdminOnly(t *testing.T) {
	c := setup(t)
	c.create(accountView{Name: "amy", Password: "amy-password"})
	c.login("amy", "amy-password").want(403, "POST", "/api/backup", "")
	token := c.create(accountView{Name: "bot", Service: true})
	c.want(403, "POST", "/api/backup", "", "Authorization", "Bearer "+token)
}
