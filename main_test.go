package main

import (
	"encoding/json"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testPassword = "correct horse"

type client struct {
	t      *testing.T
	s      *server
	url    string
	dir    string
	cookie *http.Cookie
}

func setup(t *testing.T) *client {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "root")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	acc, err := loadAccounts(filepath.Join(filepath.Dir(dir), "state"), testPassword)
	if err != nil {
		t.Fatal(err)
	}
	s := newServer(root, acc, filepath.Join(filepath.Dir(dir), "state"))
	s.failWait = 0
	ts := httptest.NewServer(s.handler())
	t.Cleanup(func() { ts.Close(); root.Close() })
	c := &client{t: t, s: s, url: ts.URL, dir: dir}
	return c.login(adminName, testPassword)
}

func TestMain(m *testing.M) {
	pbkdf2Rounds = 1
	scryptWorkFactor = 1
	os.Exit(m.Run())
}

func creds(user, password string) string {
	return toJSON(map[string]string{"user": user, "password": password})
}

// login returns a client for another account on the same server.
func (c *client) login(user, password string) *client {
	c.t.Helper()
	n := &client{t: c.t, s: c.s, url: c.url, dir: c.dir}
	res, _ := n.do("POST", "/api/login", creds(user, password))
	if res.StatusCode != 204 || len(res.Cookies()) != 1 {
		c.t.Fatalf("login as %s: %d", user, res.StatusCode)
	}
	n.cookie = res.Cookies()[0]
	return n
}

// create makes an account and returns the token, if any.
func (c *client) create(v accountView) string {
	c.t.Helper()
	var out struct{ Token string }
	json.Unmarshal([]byte(c.want(200, "POST", "/api/accounts", toJSON(v))), &out)
	return out.Token
}

func (c *client) do(method, target, body string, headers ...string) (*http.Response, string) {
	c.t.Helper()
	req, err := http.NewRequest(method, c.url+target, strings.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	if c.cookie != nil {
		req.AddCookie(c.cookie)
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

func (c *client) want(code int, method, target, body string, headers ...string) string {
	c.t.Helper()
	res, b := c.do(method, target, body, headers...)
	if res.StatusCode != code {
		c.t.Fatalf("%s %s: got %d (%s), want %d", method, target, res.StatusCode, strings.TrimSpace(b), code)
	}
	return b
}

func (c *client) put(name, content string) {
	c.t.Helper()
	if err := os.WriteFile(filepath.Join(c.dir, name), []byte(content), 0o644); err != nil {
		c.t.Fatal(err)
	}
}

func TestAuth(t *testing.T) {
	c := setup(t)
	if !c.cookie.HttpOnly || c.cookie.SameSite != http.SameSiteStrictMode {
		t.Error("cookie flags missing")
	}
	c.want(200, "GET", "/api/list", "")
	c.want(204, "POST", "/api/logout", "")
	c.want(401, "GET", "/api/list", "") // the old cookie is really dead

	c.cookie = nil
	c.want(401, "POST", "/api/login", creds("admin", "wrong"))
	c.want(401, "POST", "/api/login", creds("nobody", testPassword))
	for _, r := range [][2]string{
		{"GET", "/api/list"}, {"GET", "/api/file?path=a"}, {"PUT", "/api/file?path=a"},
		{"DELETE", "/api/file?path=a"}, {"POST", "/api/mkdir?path=a"}, {"POST", "/api/move?from=a&to=b"},
		{"GET", "/api/storage"}, {"GET", "/api/accounts"}, {"POST", "/api/accounts"}, {"POST", "/mcp"},
	} {
		c.want(401, r[0], r[1], "")
	}
}

func TestLoginPageVersion(t *testing.T) {
	c := setup(t)
	c.cookie = nil
	page := c.want(200, "GET", "/", "")
	if !strings.Contains(page, "v"+version+" ") || strings.Contains(page, "{{") {
		t.Error("the login page does not show the version")
	}
}

func TestExpiredSession(t *testing.T) {
	c := setup(t)
	for k := range c.s.sessions {
		v := c.s.sessions[k]
		v.expires = time.Now().Add(-time.Second)
		c.s.sessions[k] = v
	}
	c.want(401, "GET", "/api/list", "")
}

func TestLoginThrottle(t *testing.T) {
	c := setup(t)
	for range cap(c.s.attempts) {
		c.s.attempts <- struct{}{}
	}
	c.want(429, "POST", "/api/login", creds("admin", testPassword))
	c.want(200, "GET", "/api/list", "") // existing sessions keep working
}

func TestCrossOrigin(t *testing.T) {
	c := setup(t)
	c.want(403, "POST", "/api/mkdir?path=x", "", "Sec-Fetch-Site", "cross-site")
	c.want(403, "POST", "/api/mkdir?path=x", "", "Origin", "https://evil.example")
}

func TestRoundTrip(t *testing.T) {
	c := setup(t)
	name := url.QueryEscape("資料夾/報告 #1&.txt")
	c.want(201, "POST", "/api/mkdir?path="+url.QueryEscape("資料夾"), "")
	c.want(409, "POST", "/api/mkdir?path="+url.QueryEscape("資料夾"), "")
	c.want(201, "PUT", "/api/file?path="+name, "one")
	c.want(409, "PUT", "/api/file?path="+name, "two")
	if got := c.want(200, "GET", "/api/file?path="+name, ""); got != "one" {
		t.Fatalf("got %q", got)
	}
	c.want(201, "PUT", "/api/file?overwrite=1&path="+name, "two")
	if got := c.want(206, "GET", "/api/file?path="+name, "", "Range", "bytes=1-"); got != "wo" {
		t.Fatalf("got %q", got)
	}
	c.want(204, "POST", "/api/move?to=b.txt&from="+name, "")
	c.want(404, "GET", "/api/file?path="+name, "")
	c.put("taken", "keep")
	c.want(409, "POST", "/api/move?from=b.txt&to=taken", "")
	c.want(204, "DELETE", "/api/file?path="+url.QueryEscape("資料夾"), "")
	c.want(404, "DELETE", "/api/file?path=nope", "")

	left, _ := os.ReadDir(c.dir)
	if len(left) != 2 { // b.txt, taken: no temporary files
		t.Fatalf("left over: %v", left)
	}
}

func TestContainment(t *testing.T) {
	c := setup(t)
	outside := filepath.Join(filepath.Dir(c.dir), "secret")
	os.Mkdir(outside, 0o755)
	os.WriteFile(filepath.Join(outside, "f.txt"), []byte("secret"), 0o644)
	os.Symlink(outside, filepath.Join(c.dir, "link"))

	c.want(404, "GET", "/api/file?path=../secret/f.txt", "")
	c.want(403, "GET", "/api/file?path=link/f.txt", "")
	c.want(403, "GET", "/api/list?path=link", "")
	c.want(403, "PUT", "/api/file?path=link/new", "x")
	c.want(403, "DELETE", "/api/file?path=link/f.txt", "")
	c.want(400, "DELETE", "/api/file?path=/", "")
	c.want(400, "DELETE", "/api/file?path=a/..", "")

	// Deleting the link removes the link, not what it points to.
	c.want(204, "DELETE", "/api/file?path=link", "")
	if b, _ := os.ReadFile(filepath.Join(outside, "f.txt")); string(b) != "secret" {
		t.Fatal("file outside the root was touched")
	}
}

func TestActiveContentIsDownloaded(t *testing.T) {
	c := setup(t)
	for _, name := range []string{"x.html", "x.svg", "x.xml", "x"} {
		c.put(name, "<script>alert(1)</script>")
		res, _ := c.do("GET", "/api/file?path="+name, "")
		if !strings.HasPrefix(res.Header.Get("Content-Disposition"), "attachment") ||
			res.Header.Get("Content-Type") != "application/octet-stream" ||
			res.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: %v", name, res.Header)
		}
	}
}

func TestInterruptedUpload(t *testing.T) {
	c := setup(t)
	c.put("a", "original")
	conn, err := net.Dial("tcp", strings.TrimPrefix(c.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(conn, "PUT /api/file?overwrite=1&path=a HTTP/1.1\r\nHost: x\r\nCookie: "+
		c.cookie.Name+"="+c.cookie.Value+"\r\nContent-Length: 1000\r\n\r\npartial")
	conn.(*net.TCPConn).CloseWrite()
	io.Copy(io.Discard, conn)
	conn.Close()
	time.Sleep(50 * time.Millisecond)
	if b, _ := os.ReadFile(filepath.Join(c.dir, "a")); string(b) != "original" {
		t.Fatalf("got %q", b)
	}
	if left, _ := os.ReadDir(c.dir); len(left) != 1 {
		t.Fatalf("left over: %v", left)
	}
	if log := c.want(200, "GET", "/api/audit", ""); !strings.Contains(log, errCutOff.Error()) {
		t.Fatalf("not in the audit log: %s", log)
	}
}

func TestReadOnly(t *testing.T) {
	c := setup(t)
	c.s.readOnly = true
	c.put("a", "x")
	c.want(200, "GET", "/api/file?path=a", "")
	c.want(403, "PUT", "/api/file?path=b", "x")
	c.want(403, "DELETE", "/api/file?path=a", "")
	c.want(403, "POST", "/api/mkdir?path=d", "")
	c.want(403, "POST", "/api/move?from=a&to=b", "")
}

func TestSearch(t *testing.T) {
	admin := setup(t)
	admin.create(accountView{Name: "amy", Home: "people/amy", Password: "amy-password"})
	amy := admin.login("amy", "amy-password")
	admin.want(201, "POST", "/api/mkdir?path=people/amy/Report", "")
	admin.put("report-secret.txt", "x")
	admin.put("people/amy/Report/a.txt", "x")
	admin.put("people/amy/Report/my report.txt", "hello")
	os.Symlink("../../report-secret.txt", filepath.Join(admin.dir, "people/amy/link"))

	search := func(c *client, url string) string {
		t.Helper()
		var out struct {
			Entries []entry
			More    bool
		}
		if err := json.Unmarshal([]byte(c.want(200, "GET", url, "")), &out); err != nil {
			t.Fatal(err)
		}
		names := []string{}
		for _, e := range out.Entries {
			names = append(names, e.Name)
		}
		return strings.Join(names, "|")
	}
	for _, c := range []struct {
		who       *client
		url, want string
	}{
		{amy, "/api/search?q=REPORT", "Report|Report/my report.txt"},
		{amy, "/api/search?q=report&path=Report", "my report.txt"},
		{amy, "/api/search?q=secret", ""},
		{amy, "/api/search?q=secret&path=../..", ""},
		{admin, "/api/search?q=secret", "report-secret.txt"},
		{admin, "/api/search?q=my+report&path=people", "amy/Report/my report.txt"},
	} {
		if got := search(c.who, c.url); got != c.want {
			t.Errorf("%s as %s: got %q, want %q", c.url, map[bool]string{true: "admin", false: "amy"}[c.who == admin], got, c.want)
		}
	}
	amy.want(404, "GET", "/api/search?q=x&path=missing", "")
	admin.cookie = nil
	admin.want(401, "GET", "/api/search?q=x", "")
}

func TestFolders(t *testing.T) {
	c := setup(t)
	os.MkdirAll(filepath.Join(c.dir, "home/deep/deeper"), 0o755)
	os.MkdirAll(filepath.Join(c.dir, "home/flat"), 0o755)
	os.Mkdir(filepath.Join(c.dir, "other"), 0o755)
	c.put("home/file.txt", "x")
	c.put("home/flat/file.txt", "x")
	os.Symlink("../other", filepath.Join(c.dir, "home/out"))

	get := func(c *client, path string) map[string]bool {
		var list []folder
		if err := json.Unmarshal([]byte(c.want(200, "GET", "/api/folders?path="+url.QueryEscape(path), "")), &list); err != nil {
			t.Fatal(err)
		}
		folders := map[string]bool{}
		for _, f := range list {
			folders[f.Name] = f.Parent
		}
		return folders
	}
	check := func(got, want map[string]bool) {
		t.Helper()
		if !maps.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	}
	check(get(c, ""), map[string]bool{"home": true, "other": false})
	check(get(c, "home"), map[string]bool{"deep": true, "flat": false, "out": false})
	check(get(c, "home/flat"), map[string]bool{})

	// An account sees the tree of its own folder only, also through links.
	c.create(accountView{Name: "amy", Home: "home", Password: testPassword})
	amy := c.login("amy", testPassword)
	check(get(amy, ""), map[string]bool{"deep": true, "flat": false})
	amy.want(404, "GET", "/api/folders?path=../other", "")
	amy.want(403, "GET", "/api/folders?path=out", "")
	amy.want(400, "GET", "/api/folders?path=file.txt", "")
	amy.cookie = nil
	amy.want(401, "GET", "/api/folders", "")
}
