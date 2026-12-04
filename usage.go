package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

func readAllLimited(r io.Reader, n int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, n))
}

// Usage is the free-pi account summary behind https://freepi.ai/dashboard,
// read from GET /me with the account JWT.
type Usage struct {
	Handle         string  `json:"handle"`
	Tier           string  `json:"tier"`
	Lane           string  `json:"lane"`
	Allowance      int64   `json:"allowance_credits"`
	Remaining      int64   `json:"remaining_credits_today"`
	CreditUSD      float64 `json:"credit_usd"`
	CapUSD         float64 `json:"cap_usd_today"`
	RemainingUSD   float64 `json:"remaining_usd_today"`
	PremiumCredits int64   `json:"premium_credits"`
	RefillAt       string  `json:"refill_at"`
}

func (u *Upstream) Me(ctx context.Context, token string) (*Usage, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.Base+"/me", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("authorization", "Bearer "+token)
	req.Header.Set("accept", "application/json")
	req.Header.Set("user-agent", "free-pi-cli/"+u.ClientVersion)
	req.Header.Set("x-client-version", u.ClientVersion)
	resp, err := u.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var raw []byte
	raw, err = readAllLimited(resp.Body, 1<<20)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET /me: HTTP %d %s", resp.StatusCode, snippet(raw))
	}
	var out Usage
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// usageCache keeps dashboard renders fast: one /me call per account per TTL.
type usageCache struct {
	mu   sync.Mutex
	data map[string]usageEntry
}

type usageEntry struct {
	usage *Usage
	err   string
	at    time.Time
}

const usageTTL = 60 * time.Second

func (c *usageCache) get(id string, maxAge time.Duration) (usageEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.data[id]
	if !ok || time.Since(e.at) > maxAge {
		return usageEntry{}, false
	}
	return e, true
}

func (c *usageCache) put(id string, e usageEntry) {
	c.mu.Lock()
	if c.data == nil {
		c.data = map[string]usageEntry{}
	}
	e.at = time.Now()
	c.data[id] = e
	c.mu.Unlock()
}

// usageFor returns cached data if fresh, else asks free-pi. A failing /me is
// reported as a note on the account, never as a fatal dashboard error.
func (s *Server) usageFor(ctx context.Context, acc *Account, force bool) usageEntry {
	if !force {
		if e, ok := s.usage.get(acc.ID, usageTTL); ok {
			return e
		}
	}
	u, err := s.up.Me(ctx, acc.Token)
	e := usageEntry{usage: u}
	if err != nil {
		e.err = err.Error()
	}
	s.usage.put(acc.ID, e)
	return e
}
