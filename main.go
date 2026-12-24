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

// stateDir is where the accounts are kept. It must not be inside the served
// folder, where accounts could read and replace it.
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
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	realData, err := filepath.EvalSymlinks(data)
	if err != nil {
		return "", err
	}
	if real, err = filepath.Abs(real); err != nil {
		return "", err
	}
	if realData, err = filepath.Abs(realData); err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(realData, real); err == nil && filepath.IsLocal(rel) {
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
		if err := command(os.Args[1], root, acc); err != nil {
			log.Fatal(err)
		}
		return
	}
	s := newServer(root, acc)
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
