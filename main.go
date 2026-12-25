// hako is a tiny web file manager: one binary, no database.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// inside reports whether dir is data or a folder in it, following symlinks.
func inside(dir, data string) (bool, error) {
	var real [2]string
	for i, p := range []string{dir, data} {
		p, err := filepath.EvalSymlinks(p)
		if err != nil {
			return false, err
		}
		if real[i], err = filepath.Abs(p); err != nil {
			return false, err
		}
	}
	rel, err := filepath.Rel(real[1], real[0])
	return err == nil && filepath.IsLocal(rel), nil
}

// stateDir is where the accounts and the audit log are kept. It must not be
// inside the served folder, where accounts could read and replace them.
func stateDir(data string) (string, error) {
	dir := os.Getenv("HAKO_STATE")
	if dir == "" {
		conf, err := os.UserConfigDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(conf, "hako")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if in, err := inside(dir, data); err != nil {
		return "", err
	} else if in {
		return "", errors.New("HAKO_STATE must not be inside HAKO_ROOT")
	}
	// Fail at start rather than when the first account is created.
	f, err := os.CreateTemp(dir, ".check-")
	if err != nil {
		return "", fmt.Errorf("HAKO_STATE is not writable: %w", err)
	}
	f.Close()
	return dir, os.Remove(f.Name())
}

func main() {
	dir, addr := env("HAKO_ROOT", "."), env("HAKO_ADDR", "127.0.0.1:8080")
	password := os.Getenv("HAKO_PASSWORD")
	if len(os.Args) > 1 {
		password = "" // commands do not log in
	} else if password == "" {
		password = rand.Text()
		log.Printf("HAKO_PASSWORD not set, using a temporary one for admin: %s", password)
	} else if len(password) < minPassword {
		log.Fatalf("HAKO_PASSWORD must be at least %d characters", minPassword)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		log.Fatal(err)
	}
	state, err := stateDir(dir)
	if err != nil {
		log.Fatal(err)
	}
	acc, err := loadAccounts(state, password)
	if err != nil {
		log.Fatalf("reading accounts: %v", err)
	}
	if len(os.Args) > 1 {
		if err := command(os.Args[1], root, acc, state, newAudit(state)); err != nil {
			log.Fatal(err)
		}
		return
	}
	s := newServer(root, acc, state)
	if s.schedule, err = loadSchedule(state, dir); err != nil {
		log.Fatal(err)
	}
	if interrupted, err := s.restorer.open(); err != nil {
		log.Fatalf("continuing after an interrupted restore: %v", err)
	} else if interrupted {
		log.Print("a restore was interrupted; the files are as before")
		s.audit.add(event{Via: "system", Action: "backup.restore", Error: "interrupted"})
	}
	s.readOnly = os.Getenv("HAKO_READONLY") == "1"
	s.secure = os.Getenv("HAKO_SECURE_COOKIE") == "1"

	srv := &http.Server{
		Addr: addr, Handler: s.handler(),
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if s.schedule != nil {
		go s.runSchedule(ctx)
	}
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
