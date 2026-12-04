package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Settings are runtime knobs the dashboard can flip. They live in their own
// small file so toggling does not rewrite the accounts (and their tokens).
type Settings struct {
	Failover    bool `json:"failover"`
	Failover5xx bool `json:"failover_5xx"` // opt-in: a vendor 5xx may mean "model dead", not "account refused"
}

func defaultSettings() Settings { return Settings{Failover: true} }

func loadSettings(path string) (Settings, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return defaultSettings(), nil
	}
	if err != nil {
		return defaultSettings(), err
	}
	// Absent keys keep their defaults; only the ones present are overridden.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return defaultSettings(), err
	}
	s := defaultSettings()
	if v, ok := raw["failover"]; ok {
		_ = json.Unmarshal(v, &s.Failover)
	}
	if v, ok := raw["failover_5xx"]; ok {
		_ = json.Unmarshal(v, &s.Failover5xx)
	}
	return s, nil
}

func saveSettings(path string, s Settings) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", " ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// attemptKind separates "the provider refused this account" from "we could not
// reach the provider at all" — only the former is allowed to trigger failover,
// so a broken uplink never looks like a rejected key.
type attemptKind string

const (
	kindOK      attemptKind = "ok"
	kindRefused attemptKind = "refused" // account-level: 401/402/403/409/429
	kindVendor  attemptKind = "vendor"  // vendor returned 5xx / other non-2xx
	kindNetwork attemptKind = "network" // dial/DNS/TLS/timeout — our side, no failover
)

// attemptState is the last result per account, memory only.
type attemptState struct {
	Kind  attemptKind `json:"kind"`
	Code  int         `json:"code"`
	Error string      `json:"error,omitempty"`
	At    string      `json:"at"`
}

type attemptLog struct {
	mu sync.Mutex
	m  map[string]attemptState
}

func (a *attemptLog) set(id string, st attemptState) {
	st.At = time.Now().UTC().Format(time.RFC3339)
	a.mu.Lock()
	if a.m == nil {
		a.m = map[string]attemptState{}
	}
	a.m[id] = st
	a.mu.Unlock()
}

func (a *attemptLog) snapshot() map[string]attemptState {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make(map[string]attemptState, len(a.m))
	for k, v := range a.m {
		out[k] = v
	}
	return out
}
