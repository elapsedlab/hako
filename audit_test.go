package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

type auditReply struct {
	Events []event
	More   bool
	Total  int
	Facets map[string][]valueCount
	Chart  *auditChart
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
	if got := brief(c.audit("action=file&result=failed&text=TEAM").Events); got != "amy web file.delete | team/y | read-only account\n" {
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
	if n := len(c.audit("action=file").Events); n != 1 {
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
		page := c.audit("action=file" + query)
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
		query = "&after=" + url.QueryEscape(lastTime(page.Events))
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
	res, err := l.find(context.Background(), auditFilter{desc: true})
	if err != nil {
		t.Fatal(err)
	}
	events := res.Events
	if len(events) != auditBurst+2 || events[0].Count != 500-auditBurst {
		t.Fatalf("%d events", len(events))
	}
	if n := len(events[2].User); n > auditMaxField+3 {
		t.Errorf("name of %d bytes", n)
	}
}

func TestAuditSortsAndFilters(t *testing.T) {
	old := auditMaxSize
	auditMaxSize = 10_000
	defer func() { auditMaxSize = old }()
	c := setup(t)
	l := c.s.audit
	users := []string{"amy", "bob", "chi"}
	for i := range 330 { // several files and pages
		l.add(event{User: users[i%3], Via: []string{"web", "mcp"}[i%2], Action: []string{"file.view", "file.delete"}[i%2], Target: fmt.Sprintf("p%03d", (i*7)%330)})
	}
	all := func(query string) (out []event) {
		t.Helper()
		after := ""
		for {
			page := c.audit(query + after)
			out = append(out, page.Events...)
			if !page.More {
				return out
			}
			last := page.Events[len(page.Events)-1]
			value := map[bool]string{true: last.User, false: last.Target}[strings.Contains(query, "sort=user")]
			after = "&after=" + url.QueryEscape(lastTime(page.Events)) + "&afterValue=" + url.QueryEscape(value)
		}
	}
	for query, less := range map[string]func(a, b event) bool{
		"sort=time&order=asc":    func(a, b event) bool { return a.Time.Before(b.Time) },
		"sort=time&order=desc":   func(a, b event) bool { return a.Time.After(b.Time) },
		"sort=target&order=asc":  func(a, b event) bool { return a.Target < b.Target },
		"sort=target&order=desc": func(a, b event) bool { return a.Target > b.Target },
		"sort=user&order=asc":    func(a, b event) bool { return a.User < b.User || a.User == b.User && a.Time.After(b.Time) },
		"sort=user&order=desc":   func(a, b event) bool { return a.User > b.User || a.User == b.User && a.Time.After(b.Time) },
	} {
		got := all("action=file&" + query)
		if len(got) != 330 {
			t.Errorf("%s: %d events", query, len(got))
		}
		for i := 1; i < len(got); i++ {
			if !less(got[i-1], got[i]) {
				t.Errorf("%s: wrong order at %d", query, i)
				break
			}
		}
	}

	byTime := all("action=file&order=asc")
	at := func(i int) string { return url.QueryEscape(lastTime(byTime[i : i+1])) }
	for query, want := range map[string]int{
		"user=amy": 110, "user=am": 0, "via=mcp&action=file": 165, "action=file.delete": 165, "action=file.del": 0,
		"action=file&from=" + at(10): 320, "action=file&to=" + at(10): 10, "from=" + at(10) + "&to=" + at(20): 10,
		"user=bob&via=web&action=file.view&text=P0": len(slices.DeleteFunc(slices.Clone(byTime), func(e event) bool {
			return e.User != "bob" || e.Via != "web" || !strings.HasPrefix(e.Target, "p0")
		})),
	} {
		if n := len(all(query)); n != want {
			t.Errorf("%s: %d events, want %d", query, n, want)
		}
	}
	c.want(400, "GET", "/api/audit?from=yesterday", "")
}

func TestAuditSummary(t *testing.T) {
	c := setup(t)
	l := c.s.audit
	os.Remove(l.file)
	for i := range 300 {
		e := event{User: []string{"amy", "bob", "chi"}[i%3], Via: "web", IP: "10.0.0.1", Action: "file.view", Target: "a"}
		if i%10 == 0 {
			e.Action, e.Error = "file.move", "not found"
			e.To = "b"
		}
		l.add(e)
	}
	facet := func(r auditReply, name string) string { return fmt.Sprint(r.Facets[name]) }
	sum := func(r auditReply) (ok, failed int) {
		for i := range r.Chart.OK {
			ok, failed = ok+r.Chart.OK[i], failed+r.Chart.Failed[i]
		}
		return
	}
	r := c.audit("")
	if ok, failed := sum(r); r.Total != 300 || !r.More || ok != 270 || failed != 30 {
		t.Errorf("total %d, chart %d and %d", r.Total, ok, failed)
	}
	if s := facet(r, "result"); s != "[{ok 270} {failed 30}]" {
		t.Error(s)
	}
	// The choice narrows the other fields but not its own.
	r = c.audit("user=amy&user=bob&result=failed")
	if ok, failed := sum(r); r.Total != 20 || ok != 0 || failed != 20 {
		t.Errorf("total %d, chart %d and %d", r.Total, ok, failed)
	}
	for name, want := range map[string]string{
		"user": "[{amy 10} {bob 10} {chi 10}]", "result": "[{ok 180} {failed 20}]", "action": "[{file.move 20}]",
	} {
		if s := facet(r, name); s != want {
			t.Errorf("%s: %s", name, s)
		}
	}
	for query, want := range map[string]int{
		"not.user=amy": 200, "not.user=amy&not.user=bob": 100, "not.action=file": 0, "not.result=failed&user=amy": 90,
		"target=b": 30, "target=a": 300, "user=": 0, "ip=10.0.0.1&via=mcp": 0,
	} {
		if r := c.audit(query); r.Total != want {
			t.Errorf("%s: %d events, want %d", query, r.Total, want)
		}
	}
	if r := c.audit("after=" + url.QueryEscape(lastTime(r.Events))); r.Chart != nil || r.Facets != nil {
		t.Error("summary on a later page")
	}
}

func TestAuditChart(t *testing.T) {
	zone := 8 * time.Hour
	at := time.Date(2026, 5, 2, 10, 20, 0, 0, time.FixedZone("", int(zone.Seconds())))
	for _, x := range []struct {
		length, step time.Duration
		start        string
	}{
		{time.Minute, 5 * time.Second, "2026-05-02T10:20:00+08:00"},
		{time.Hour, 5 * time.Minute, "2026-05-02T10:20:00+08:00"},
		{24 * time.Hour, 30 * time.Minute, "2026-05-02T10:00:00+08:00"},
		{30 * 24 * time.Hour, 24 * time.Hour, "2026-05-02T00:00:00+08:00"},
		{100 * 365 * 24 * time.Hour, 0, ""},
	} {
		c := newChart(at, at.Add(x.length), zone)
		if len(c.OK) > auditBars+1 || c.Start+int64(len(c.OK))*c.Step < at.Add(x.length).UnixMilli() {
			t.Errorf("%v: %d bars", x.length, len(c.OK))
		}
		if start := time.UnixMilli(c.Start).In(at.Location()).Format(time.RFC3339); x.step != 0 && (c.Step != x.step.Milliseconds() || start != x.start) {
			t.Errorf("%v: step %v from %s", x.length, time.Duration(c.Step)*time.Millisecond, start)
		}
	}
}

func BenchmarkAuditFind(b *testing.B) {
	l := newAudit(b.TempDir())
	for i := range 400_000 { // fills all files
		l.add(event{User: "amy", Via: "web", IP: "192.168.1.20", Action: "file.download", Target: fmt.Sprintf("文件/專案/報告-%06d.pdf", i*7919%400_000)})
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := l.find(context.Background(), auditFilter{sort: "target"}); err != nil {
			b.Fatal(err)
		}
	}
}
