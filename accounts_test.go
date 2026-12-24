package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAccountIsLimitedToItsFolder(t *testing.T) {
	admin := setup(t)
	admin.put("top.txt", "private")
	admin.create(accountView{Name: "amy", Home: "/people/amy", Password: "amy-password"})
	amy := admin.login("amy", "amy-password")

	amy.want(201, "PUT", "/api/file?path=mine.txt", "hi")
	if b, _ := os.ReadFile(filepath.Join(admin.dir, "people/amy/mine.txt")); string(b) != "hi" {
		t.Fatalf("got %q", b)
	}
	amy.want(404, "GET", "/api/file?path=../../top.txt", "")
	amy.want(404, "GET", "/api/file?path=top.txt", "")
	os.Symlink("../../top.txt", filepath.Join(admin.dir, "people/amy/link"))
	amy.want(403, "GET", "/api/file?path=link", "")
	amy.want(204, "POST", "/api/move?from=mine.txt&to=../../stolen.txt", "") // ends up in her own folder
	if _, err := os.Stat(filepath.Join(admin.dir, "stolen.txt")); err == nil {
		t.Fatal("moved out of the folder")
	}
	for _, r := range [][2]string{
		{"GET", "/api/accounts"}, {"POST", "/api/accounts"}, {"PATCH", "/api/accounts?name=amy"},
		{"DELETE", "/api/accounts?name=amy"}, {"POST", "/api/accounts/reset?name=amy"},
	} {
		amy.want(403, r[0], r[1], "{}")
	}
	amy.want(403, "POST", "/mcp", "{}") // people do not get MCP

	os.RemoveAll(filepath.Join(admin.dir, "people"))
	amy.want(403, "GET", "/api/list", "") // a missing folder must not widen access
}

func TestAccountLifecycle(t *testing.T) {
	admin := setup(t)
	for _, name := range []string{"", "admin", "Amy", "a/b", "../x", strings.Repeat("a", 33)} {
		admin.want(400, "POST", "/api/accounts", toJSON(accountView{Name: name, Password: "long-enough"}))
	}
	admin.want(400, "POST", "/api/accounts", toJSON(accountView{Name: "amy", Password: "short"}))
	admin.create(accountView{Name: "amy", Password: "amy-password", ReadOnly: true})
	admin.want(409, "POST", "/api/accounts", toJSON(accountView{Name: "amy", Password: "amy-password"}))

	amy := admin.login("amy", "amy-password")
	amy.want(403, "PUT", "/api/file?path=x", "x")
	admin.want(204, "PATCH", "/api/accounts?name=amy", `{"readOnly":false}`)
	amy.want(201, "PUT", "/api/file?path=x", "x")

	admin.want(200, "POST", "/api/accounts/reset?name=amy", `{"password":"new-password"}`)
	amy.want(401, "GET", "/api/list", "") // the old session ends
	amy = admin.login("amy", "new-password")
	admin.want(204, "DELETE", "/api/accounts?name=amy", "")
	amy.want(401, "GET", "/api/list", "")
	admin.want(404, "DELETE", "/api/accounts?name=amy", "")
	admin.want(404, "POST", "/api/accounts/reset?name=admin", `{"password":"new-password"}`)
	if strings.Contains(admin.want(200, "GET", "/api/accounts", ""), "hash") {
		t.Fatal("hash sent to the browser")
	}
}

func TestAccountsSurviveRestart(t *testing.T) {
	c := setup(t)
	token := c.create(accountView{Name: "bot", Service: true, Home: "ai"})
	b, err := os.ReadFile(c.s.accounts.file)
	if err != nil || strings.Contains(string(b), token) {
		t.Fatalf("token stored in the clear, or %v", err)
	}
	if fi, _ := os.Stat(c.s.accounts.file); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	again, err := loadAccounts(filepath.Dir(c.s.accounts.file), testPassword)
	if err != nil {
		t.Fatal(err)
	}
	if acc, ok := again.byToken(token); !ok || acc.Name != "bot" || acc.Home != "ai" {
		t.Fatalf("got %+v", acc)
	}
}

func TestServiceAccount(t *testing.T) {
	c := setup(t)
	token := c.create(accountView{Name: "bot", Service: true})
	bot := &client{t: t, s: c.s, url: c.url, dir: c.dir}
	bot.want(200, "GET", "/api/list", "", "Authorization", "Bearer "+token)
	bot.want(403, "GET", "/api/accounts", "", "Authorization", "Bearer "+token)
	bot.want(401, "GET", "/api/list", "", "Authorization", "Bearer "+token+"x")
	bot.want(401, "POST", "/api/login", creds("bot", token)) // no web login
	// A bad token is not rescued by a good cookie.
	c.want(401, "GET", "/api/list", "", "Authorization", "Bearer nope")

	c.want(200, "POST", "/api/accounts/reset?name=bot", "{}")
	bot.want(401, "GET", "/api/list", "", "Authorization", "Bearer "+token)
}

func TestStorage(t *testing.T) {
	c := setup(t)
	os.MkdirAll(filepath.Join(c.dir, "ai/sub"), 0o755)
	c.put("a", "12345")
	c.put("ai/b", "123")
	c.create(accountView{Name: "amy", Home: "ai", Password: "amy-password"})
	get := func(c *client) (u usage) {
		json.Unmarshal([]byte(c.want(200, "GET", "/api/storage", "")), &u)
		return
	}
	if u := get(c); u.Size != 8 || u.Files != 2 || u.Dirs != 2 || u.Total == 0 || u.Used+u.Free > u.Total {
		t.Fatalf("got %+v", u)
	}
	if u := get(c.login("amy", "amy-password")); u.Size != 3 || u.Files != 1 || u.Dirs != 1 {
		t.Fatalf("got %+v", u)
	}
}
