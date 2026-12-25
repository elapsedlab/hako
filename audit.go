package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The audit log records who did what, one JSON object per line, in
// audit.jsonl next to the accounts. No account can reach it through hako.

const (
	auditKeep     = 5 // older files kept: audit.jsonl.1 to .5
	auditPage     = 100
	auditMaxField = 4096
	auditBurst    = 10 // failed logins written out per minute; the rest are counted
	auditSameRead = 10 * time.Minute
)

// auditMaxSize is the size at which a new file is started. Tests lower it.
var auditMaxSize int64 = 10 << 20

type event struct {
	Time   time.Time `json:"time"` // unique, and so also the event's id
	User   string    `json:"user,omitempty"`
	Via    string    `json:"via"` // web, api, mcp, command or system
	IP     string    `json:"ip,omitempty"`
	Action string    `json:"action"`
	Target string    `json:"target,omitempty"` // a path from the top folder, or an account
	To     string    `json:"to,omitempty"`
	Error  string    `json:"error,omitempty"` // "" = it worked
	Count  int       `json:"count,omitempty"` // stands for this many events
}

type burst struct{ written, dropped int }

type audit struct {
	file string // "" = off

	mu     sync.Mutex
	last   time.Time
	bursts map[string]*burst    // by action
	reads  map[string]time.Time // files being read in parts
}

func newAudit(dir string) *audit {
	l := &audit{bursts: map[string]*burst{}, reads: map[string]time.Time{}}
	if dir != "" {
		l.file = filepath.Join(dir, "audit.jsonl")
	}
	return l
}

func (l *audit) add(e event) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.write(e)
}

// addFailure is for failures anyone can cause without an account. It limits
// how much they write, so that they cannot push out the rest of the log.
func (l *audit) addFailure(e event) {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.bursts[e.Action]
	if b == nil {
		b = &burst{}
		l.bursts[e.Action] = b
		time.AfterFunc(time.Minute, func() { l.endBurst(e.Action) })
	}
	if b.written == auditBurst {
		b.dropped++
		return
	}
	b.written++
	l.write(e)
}

func (l *audit) endBurst(action string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.bursts[action]
	delete(l.bursts, action)
	if b != nil && b.dropped > 0 {
		l.write(event{Via: "system", Action: action, Error: "more failures", Count: b.dropped})
	}
}

// addRead records reading a file. Players and MCP clients read one file in
// many parts, which count as one read.
func (l *audit) addRead(e event, part bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	for k, at := range l.reads {
		if now.Sub(at) > auditSameRead {
			delete(l.reads, k)
		}
	}
	key := strings.Join([]string{e.User, e.Via, e.IP, e.Action, e.Target, e.Error}, "\x00")
	_, seen := l.reads[key]
	l.reads[key] = now
	if !part || !seen {
		l.write(e)
	}
}

// write must be called with mu held. A failure must not stop the file
// operation that is recorded, which has already happened; it goes to the
// server's log.
func (l *audit) write(e event) {
	if l.file == "" {
		return
	}
	e.Time = time.Now().UTC()
	if !e.Time.After(l.last) {
		e.Time = l.last.Add(1)
	}
	l.last = e.Time
	for _, s := range []*string{&e.User, &e.Target, &e.To, &e.Error} {
		if len(*s) > auditMaxField {
			*s = strings.ToValidUTF8((*s)[:auditMaxField], "") + "…"
		}
	}
	if err := l.append(e); err != nil {
		log.Printf("audit log: %v; event lost: %s", err, toJSON(e))
	}
}

func (l *audit) append(e event) error {
	if info, err := os.Stat(l.file); err == nil && info.Size() >= auditMaxSize {
		for i := auditKeep; i > 0; i-- {
			if err := os.Rename(l.name(i-1), l.name(i)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	f, err := os.OpenFile(l.file, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(toJSON(e) + "\n") // one write, as commands append too
	return errors.Join(err, f.Close())
}

func (l *audit) name(i int) string {
	if i == 0 {
		return l.file
	}
	return l.file + "." + strconv.Itoa(i)
}

// auditFilter chooses events. Empty fields match everything.
type auditFilter struct {
	kind     string // an action, or its first part
	user     string
	via      string
	text     string // in the account, path or address
	from, to time.Time
	failed   bool

	sort string // user, action or target; anything else is by time
	desc bool

	// The last event of the page before: only what comes after it is found.
	// Its sort value is given too, as the event itself may be gone by then.
	after      time.Time
	afterValue string
}

func (f *auditFilter) match(e *event) bool {
	switch {
	case f.kind != "" && e.Action != f.kind && !strings.HasPrefix(e.Action, f.kind+"."),
		f.user != "" && e.User != f.user,
		f.via != "" && e.Via != f.via,
		f.failed && e.Error == "",
		!f.from.IsZero() && e.Time.Before(f.from),
		!f.to.IsZero() && !e.Time.Before(f.to):
		return false
	}
	return f.text == "" || strings.Contains(strings.ToLower(e.User+"\n"+e.Target+"\n"+e.To+"\n"+e.IP), strings.ToLower(f.text))
}

func (f *auditFilter) value(e *event) string {
	switch f.sort {
	case "user":
		return e.User
	case "action":
		return e.Action
	case "target":
		return e.Target
	}
	return ""
}

// compare orders events as they are shown. Among equal values the newest
// comes first.
func (f *auditFilter) compare(a, b *event) int { return f.compareValue(a, f.value(b), b.Time) }

func (f *auditFilter) compareValue(a *event, value string, at time.Time) int {
	switch f.sort {
	case "user", "action", "target":
		c := strings.Compare(f.value(a), value)
		if f.desc {
			c = -c
		}
		return cmp.Or(c, at.Compare(a.Time))
	}
	if f.desc {
		return at.Compare(a.Time)
	}
	return a.Time.Compare(at)
}

// find returns a page of events and whether there are more. It reads the
// whole log but holds only the page: the most there can be, 60 MB, takes about half a second.
func (l *audit) find(ctx context.Context, filter auditFilter) (page []event, more bool, err error) {
	page = []event{}
	if l.file == "" {
		return
	}
	// Open all files at once: the names change when a new file is started.
	var files []*os.File
	l.mu.Lock()
	for i := 0; i <= auditKeep; i++ {
		f, err := os.Open(l.name(i))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			l.mu.Unlock()
			return nil, false, err
		}
		defer f.Close()
		files = append(files, f)
	}
	l.mu.Unlock()

	for _, f := range files {
		err := linesBackward(f, func(line []byte) bool {
			var e event
			if ctx.Err() != nil || json.Unmarshal(line, &e) != nil {
				return ctx.Err() == nil
			}
			if !filter.match(&e) || !filter.after.IsZero() && filter.compareValue(&e, filter.afterValue, filter.after) <= 0 {
				return true
			}
			i, _ := slices.BinarySearchFunc(page, &e, func(a event, b *event) int { return filter.compare(&a, b) })
			if i == auditPage {
				more = true
				return true
			}
			page = slices.Insert(page, i, e)
			if len(page) > auditPage {
				page, more = page[:auditPage], true
			}
			return true
		})
		if err = errors.Join(err, ctx.Err()); err != nil {
			return nil, false, err
		}
	}
	return page, more, nil
}

// linesBackward calls yield for every line, last one first, until it returns
// false. It holds only a small part of the file in memory.
func linesBackward(f *os.File, yield func([]byte) bool) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	var rest []byte // start of a line whose beginning is not read yet
	for end := info.Size(); end > 0; {
		n := min(end, 64<<10)
		block := make([]byte, n, int(n)+len(rest))
		if _, err := f.ReadAt(block, end-n); err != nil && err != io.EOF {
			return err
		}
		end -= n
		block = append(block, rest...)
		for {
			i := bytes.LastIndexByte(block, '\n')
			if i < 0 {
				break
			}
			if line := block[i+1:]; len(line) > 0 && !yield(line) {
				return nil
			}
			block = block[:i]
		}
		rest = block
	}
	if len(rest) > 0 {
		yield(rest)
	}
	return nil
}

// --- recording requests ---

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// newEvent describes something an account did. err is its result.
func newEvent(r *http.Request, a *access, action, target string, err error) event {
	e := event{User: a.Name, Via: "web", IP: clientIP(r), Action: action, Target: target}
	if r.URL.Path == "/mcp" {
		e.Via = "mcp"
	} else if a.Service {
		e.Via = "api"
	}
	if err != nil {
		e.Error = publicMessage(err)
	}
	return e
}

func (s *server) record(r *http.Request, a *access, action, target string, err error) {
	s.audit.add(newEvent(r, a, action, target, err))
}

// fullPath turns a path as an account sees it into one from the top folder.
func (a *access) fullPath(p string) string { return clean(a.Home + "/" + clean(p)) }

// The operations below are what the web API and MCP share.

func (s *server) writeFile(r *http.Request, a *access, p string, src io.Reader, overwrite bool) error {
	action := "file.upload"
	if overwrite {
		if _, err := a.store.root.Stat(clean(p)); err == nil {
			action = "file.overwrite"
		}
	}
	err := a.store.write(p, src, overwrite)
	s.record(r, a, action, a.fullPath(p), err)
	return err
}

func (s *server) makeFolder(r *http.Request, a *access, p string) error {
	err := a.store.mkdir(p)
	s.record(r, a, "file.mkdir", a.fullPath(p), err)
	return err
}

func (s *server) moveFile(r *http.Request, a *access, from, to string) error {
	err := a.store.move(from, to)
	e := newEvent(r, a, "file.move", a.fullPath(from), err)
	e.To = a.fullPath(to)
	s.audit.add(e)
	return err
}

func (s *server) removeFile(r *http.Request, a *access, p string) error {
	err := a.store.remove(p)
	s.record(r, a, "file.delete", a.fullPath(p), err)
	return err
}

func (s *server) auditList(w http.ResponseWriter, r *http.Request, _ *access) {
	f := auditFilter{
		kind: query(r, "kind"), user: query(r, "user"), via: query(r, "via"), text: query(r, "text"),
		failed: query(r, "failed") == "1",
		sort:   query(r, "sort"), desc: query(r, "order") != "asc", afterValue: query(r, "afterValue"),
	}
	for key, t := range map[string]*time.Time{"from": &f.from, "to": &f.to, "after": &f.after} {
		if v := query(r, key); v != "" {
			var err error
			if *t, err = time.Parse(time.RFC3339Nano, v); err != nil {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
		}
	}
	events, more, err := s.audit.find(r.Context(), f)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, map[string]any{"events": events, "more": more})
}
