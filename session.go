package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"sync"
	"time"
)

// free-pi keys its session registry by (account sub, x-session-id): every new
// x-session-id burns one of the 4 session slots of that account, a reused one is
// free, and an absent one is not counted. Because that tuple identifies "whose
// conversation this is", a bridge that shows one x-session-id to two accounts is
// asking to be called out as account rotation.
//
// So we do two things:
//  1. derive a stable session id PER ACCOUNT, so accounts never share one;
//  2. keep a conversation sticky to the account it started on, so loadbalance
//     spreads conversations (not turns) and a single thread is never served by
//     two accounts.
const stickTTL = 30 * time.Minute

type stickEntry struct {
	account string
	at      time.Time
}

type stickTable struct {
	mu sync.Mutex
	m  map[string]stickEntry
}

func (t *stickTable) get(key string) (string, bool) {
	if key == "" {
		return "", false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.m[key]
	if !ok || time.Since(e.at) > stickTTL {
		delete(t.m, key)
		return "", false
	}
	return e.account, true
}

func (t *stickTable) put(key, account string) {
	if key == "" {
		return
	}
	t.mu.Lock()
	if t.m == nil {
		t.m = map[string]stickEntry{}
	}
	// opportunistic pruning keeps the map bounded without a goroutine
	if len(t.m) > 4096 {
		for k, v := range t.m {
			if time.Since(v.at) > stickTTL {
				delete(t.m, k)
			}
		}
	}
	t.m[key] = stickEntry{account: account, at: time.Now()}
	t.mu.Unlock()
}

// sessionIDForAccount is the x-session-id we present to free-pi for this
// account. Stable across restarts (derived from hostname + account id) so the
// vendor sees one long-lived client identity per account, like the real CLI.
func sessionIDForAccount(accountID string) string {
	host, _ := os.Hostname()
	sum := sha256.Sum256([]byte("free-pi-bridge|" + host + "|" + accountID))
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-a" + h[17:20] + "-" + h[20:32]
}

// conversationKey identifies "which conversation is this" for stickiness.
// Clients that send x-session-id (the free-pi CLI and anything imitating it) get
// an exact key; otherwise the opening messages stand in — they stay stable for
// the whole thread, so a conversation never migrates to another account.
func conversationKey(r *http.Request, body []byte) string {
	if sid := r.Header.Get("x-session-id"); sid != "" {
		return "sid:" + sid
	}
	var payload struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &payload) != nil || len(payload.Messages) == 0 {
		return ""
	}
	h := sha256.New()
	n := len(payload.Messages)
	if n > 3 {
		n = 3
	}
	for _, m := range payload.Messages[:n] {
		h.Write([]byte(m.Role))
		h.Write(m.Content)
	}
	return "conv:" + hex.EncodeToString(h.Sum(nil)[:12])
}
