package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Account is one free-pi sign-in. The bridge never rotates or load-balances
// between them — that is the router's job. Per account we only expose its own
// base URL (/a/<id>/v1) and its own JWT, so the router can hold one connection
// per account and rotate however it likes.
type Account struct {
	ID         string `json:"id"`
	Label      string `json:"label"`
	Sub        string `json:"sub,omitempty"`
	Token      string `json:"token"`
	ObtainedAt string `json:"obtained_at,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
}

type Store struct {
	Accounts  []Account `json:"accounts"`
	DefaultID string    `json:"default_id,omitempty"`
}

var storeMu sync.Mutex

func loadStore(path string) (*Store, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &Store{}, nil
	}
	if err != nil {
		return nil, err
	}
	var st Store
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func saveStore(path string, st *Store) error {
	storeMu.Lock()
	defer storeMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(st, "", " ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (st *Store) byID(id string) *Account {
	for i := range st.Accounts {
		if st.Accounts[i].ID == id {
			return &st.Accounts[i]
		}
	}
	return nil
}

func (st *Store) byToken(tok string) *Account {
	if tok == "" {
		return nil
	}
	for i := range st.Accounts {
		if st.Accounts[i].Token == tok {
			return &st.Accounts[i]
		}
	}
	return nil
}

// def is the account marked default in the dashboard. /v1/* never falls back to
// it implicitly: a caller must present a real account JWT (or pin /a/<id>).
func (st *Store) def() *Account {
	if a := st.byID(st.DefaultID); a != nil {
		return a
	}
	if len(st.Accounts) > 0 {
		return &st.Accounts[0]
	}
	return nil
}

// upsert keys on sub (stable per free-pi user) so re-login refreshes the token
// instead of stacking duplicates.
func (st *Store) upsert(a Account) (Account, bool) {
	if a.ID == "" {
		a.ID = randomID(8)
	}
	if a.ObtainedAt == "" {
		a.ObtainedAt = time.Now().UTC().Format(time.RFC3339)
	}
	for i := range st.Accounts {
		if (a.Sub != "" && st.Accounts[i].Sub == a.Sub) || st.Accounts[i].ID == a.ID {
			a.ID = st.Accounts[i].ID
			st.Accounts[i] = a
			return a, false
		}
	}
	st.Accounts = append(st.Accounts, a)
	if st.DefaultID == "" {
		st.DefaultID = a.ID
	}
	return a, true
}

func (st *Store) remove(id string) bool {
	for i := range st.Accounts {
		if st.Accounts[i].ID == id {
			st.Accounts = append(st.Accounts[:i], st.Accounts[i+1:]...)
			if st.DefaultID == id {
				st.DefaultID = ""
				if len(st.Accounts) > 0 {
					st.DefaultID = st.Accounts[0].ID
				}
			}
			return true
		}
	}
	return false
}

// migrateLegacy imports a pre-multi-account token.json, if present.
func (st *Store) migrateLegacy(path string) bool {
	if len(st.Accounts) > 0 || path == "" {
		return false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var t Token
	if json.Unmarshal(b, &t) != nil || strings.TrimSpace(t.Token) == "" {
		return false
	}
	label := jwtSub(t.Token)
	if label == "" {
		label = "account-1"
	}
	st.upsert(Account{Label: label, Sub: jwtSub(t.Token), Token: t.Token,
		ObtainedAt: t.ObtainedAt, SessionID: t.SessionID})
	return true
}
