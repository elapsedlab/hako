package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"time"
)

//go:embed web
var webFS embed.FS

// version is shown on the login page and reported to MCP clients.
const version = "0.2.0"

const (
	cookieName = "hako_session"
	sessionTTL = 7 * 24 * time.Hour
)

// Types a browser may show directly. None of them can run scripts; everything
// else (HTML and SVG included) is sent as a download.
var inlineTypes = map[string]string{
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png",
	".gif": "image/gif", ".webp": "image/webp", ".avif": "image/avif",
	".mp4": "video/mp4", ".webm": "video/webm",
	".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".ogg": "audio/ogg",
	".wav": "audio/wav", ".flac": "audio/flac",
	".pdf": "application/pdf",
	".txt": "text/plain", ".md": "text/plain", ".log": "text/plain",
	".csv": "text/plain", ".json": "text/plain", ".yaml": "text/plain",
	".yml": "text/plain", ".toml": "text/plain", ".ini": "text/plain",
	".conf": "text/plain", ".go": "text/plain", ".py": "text/plain",
	".js": "text/plain", ".ts": "text/plain", ".css": "text/plain",
	".sh": "text/plain",
}

type session struct {
	name    string
	hash    []byte // the account's hash at login; a reset ends the session
	expires time.Time
}

type server struct {
	root     *os.Root
	accounts *accounts
	readOnly bool          // for everyone, HAKO_READONLY
	secure   bool          // mark the cookie Secure
	attempts chan struct{} // limits concurrent logins
	failWait time.Duration

	mu       sync.Mutex
	sessions map[[32]byte]session // by hash of token

	usageMu sync.Mutex
	usages  map[string]usage // by account folder

	backupMu sync.Mutex
	schedule *schedule // nil = no automatic backups
	audit    *audit
	restorer *restorer
}

// newServer keeps the audit log in the folder state.
func newServer(root *os.Root, acc *accounts, state string) *server {
	return &server{
		root:     root,
		accounts: acc,
		attempts: make(chan struct{}, 4),
		failWait: time.Second,
		sessions: map[[32]byte]session{},
		usages:   map[string]usage{},
		audit:    newAudit(state),
		restorer: newRestorer(root, acc, state),
	}
}

// access is an authenticated request's account and its files.
type access struct {
	account
	admin bool
	store *store
}

type handler func(http.ResponseWriter, *http.Request, *access)

func (s *server) handler() http.Handler {
	web, err := fs.Sub(webFS, "web")
	if err != nil {
		panic(err)
	}
	index, err := fs.ReadFile(web, "index.html")
	if err != nil {
		panic(err)
	}
	index = bytes.ReplaceAll(index, []byte("{{version}}"), []byte(version))
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(web))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(index)
	})
	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("POST /api/logout", s.auth(s.logout))
	mux.HandleFunc("GET /api/list", s.auth(s.list))
	mux.HandleFunc("GET /api/folders", s.auth(s.folders))
	mux.HandleFunc("GET /api/search", s.auth(s.search))
	mux.HandleFunc("GET /api/storage", s.auth(s.storage))
	mux.HandleFunc("GET /api/file", s.auth(s.download))
	mux.HandleFunc("PUT /api/file", s.auth(func(w http.ResponseWriter, r *http.Request, a *access) {
		reply(w, http.StatusCreated, s.writeFile(r, a, query(r, "path"), uploadBody{r.Body}, query(r, "overwrite") == "1"))
	}))
	mux.HandleFunc("DELETE /api/file", s.auth(func(w http.ResponseWriter, r *http.Request, a *access) {
		reply(w, http.StatusNoContent, s.removeFile(r, a, query(r, "path")))
	}))
	mux.HandleFunc("POST /api/mkdir", s.auth(func(w http.ResponseWriter, r *http.Request, a *access) {
		reply(w, http.StatusCreated, s.makeFolder(r, a, query(r, "path")))
	}))
	mux.HandleFunc("POST /api/move", s.auth(func(w http.ResponseWriter, r *http.Request, a *access) {
		reply(w, http.StatusNoContent, s.moveFile(r, a, query(r, "from"), query(r, "to")))
	}))

	mux.HandleFunc("GET /api/accounts", s.auth(adminOnly(s.accountList)))
	mux.HandleFunc("POST /api/accounts", s.auth(adminOnly(settled(s.accountCreate))))
	mux.HandleFunc("PATCH /api/accounts", s.auth(adminOnly(settled(s.accountUpdate))))
	mux.HandleFunc("DELETE /api/accounts", s.auth(adminOnly(settled(s.accountDelete))))
	mux.HandleFunc("POST /api/accounts/reset", s.auth(adminOnly(settled(s.accountReset))))

	mux.HandleFunc("GET /api/backup", s.auth(adminOnly(s.backupStatus)))
	mux.HandleFunc("POST /api/backup", s.auth(adminOnly(s.backup)))
	mux.HandleFunc("POST /api/backup/restore", s.auth(adminOnly(s.backupRestore)))
	mux.HandleFunc("POST /api/backup/undo", s.auth(adminOnly(s.backupUndo)))
	mux.HandleFunc("POST /api/backup/discard", s.auth(adminOnly(s.backupDiscard)))
	mux.HandleFunc("GET /api/audit", s.auth(adminOnly(s.auditList)))

	mux.HandleFunc("POST /mcp", s.auth(s.mcp))
	mux.HandleFunc("GET /mcp", func(w http.ResponseWriter, _ *http.Request) { // no event stream
		w.Header().Set("Allow", "POST")
		http.Error(w, "use POST", http.StatusMethodNotAllowed)
	})

	secured := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; "+
			"img-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		mux.ServeHTTP(w, r)
	})
	return http.NewCrossOriginProtection().Handler(secured)
}

// uploadBody tells an upload that was cancelled or cut off from a disk error.
type uploadBody struct{ io.Reader }

func (b uploadBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err != nil && err != io.EOF {
		err = errCutOff
	}
	return n, err
}

func query(r *http.Request, key string) string { return r.URL.Query().Get(key) }

// --- errors ---

var (
	errBinary = errors.New("not a text file")
	errCutOff = errors.New("upload cancelled or cut off")
)

func status(err error) int {
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, errNoAccount):
		return http.StatusNotFound
	case errors.Is(err, fs.ErrExist), errors.Is(err, errDuplicate):
		return http.StatusConflict
	case errors.Is(err, errRestored), errors.Is(err, errBusy), errors.Is(err, errKept), errors.Is(err, errHalf):
		return http.StatusLocked
	case errors.Is(err, fs.ErrPermission), errors.Is(err, errRO),
		strings.Contains(err.Error(), "escapes from parent"): // os.Root has no exported error
		return http.StatusForbidden
	case errors.Is(err, errIsRoot), errors.Is(err, errBadMove), errors.Is(err, errNotDir), errors.Is(err, errNotFile),
		errors.Is(err, errBinary), errors.Is(err, errOldWord), errors.Is(err, errBadWord), errors.Is(err, errBigInput),
		errors.Is(err, errBadPDF), errors.Is(err, errLocked), errors.Is(err, errNoText),
		errors.Is(err, errBadName), errors.Is(err, errBadPassword),
		errors.Is(err, errBadPassphrase), errors.Is(err, errCutOff):
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

// message is what a client gets to see. System errors go to the log only.
func message(err error) string {
	if status(err) == http.StatusInternalServerError {
		log.Print(err)
	}
	return publicMessage(err)
}

func publicMessage(err error) string {
	switch status(err) {
	case http.StatusBadRequest, http.StatusLocked:
		return err.Error()
	case http.StatusNotFound:
		return "not found"
	case http.StatusConflict:
		return "already exists"
	case http.StatusForbidden:
		if errors.Is(err, errRO) {
			return err.Error()
		}
		return "permission denied"
	}
	return "operation failed"
}

func fail(w http.ResponseWriter, err error) { http.Error(w, message(err), status(err)) }

func reply(w http.ResponseWriter, code int, err error) {
	if err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(code)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(v); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return false
	}
	return true
}

// --- sessions ---

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	// A wrong password holds its slot for failWait, which caps guessing at
	// cap(attempts)/failWait no matter how many addresses it comes from.
	select {
	case s.attempts <- struct{}{}:
		defer func() { <-s.attempts }()
	default:
		http.Error(w, "too many attempts", http.StatusTooManyRequests)
		return
	}
	var in struct{ User, Password string }
	if !readJSON(w, r, &in) {
		return
	}
	acc, ok := s.accounts.login(in.User, in.Password)
	if !ok {
		log.Printf("failed login as %q from %s", in.User, r.RemoteAddr)
		s.audit.addFailure(event{User: in.User, Via: "web", IP: clientIP(r), Action: "session.login", Error: "wrong account or password"})
		time.Sleep(s.failWait)
		http.Error(w, "wrong account or password", http.StatusUnauthorized)
		return
	}

	token := rand.Text()
	now := time.Now()
	s.mu.Lock()
	for k, v := range s.sessions {
		if now.After(v.expires) {
			delete(s.sessions, k)
		}
	}
	s.sessions[sha256.Sum256([]byte(token))] = session{acc.Name, acc.Hash, now.Add(sessionTTL)}
	s.mu.Unlock()
	s.record(r, &access{account: acc}, "session.login", "", nil)
	s.setCookie(w, r, token, int(sessionTTL.Seconds()))
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) logout(w http.ResponseWriter, r *http.Request, a *access) {
	if c, err := r.Cookie(cookieName); err == nil {
		s.mu.Lock()
		delete(s.sessions, sha256.Sum256([]byte(c.Value)))
		s.mu.Unlock()
	}
	s.record(r, a, "session.logout", "", nil)
	s.setCookie(w, r, "", -1)
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) setCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
		Secure: s.secure || r.TLS != nil,
	})
}

// identify finds the account behind a service token or a session cookie.
func (s *server) identify(r *http.Request) (account, bool) {
	if h := r.Header.Get("Authorization"); h != "" {
		scheme, token, _ := strings.Cut(h, " ")
		if !strings.EqualFold(scheme, "Bearer") {
			return account{}, false
		}
		return s.accounts.byToken(strings.TrimSpace(token))
	}
	c, err := r.Cookie(cookieName)
	if err != nil {
		return account{}, false
	}
	s.mu.Lock()
	ses, ok := s.sessions[sha256.Sum256([]byte(c.Value))]
	s.mu.Unlock()
	if !ok || time.Now().After(ses.expires) {
		return account{}, false
	}
	acc, ok := s.accounts.get(ses.name)
	return acc, ok && bytes.Equal(acc.Hash, ses.hash)
}

func (s *server) auth(next handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// The account, its folder and the generation must belong together.
		current := &s.restorer.current
		current.RLock()
		acc, ok := s.identify(r)
		var root *os.Root
		var err error
		if ok {
			root, err = s.root.OpenRoot(clean(acc.Home))
		}
		generation := current.generation
		current.RUnlock()
		if !ok {
			if r.Header.Get("Authorization") != "" {
				via := "api"
				if r.URL.Path == "/mcp" {
					via = "mcp"
				}
				s.audit.addFailure(event{Via: via, IP: clientIP(r), Action: "session.token", Error: "wrong token"})
			}
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "login required", http.StatusUnauthorized)
			return
		}
		if err != nil {
			log.Printf("folder of account %s: %v", acc.Name, err)
			http.Error(w, "the folder of this account is not available", http.StatusForbidden)
			return
		}
		defer root.Close()
		w.Header().Set("Cache-Control", "private, no-cache")
		next(w, r, &access{
			account: acc,
			admin:   acc.Name == adminName,
			store: &store{root: root, top: clean(acc.Home) == ".", readOnly: acc.ReadOnly || s.readOnly,
				current: current, generation: generation},
		})
	}
}

func adminOnly(next handler) handler {
	return func(w http.ResponseWriter, r *http.Request, a *access) {
		if !a.admin {
			http.Error(w, "admin only", http.StatusForbidden)
			return
		}
		next(w, r, a)
	}
}

// settled keeps a restore from replacing the accounts while they are changed.
func settled(next handler) handler {
	return func(w http.ResponseWriter, r *http.Request, a *access) {
		if err := a.store.change(func() error { next(w, r, a); return nil }); err != nil {
			fail(w, err)
		}
	}
}

// --- files ---

func (s *server) list(w http.ResponseWriter, r *http.Request, a *access) {
	entries, err := a.store.list(query(r, "path"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, map[string]any{
		"user": a.Name, "admin": a.admin, "readOnly": a.store.readOnly, "entries": entries,
	})
}

func (s *server) folders(w http.ResponseWriter, r *http.Request, a *access) {
	folders, err := a.store.folders(query(r, "path"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, folders)
}

// maxMatches is how many search results the web page gets.
const maxMatches = 500

func (s *server) search(w http.ResponseWriter, r *http.Request, a *access) {
	found, more, err := a.store.search(r.Context(), query(r, "path"), query(r, "q"), maxMatches)
	if err != nil {
		if r.Context().Err() == nil { // else the page has already asked for something newer
			fail(w, err)
		}
		return
	}
	writeJSON(w, map[string]any{"entries": found, "more": more})
}

func (s *server) storage(w http.ResponseWriter, r *http.Request, a *access) {
	u, err := s.usage(r.Context(), a)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, u)
}

func (s *server) download(w http.ResponseWriter, r *http.Request, a *access) {
	p := clean(query(r, "path"))
	f, info, err := a.store.open(p)
	ctype, inline := inlineTypes[strings.ToLower(path.Ext(p))]
	inline = inline && query(r, "dl") == ""
	action := "file.download"
	if inline {
		action = "file.view"
	}
	s.audit.addRead(newEvent(r, a, action, a.fullPath(p), err), r.Header.Get("Range") != "")
	if err != nil {
		fail(w, err)
		return
	}
	defer f.Close()

	h := w.Header()
	if inline {
		if ctype == "text/plain" {
			ctype += "; charset=utf-8"
		}
		h.Del("Content-Security-Policy") // would break the built-in media and PDF viewers
		h.Set("Content-Type", ctype)
		h.Set("Content-Disposition", "inline")
	} else {
		h.Set("Content-Type", "application/octet-stream")
		cd := mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(p)})
		if cd == "" {
			cd = "attachment"
		}
		h.Set("Content-Disposition", cd)
	}
	http.ServeContent(w, r, "", info.ModTime(), f)
}

// --- accounts ---

type accountView struct {
	Name     string `json:"name"`
	Service  bool   `json:"service"`
	ReadOnly bool   `json:"readOnly"`
	Home     string `json:"home"`
	Password string `json:"password,omitempty"` // input only
}

func (s *server) accountList(w http.ResponseWriter, _ *http.Request, _ *access) {
	views := []accountView{}
	for _, a := range s.accounts.all() {
		views = append(views, accountView{Name: a.Name, Service: a.Service, ReadOnly: a.ReadOnly, Home: a.Home})
	}
	writeJSON(w, views)
}

func (s *server) accountCreate(w http.ResponseWriter, r *http.Request, a *access) {
	var in accountView
	if !readJSON(w, r, &in) {
		return
	}
	// Check first, so that a refused account leaves no folder behind.
	if !validName(in.Name) {
		fail(w, errBadName)
		return
	}
	if _, ok := s.accounts.get(in.Name); ok {
		fail(w, errDuplicate)
		return
	}
	home := clean(in.Home)
	if isRestoreDir(home) {
		fail(w, fs.ErrPermission)
		return
	}
	if err := s.root.MkdirAll(home, 0o755); err != nil {
		fail(w, err)
		return
	}
	token, err := s.accounts.create(
		account{Name: in.Name, Service: in.Service, ReadOnly: in.ReadOnly, Home: home}, in.Password)
	s.record(r, a, "account.create", in.Name, err)
	if err != nil {
		fail(w, err)
		return
	}
	log.Printf("%s created account %s", a.Name, in.Name)
	writeJSON(w, map[string]string{"token": token})
}

func (s *server) accountUpdate(w http.ResponseWriter, r *http.Request, a *access) {
	var in struct{ ReadOnly bool }
	if !readJSON(w, r, &in) {
		return
	}
	name := query(r, "name")
	err := s.accounts.update(name, func(o *account) { o.ReadOnly = in.ReadOnly })
	if err == nil {
		log.Printf("%s set account %s read-only=%t", a.Name, name, in.ReadOnly)
	}
	action := "account.writable"
	if in.ReadOnly {
		action = "account.readonly"
	}
	s.record(r, a, action, name, err)
	reply(w, http.StatusNoContent, err)
}

func (s *server) accountReset(w http.ResponseWriter, r *http.Request, a *access) {
	var in struct{ Password string }
	if !readJSON(w, r, &in) {
		return
	}
	name := query(r, "name")
	token, err := s.accounts.reset(name, in.Password)
	s.record(r, a, "account.reset", name, err)
	if err != nil {
		fail(w, err)
		return
	}
	log.Printf("%s reset the credentials of account %s", a.Name, name)
	writeJSON(w, map[string]string{"token": token})
}

func (s *server) accountDelete(w http.ResponseWriter, r *http.Request, a *access) {
	name := query(r, "name")
	err := s.accounts.remove(name)
	s.record(r, a, "account.delete", name, err)
	if err == nil {
		log.Printf("%s deleted account %s", a.Name, name)
	}
	reply(w, http.StatusNoContent, err)
}
