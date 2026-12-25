package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
)

type auditReply struct {
	Events []event
	More   bool
}

func (c *client) audit(query string) auditReply {
	c.t.Helper()
	var out auditReply
	if err := json.Unmarshal([]byte(c.want(200, "GET", "/api/audit?"+query, "")), &out); err != nil {
		c.t.Fatal(err)
	}
	return out
}

func brief(events []event) string {
	var b strings.Builder
	for _, e := range events {
		fmt.Fprintf(&b, "%s %s %s", e.User, e.Via, e.Action)
		for _, s := range []string{e.Target, e.To, e.Error} {
			if s != "" {
				b.WriteString(" | " + s)
			}
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func TestAuditRecordsWhatAccountsDo(t *testing.T) {
	c := setup(t)
	token := c.create(accountView{Name: "bot", Service: true, Home: "ai"})
	c.create(accountView{Name: "amy", Password: "amy-password", Home: "team", ReadOnly: true})
	bot := []string{"Authorization", "Bearer " + token}
	c.want(201, "PUT", "/api/file?path=a.txt", "one")
	c.want(201, "PUT", "/api/file?path=a.txt&overwrite=1", "two")
	c.want(409, "PUT", "/api/file?path=a.txt", "three")
	c.want(200, "GET", "/api/file?path=a.txt", "")
	c.want(200, "GET", "/api/file?path=a.txt&dl=1", "")
	c.want(201, "POST", "/api/mkdir?path=d", "")
	c.want(204, "POST", "/api/move?from=a.txt&to=d/b.txt", "")
	c.want(204, "DELETE", "/api/file?path=d", "")
	c.want(201, "PUT", "/api/file?path=../x", "x", bot...)
	call := func(tool, args string) {
		c.want(200, "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tool+`","arguments":`+args+`}}`, bot...)
	}
	call("write_file", `{"path":"n","content":"secret text"}`)
	call("read_file", `{"path":"n"}`)
	call("read_file", `{"path":"n","offset":3}`)
	c.want(204, "PATCH", "/api/accounts?name=bot", `{"readOnly":true}`)
	call("write_file", `{"path":"m","content":"x"}`)
	c.want(200, "POST", "/api/accounts/reset?name=bot", "{}")
	c.want(401, "GET", "/api/list", "", bot...)
	amy := c.login("amy", "amy-password")
	amy.want(403, "DELETE", "/api/file?path=y", "")
	amy.want(403, "GET", "/api/audit", "")
	amy.want(204, "POST", "/api/logout", "")
	c.want(401, "POST", "/api/login", creds("amy", "a wrong password"))

	want := `amy web session.login | wrong account or password
amy web session.logout
amy web file.delete | team/y | read-only account
amy web session.login
 api session.token | wrong token
admin web account.reset | bot
bot mcp file.upload | ai/m | read-only account
admin web account.readonly | bot
bot mcp file.view | ai/n
bot mcp file.upload | ai/n
bot api file.upload | ai/x
admin web file.delete | d
admin web file.move | a.txt | d/b.txt
admin web file.mkdir | d
admin web file.download | a.txt
admin web file.view | a.txt
admin web file.upload | a.txt | already exists
admin web file.overwrite | a.txt
admin web file.upload | a.txt
admin web account.create | amy
admin web account.create | bot
admin web session.login
`
	if got := brief(c.audit("").Events); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if got := brief(c.audit("kind=file&failed=1&text=TEAM").Events); got != "amy web file.delete | team/y | read-only account\n" {
		t.Errorf("filter: %s", got)
	}
	b, _ := os.ReadFile(c.s.audit.file)
	for _, secret := range []string{token, "a wrong password", "secret text", testPassword} {
		if strings.Contains(string(b), secret) {
			t.Errorf("the log contains %q", secret)
		}
	}
	if fi, _ := os.Stat(c.s.audit.file); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
}

func TestAuditCountsPartsAsOneRead(t *testing.T) {
	c := setup(t)
	c.put("v.mp4", strings.Repeat("x", 100))
	for _, part := range []string{"bytes=0-9", "bytes=10-19", "bytes=50-"} {
		c.want(206, "GET", "/api/file?path=v.mp4", "", "Range", part)
	}
	if n := len(c.audit("kind=file").Events); n != 1 {
		t.Errorf("%d events", n)
	}
}

func TestAuditPagesAcrossFiles(t *testing.T) {
	old := auditMaxSize
	auditMaxSize = 20_000
	defer func() { auditMaxSize = old }()
	c := setup(t)
	l := c.s.audit
	for i := range 650 { // about 80 kB; some lines cross the blocks read
		l.add(event{Via: "system", Action: "file.upload", Target: fmt.Sprintf("長檔名-%03d", i)})
	}
	if _, err := os.Stat(l.name(2)); err != nil {
		t.Fatal("no new file was started")
	}
	next, query := 649, ""
	for {
		page := c.audit("kind=file" + query)
		for _, e := range page.Events {
			if want := fmt.Sprintf("長檔名-%03d", next); e.Target != want {
				t.Fatalf("got %s, want %s", e.Target, want)
			}
			next--
		}
		if !page.More {
			break
		}
		// New events must not shift the pages.
		l.add(event{Via: "system", Action: "file.upload", Target: "newer"})
		query = "&before=" + url.QueryEscape(lastTime(page.Events))
	}
	if next != -1 {
		t.Errorf("stopped before %d", next)
	}
	for range 2000 {
		l.add(event{Via: "system", Action: "file.upload", Target: "filler"})
	}
	if _, err := os.Stat(l.name(auditKeep + 1)); err == nil {
		t.Error("too many files kept")
	}
}

func lastTime(events []event) string {
	b, _ := events[len(events)-1].Time.MarshalText()
	return string(b)
}

func TestAuditLimitsFailuresWithoutAccount(t *testing.T) {
	l := newAudit(t.TempDir())
	for range 500 {
		l.addFailure(event{User: strings.Repeat("長", 5000), Action: "session.login", Error: "wrong"})
	}
	l.add(event{User: "admin", Action: "session.login"})
	l.endBurst("session.login")
	events, _, err := l.find(context.Background(), auditFilter{})
	if err != nil || len(events) != auditBurst+2 || events[0].Count != 500-auditBurst {
		t.Fatalf("%d events, %v", len(events), err)
	}
	if n := len(events[2].User); n > auditMaxField+3 {
		t.Errorf("name of %d bytes", n)
	}
}
