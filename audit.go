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

// auditFields are what events can be filtered by. All but the last are also
// counted by value.
var auditFields = []string{"result", "action", "user", "via", "ip", "target"}

const (
	fieldResult = iota
	fieldAction
	fieldUser
	fieldVia
	fieldIP
	fieldTarget
)

func (e *event) field(i int) string {
	switch i {
	case fieldResult:
		if e.Error != "" {
			return "failed"
		}
		return "ok"
	case fieldAction:
		return e.Action
	case fieldUser:
		return e.User
	case fieldVia:
		return e.Via
	case fieldIP:
		return e.IP
	}
	return e.Target
}

// auditChoice is what is wanted of one field.
type auditChoice struct {
	only []string // one of these; empty = any
	not  []string // none of these
}

// has reports whether one of the values is that of the event. An action is
// also found by its first part, and a moved file by its new path.
func (e *event) has(i int, values []string) bool {
	return slices.ContainsFunc(values, func(v string) bool {
		return e.field(i) == v || i == fieldTarget && v != "" && e.To == v ||
			i == fieldAction && strings.HasPrefix(e.Action, v+".")
	})
}

func (c *auditChoice) match(e *event, i int) bool {
	return (len(c.only) == 0 || e.has(i, c.only)) && (len(c.not) == 0 || !e.has(i, c.not))
}

// auditFilter chooses events. Empty fields match everything.
type auditFilter struct {
	fields   [fieldTarget + 1]auditChoice
	text     string // in the account, path or address
	from, to time.Time

	sort string // user, action, target or ip; anything else is by time
	desc bool

	// The last event of the page before: only what comes after it is found.
	// Its sort value is given too, as the event itself may be gone by then.
	after      time.Time
	afterValue string

	zone time.Duration // offset from UTC, so that a day in the chart is one there
}

// match reports whether the event is wanted. If a single field speaks against
// it, that is returned as well, otherwise -1.
func (f *auditFilter) match(e *event) (ok bool, against int) {
	if !f.from.IsZero() && e.Time.Before(f.from) || !f.to.IsZero() && !e.Time.Before(f.to) {
		return false, -1
	}
	if f.text != "" && !strings.Contains(strings.ToLower(e.User+"\n"+e.Target+"\n"+e.To+"\n"+e.IP), strings.ToLower(f.text)) {
		return false, -1
	}
	against = -1
	for i := range f.fields {
		if !f.fields[i].match(e, i) {
			if against >= 0 {
				return false, -1
			}
			against = i
		}
	}
	return against < 0, against
}

func (f *auditFilter) value(e *event) string {
	switch f.sort {
	case "user":
		return e.User
	case "action":
		return e.Action
	case "target":
		return e.Target
	case "ip":
		return e.IP
	}
	return ""
}

// compare orders events as they are shown. Among equal values the newest
// comes first.
func (f *auditFilter) compare(a, b *event) int { return f.compareValue(a, f.value(b), b.Time) }

func (f *auditFilter) compareValue(a *event, value string, at time.Time) int {
	if f.sort == "user" || f.sort == "action" || f.sort == "target" || f.sort == "ip" {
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

type valueCount struct {
	Value string `json:"value"`
	Count int    `json:"count"`
}

type auditResult struct {
	Events []event `json:"events"`
	More   bool    `json:"more"`

	// These describe all events found. They come with the first page only.
	Total int `json:"total"`
	// Facets has the most frequent values of each field. What is chosen in a
	// field does not narrow its own values, so that others can be added.
	Facets map[string][]valueCount `json:"facets,omitempty"`
	Chart  *auditChart             `json:"chart,omitempty"`
}

// auditChart counts events over time.
type auditChart struct {
	Start  int64 `json:"start"` // Unix milliseconds
	Step   int64 `json:"step"`  // milliseconds
	OK     []int `json:"ok"`
	Failed []int `json:"failed"`
}

const (
	auditBars   = 60 // most in a chart
	auditValues = 50 // most of a field
)

func newChart(from, to time.Time, zone time.Duration) *auditChart {
	const day = 24 * time.Hour
	step := time.Second
	for _, s := range []time.Duration{5 * time.Second, 15 * time.Second, time.Minute, 5 * time.Minute, 15 * time.Minute,
		30 * time.Minute, time.Hour, 3 * time.Hour, 6 * time.Hour, 12 * time.Hour, day, 2 * day, 7 * day} {
		if to.Sub(from) > (auditBars-1)*step {
			step = s
		}
	}
	for to.Sub(from) > (auditBars-1)*step {
		step *= 2
	}
	ms, off := step.Milliseconds(), zone.Milliseconds()
	local := from.UnixMilli() + off
	start := local - (local%ms+ms)%ms - off
	n := max((to.UnixMilli()-start+ms-1)/ms, 1)
	return &auditChart{Start: start, Step: ms, OK: make([]int, n), Failed: make([]int, n)}
}

func (c *auditChart) add(e *event) {
	i := (e.Time.UnixMilli() - c.Start) / c.Step
	if i < 0 || i >= int64(len(c.OK)) {
		return // only if the clock was changed
	}
	if e.Error != "" {
		c.Failed[i]++
	} else {
		c.OK[i]++
	}
}

// open returns the files of the log, newest first. They are opened together,
// as the names change when a new file is started.
func (l *audit) open() (files []*os.File, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := 0; i <= auditKeep; i++ {
		f, err := os.Open(l.name(i))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			closeAll(files)
			return nil, err
		}
		files = append(files, f)
	}
	return files, nil
}

func closeAll(files []*os.File) {
	for _, f := range files {
		f.Close()
	}
}

// oldest returns the time of the first event in the log.
func oldest(files []*os.File) time.Time {
	var e event
	if len(files) > 0 {
		f := files[len(files)-1]
		json.NewDecoder(io.NewSectionReader(f, 0, 1<<20)).Decode(&e)
	}
	return e.Time
}

// find returns a page of events, and for the first page a summary of all. It
// reads the whole log but holds only the page: the most there can be, 60 MB,
// takes less than a second.
func (l *audit) find(ctx context.Context, filter auditFilter) (*auditResult, error) {
	res := &auditResult{Events: []event{}}
	if l.file == "" {
		return res, nil
	}
	files, err := l.open()
	if err != nil {
		return nil, err
	}
	defer closeAll(files)

	first := filter.after.IsZero()
	var counts [fieldTarget]map[string]int
	if first {
		for i := range counts {
			counts[i] = map[string]int{}
		}
		from, to := filter.from, filter.to
		if from.IsZero() {
			from = oldest(files)
		}
		if to.IsZero() {
			to = time.Now().Add(time.Second)
		}
		if !from.IsZero() && from.Before(to) {
			res.Chart = newChart(from, to, filter.zone)
		}
	}
	visit := func(e *event) {
		ok, against := filter.match(e)
		if first && (ok || against >= 0) {
			for i := range counts {
				if ok || against == i {
					counts[i][e.field(i)]++
				}
			}
		}
		if !ok || !first && filter.compareValue(e, filter.afterValue, filter.after) <= 0 {
			return
		}
		res.Total++
		if res.Chart != nil {
			res.Chart.add(e)
		}
		i, _ := slices.BinarySearchFunc(res.Events, e, func(a event, b *event) int { return filter.compare(&a, b) })
		if i < auditPage {
			res.Events = slices.Insert(res.Events, i, *e)
		}
		if res.Total > auditPage {
			res.Events, res.More = res.Events[:auditPage], true
		}
	}
	for _, f := range files {
		err := linesBackward(f, func(line []byte) bool {
			var e event
			if json.Unmarshal(line, &e) == nil {
				visit(&e)
			}
			return ctx.Err() == nil
		})
		if err = errors.Join(err, ctx.Err()); err != nil {
			return nil, err
		}
	}
	if first {
		res.Facets = map[string][]valueCount{}
		for i, values := range counts {
			list := []valueCount{}
			for v, n := range values {
				list = append(list, valueCount{v, n})
			}
			slices.SortFunc(list, func(a, b valueCount) int {
				return cmp.Or(cmp.Compare(b.Count, a.Count), strings.Compare(a.Value, b.Value))
			})
			res.Facets[auditFields[i]] = list[:min(len(list), auditValues)]
		}
	}
	return res, nil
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

// auditList takes a field's name for each value wanted and "not." with the
// name for each one not wanted.
func (s *server) auditList(w http.ResponseWriter, r *http.Request, _ *access) {
	q := r.URL.Query()
	f := auditFilter{
		text: q.Get("text"), sort: q.Get("sort"), desc: q.Get("order") != "asc", afterValue: q.Get("afterValue"),
	}
	for i, name := range auditFields {
		f.fields[i] = auditChoice{only: q[name], not: q["not."+name]}
	}
	for key, t := range map[string]*time.Time{"from": &f.from, "to": &f.to, "after": &f.after} {
		if v := q.Get(key); v != "" {
			var err error
			if *t, err = time.Parse(time.RFC3339Nano, v); err != nil {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
		}
	}
	if minutes, err := strconv.Atoi(q.Get("zone")); err == nil && max(minutes, -minutes) <= 24*60 {
		f.zone = time.Duration(minutes) * time.Minute
	}
	res, err := s.audit.find(r.Context(), f)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, res)
}
