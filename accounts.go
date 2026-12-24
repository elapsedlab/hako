package main

import (
	"bytes"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

const (
	adminName   = "admin"
	minPassword = 8
	tokenPrefix = "hako_"
)

// pbkdf2Rounds follows the OWASP recommendation. Tests lower it.
var pbkdf2Rounds = 600_000

var (
	errBadName     = errors.New("invalid account name")
	errBadPassword = errors.New("password too short")
	errNoAccount   = errors.New("no such account")
	errDuplicate   = errors.New("account already exists")
)

// account is a person (password, web login) or a service (token, API and MCP).
// The admin is not stored: its password comes from HAKO_PASSWORD, so that it
// can always be recovered.
type account struct {
	Name     string `json:"name"`
	Service  bool   `json:"service"`
	ReadOnly bool   `json:"readOnly"`
	Home     string `json:"home"` // folder the account is limited to; "." = all
	Salt     []byte `json:"salt,omitempty"`
	Hash     []byte `json:"hash"`
}

type accounts struct {
	file  string // "" = keep in memory only
	admin account

	mu   sync.Mutex
	list []account
}

func loadAccounts(dir, adminPassword string) (*accounts, error) {
	a := &accounts{admin: account{Name: adminName, Home: "."}}
	a.admin.setPassword(adminPassword)
	if dir == "" {
		return a, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	a.file = filepath.Join(dir, "accounts.json")
	b, err := os.ReadFile(a.file)
	if errors.Is(err, fs.ErrNotExist) {
		return a, nil
	} else if err != nil {
		return nil, err
	}
	return a, json.Unmarshal(b, &a.list)
}

func derive(password string, salt []byte) []byte {
	key, err := pbkdf2.Key(sha256.New, password, salt, pbkdf2Rounds, 32)
	if err != nil {
		panic(err) // only for invalid parameters
	}
	return key
}

func (a *account) setPassword(password string) {
	a.Salt = make([]byte, 16)
	rand.Read(a.Salt)
	a.Hash = derive(password, a.Salt)
}

// setToken gives the account a new random token. Only its hash is kept; a
// token has enough entropy for a plain hash.
func (a *account) setToken() string {
	token := tokenPrefix + rand.Text()
	sum := sha256.Sum256([]byte(token))
	a.Hash = sum[:]
	return token
}

// save must be called with mu held.
func (a *accounts) save(list []account) error {
	if a.file != "" {
		b, err := json.MarshalIndent(list, "", "  ")
		if err != nil {
			return err
		}
		tmp := a.file + ".tmp"
		if err := os.WriteFile(tmp, b, 0o600); err != nil {
			return err
		}
		if err := os.Rename(tmp, a.file); err != nil {
			return err
		}
	}
	a.list = list
	return nil
}

func (a *accounts) all() []account {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.list)
}

func (a *accounts) get(name string) (account, bool) {
	if name == adminName {
		return a.admin, true
	}
	for _, acc := range a.all() {
		if acc.Name == name {
			return acc, true
		}
	}
	return account{}, false
}

// login checks a password. Unknown names take as long as known ones.
func (a *accounts) login(name, password string) (account, bool) {
	acc, ok := a.get(name)
	if !ok || acc.Service {
		derive(password, a.admin.Salt)
		return account{}, false
	}
	return acc, subtle.ConstantTimeCompare(derive(password, acc.Salt), acc.Hash) == 1
}

func (a *accounts) byToken(token string) (account, bool) {
	sum := sha256.Sum256([]byte(token))
	for _, acc := range a.all() {
		if acc.Service && bytes.Equal(acc.Hash, sum[:]) {
			return acc, true
		}
	}
	return account{}, false
}

func validName(name string) bool {
	if len(name) == 0 || len(name) > 32 || name == adminName {
		return false
	}
	for _, c := range name {
		if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyz0123456789-_", c) {
			return false
		}
	}
	return true
}

// create adds an account and returns the token if it is a service.
func (a *accounts) create(acc account, password string) (token string, err error) {
	if !validName(acc.Name) {
		return "", errBadName
	}
	if acc.Service {
		token = acc.setToken()
	} else if len(password) < minPassword {
		return "", errBadPassword
	} else {
		acc.setPassword(password)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if slices.ContainsFunc(a.list, func(o account) bool { return o.Name == acc.Name }) {
		return "", errDuplicate
	}
	return token, a.save(append(slices.Clone(a.list), acc))
}

func (a *accounts) update(name string, change func(*account)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	list := slices.Clone(a.list)
	i := slices.IndexFunc(list, func(o account) bool { return o.Name == name })
	if i < 0 {
		return errNoAccount
	}
	change(&list[i])
	return a.save(list)
}

// reset replaces the password, or the token of a service, which it returns.
// Sessions and tokens issued before stop working.
func (a *accounts) reset(name, password string) (token string, err error) {
	acc, ok := a.get(name)
	if !ok || name == adminName {
		return "", errNoAccount
	}
	if acc.Service {
		token = acc.setToken()
	} else if len(password) < minPassword {
		return "", errBadPassword
	} else {
		acc.setPassword(password)
	}
	return token, a.update(name, func(o *account) { o.Salt, o.Hash = acc.Salt, acc.Hash })
}

func (a *accounts) remove(name string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	list := slices.DeleteFunc(slices.Clone(a.list), func(o account) bool { return o.Name == name })
	if len(list) == len(a.list) {
		return errNoAccount
	}
	return a.save(list)
}
