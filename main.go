// hako is a tiny single-user web file manager.
//
// All file access goes through os.Root, so neither ".." nor symlinks can
// reach anything outside the served directory.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"os"
	"os/signal"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed web
var webFS embed.FS

const (
	cookieName  = "hako_session"
	sessionTTL  = 7 * 24 * time.Hour
	minPassword = 8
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

type server struct {
	root     *os.Root
	password [32]byte
	readOnly bool
	secure   bool          // mark the cookie Secure
	attempts chan struct{} // limits concurrent logins
	failWait time.Duration

	mu       sync.Mutex
	sessions map[[32]byte]time.Time // hash of token -> expiry
}

func newServer(root *os.Root, password string) *server {
	return &server{
		root:     root,
		password: sha256.Sum256([]byte(password)),
		attempts: make(chan struct{}, 4),
		failWait: time.Second,
		sessions: map[[32]byte]time.Time{},
	}
}

func (s *server) handler() http.Handler {
	web, err := fs.Sub(webFS, "web")
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(web))
	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("POST /api/logout", s.auth(s.logout))
	mux.HandleFunc("GET /api/list", s.auth(s.list))
	mux.HandleFunc("GET /api/file", s.auth(s.download))
	mux.HandleFunc("PUT /api/file", s.auth(s.write(s.upload)))
	mux.HandleFunc("DELETE /api/file", s.auth(s.write(s.remove)))
	mux.HandleFunc("POST /api/mkdir", s.auth(s.write(s.mkdir)))
	mux.HandleFunc("POST /api/move", s.auth(s.write(s.move)))

	secured := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; "+
			"img-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		mux.ServeHTTP(w, r)
	})
	return http.NewCrossOriginProtection().Handler(secured)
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
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	got := sha256.Sum256(body)
	if subtle.ConstantTimeCompare(got[:], s.password[:]) != 1 {
		log.Printf("failed login from %s", r.RemoteAddr)
		time.Sleep(s.failWait)
		http.Error(w, "wrong password", http.StatusUnauthorized)
		return
	}

	token := rand.Text()
	now := time.Now()
	s.mu.Lock()
	for k, exp := range s.sessions {
		if now.After(exp) {
			delete(s.sessions, k)
		}
	}
	s.sessions[sha256.Sum256([]byte(token))] = now.Add(sessionTTL)
	s.mu.Unlock()
	s.setCookie(w, r, token, int(sessionTTL.Seconds()))
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		s.mu.Lock()
		delete(s.sessions, sha256.Sum256([]byte(c.Value)))
		s.mu.Unlock()
	}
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

func (s *server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie(cookieName); err == nil {
			s.mu.Lock()
			exp, ok := s.sessions[sha256.Sum256([]byte(c.Value))]
			s.mu.Unlock()
			if ok && time.Now().Before(exp) {
				w.Header().Set("Cache-Control", "private, no-cache")
				next(w, r)
				return
			}
		}
		http.Error(w, "login required", http.StatusUnauthorized)
	}
}

func (s *server) write(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.readOnly {
			http.Error(w, "read-only", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// --- files ---

// param returns a query parameter as a path relative to the root ("." = root).
func param(r *http.Request, key string) string {
	if p := path.Clean("/" + r.URL.Query().Get(key))[1:]; p != "" {
		return p
	}
	return "."
}

func fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		http.Error(w, "not found", http.StatusNotFound)
	case errors.Is(err, fs.ErrExist):
		http.Error(w, "already exists", http.StatusConflict)
	case errors.Is(err, fs.ErrPermission), strings.Contains(err.Error(), "escapes from parent"):
		http.Error(w, "permission denied", http.StatusForbidden)
	default:
		log.Print(err)
		http.Error(w, "operation failed", http.StatusInternalServerError)
	}
}

type entry struct {
	Name  string `json:"name"`
	Dir   bool   `json:"dir"`
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"`
}

func (s *server) list(w http.ResponseWriter, r *http.Request) {
	p := param(r, "path")
	info, err := s.root.Stat(p)
	if err != nil {
		fail(w, err)
		return
	}
	if !info.IsDir() {
		http.Error(w, "not a directory", http.StatusBadRequest)
		return
	}
	d, err := s.root.Open(p)
	if err != nil {
		fail(w, err)
		return
	}
	defer d.Close()
	items, err := d.ReadDir(-1)
	if err != nil {
		fail(w, err)
		return
	}
	entries := make([]entry, 0, len(items))
	for _, it := range items {
		e := entry{Name: it.Name()}
		// Stat follows symlinks but refuses those leaving the root; such
		// entries are still listed so that they can be deleted.
		if fi, err := s.root.Stat(path.Join(p, it.Name())); err == nil {
			e.Dir, e.MTime = fi.IsDir(), fi.ModTime().UnixMilli()
			if !e.Dir {
				e.Size = fi.Size()
			}
		}
		entries = append(entries, e)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"readOnly": s.readOnly, "entries": entries})
}

func (s *server) download(w http.ResponseWriter, r *http.Request) {
	p := param(r, "path")
	info, err := s.root.Stat(p)
	if err != nil {
		fail(w, err)
		return
	}
	// Checked before opening: opening a FIFO would block.
	if !info.Mode().IsRegular() {
		http.Error(w, "not a regular file", http.StatusBadRequest)
		return
	}
	f, err := s.root.Open(p)
	if err != nil {
		fail(w, err)
		return
	}
	defer f.Close()

	h := w.Header()
	ctype, inline := inlineTypes[strings.ToLower(path.Ext(p))]
	if inline && r.URL.Query().Get("dl") == "" {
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

// upload streams the body to a temporary file next to the target and only then
// puts it in place, so an interrupted upload never leaves a partial file.
func (s *server) upload(w http.ResponseWriter, r *http.Request) {
	p := param(r, "path")
	if p == "." {
		http.Error(w, "missing name", http.StatusBadRequest)
		return
	}
	tmp := path.Join(path.Dir(p), ".hako-"+rand.Text())
	f, err := s.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		fail(w, err)
		return
	}
	defer s.root.Remove(tmp) // no-op once renamed
	_, err = io.Copy(f, r.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		fail(w, err)
		return
	}

	if r.URL.Query().Get("overwrite") == "1" {
		if old, serr := s.root.Stat(p); serr == nil {
			s.root.Chmod(tmp, old.Mode().Perm())
		}
		err = s.root.Rename(tmp, p)
	} else if err = s.root.Link(tmp, p); err != nil && !errors.Is(err, fs.ErrExist) {
		// Link fails atomically if p exists, but some filesystems lack it.
		err = s.renameNew(tmp, p)
	}
	if err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

// renameNew renames without replacing an existing target. The check and the
// rename are two steps, so a target created in between would be replaced.
func (s *server) renameNew(from, to string) error {
	if _, err := s.root.Lstat(to); err == nil {
		return fs.ErrExist
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return s.root.Rename(from, to)
}

func (s *server) mkdir(w http.ResponseWriter, r *http.Request) {
	if err := s.root.Mkdir(param(r, "path"), 0o755); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

func (s *server) move(w http.ResponseWriter, r *http.Request) {
	from, to := param(r, "from"), param(r, "to")
	if from == "." || to == "." || strings.HasPrefix(to, from+"/") {
		http.Error(w, "invalid move", http.StatusBadRequest)
		return
	}
	if err := s.renameNew(from, to); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) remove(w http.ResponseWriter, r *http.Request) {
	p := param(r, "path")
	if p == "." {
		http.Error(w, "refusing to delete the root", http.StatusBadRequest)
		return
	}
	if _, err := s.root.Lstat(p); err != nil {
		fail(w, err)
		return
	}
	if err := s.root.RemoveAll(p); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- main ---

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	dir, addr := env("HAKO_ROOT", "."), env("HAKO_ADDR", "127.0.0.1:8080")
	password := os.Getenv("HAKO_PASSWORD")
	if password == "" {
		password = rand.Text()
		log.Printf("HAKO_PASSWORD not set, using a temporary one: %s", password)
	} else if len(password) < minPassword {
		log.Fatalf("HAKO_PASSWORD must be at least %d characters", minPassword)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		log.Fatal(err)
	}
	s := newServer(root, password)
	s.readOnly = os.Getenv("HAKO_READONLY") == "1"
	s.secure = os.Getenv("HAKO_SECURE_COOKIE") == "1"

	srv := &http.Server{
		Addr: addr, Handler: s.handler(),
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		// Give running transfers a moment, then cut them so that their
		// handlers can clean up the temporary files.
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if srv.Shutdown(sctx) != nil {
			srv.Close()
			time.Sleep(500 * time.Millisecond)
		}
	}()
	log.Printf("serving %s on http://%s", dir, addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-done
}
