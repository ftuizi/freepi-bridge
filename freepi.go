package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Upstream mirrors what free-pi-cli 0.6.30 does on the wire:
//
//	POST {base}/auth/connect/start  (x-signin-exp: 1)
//	POST {base}/auth/consent
//	POST {base}/auth/connect/poll
//
// and for the headless variant /auth/github/device + /auth/token.
type Upstream struct {
	Base          string // https://api.freepi.ai
	ClientVersion string // 0.6.30
	SessionID     string // x-session-id, one per process like the CLI
	HTTP          *http.Client
}

func NewUpstream(base, clientVersion string) *Upstream {
	return &Upstream{
		Base:          strings.TrimRight(base, "/"),
		ClientVersion: clientVersion,
		SessionID:     randomID(16),
		HTTP:          &http.Client{Timeout: 120 * time.Second},
	}
}

// Signin is the shared shape of both flows as the dashboard needs it.
type Signin struct {
	Mode       string `json:"mode"` // connect | device
	SessionID  string `json:"-"`
	PollSecret string `json:"-"`
	URL        string `json:"url"`
	Code       string `json:"code"`
	Interval   int    `json:"interval"`
	ExpiresIn  int    `json:"expires_in"`
}

func (u *Upstream) headers() map[string]string {
	return map[string]string{
		"content-type":     "application/json",
		"user-agent":       "free-pi-cli/" + u.ClientVersion,
		"x-client-version": u.ClientVersion,
		"x-session-id":     u.SessionID,
	}
}

func (u *Upstream) post(ctx context.Context, path string, body any, extra map[string]string) (int, []byte, error) {
	var buf io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		buf = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.Base+path, buf)
	if err != nil {
		return 0, nil, err
	}
	for k, v := range u.headers() {
		req.Header.Set(k, v)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	resp, err := u.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, out, err
}

// StartConnect begins the browser flow. The user opens URL, checks that the
// page shows Code, signs in (GitHub/Google/email), presses Connect.
func (u *Upstream) StartConnect(ctx context.Context) (*Signin, error) {
	st, raw, err := u.post(ctx, "/auth/connect/start", map[string]any{
		"consent_version": "4",
		"client":          map[string]string{"os": "linux", "cli_version": u.ClientVersion},
	}, map[string]string{"x-signin-exp": "1"})
	if err != nil {
		return nil, err
	}
	if st != http.StatusOK {
		return nil, fmt.Errorf("connect start: HTTP %d %s", st, snippet(raw))
	}
	var r struct {
		SessionID   string `json:"session_id"`
		PollSecret  string `json:"poll_secret"`
		ConfirmCode string `json:"confirm_code"`
		ConnectURL  string `json:"connect_url"`
		ExpiresIn   int    `json:"expires_in"`
		Interval    int    `json:"interval"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	if r.SessionID == "" || r.ConnectURL == "" {
		return nil, fmt.Errorf("connect start: unexpected reply %s", snippet(raw))
	}
	if r.Interval <= 0 {
		r.Interval = 2
	}
	if r.ExpiresIn <= 0 {
		r.ExpiresIn = 1800
	}
	return &Signin{Mode: "connect", SessionID: r.SessionID, PollSecret: r.PollSecret,
		URL: r.ConnectURL, Code: r.ConfirmCode, Interval: r.Interval, ExpiresIn: r.ExpiresIn}, nil
}

// StartDevice begins the GitHub device flow (no browser needed).
func (u *Upstream) StartDevice(ctx context.Context) (*Signin, error) {
	st, raw, err := u.post(ctx, "/auth/github/device", map[string]any{"poll_secret": true}, nil)
	if err != nil {
		return nil, err
	}
	if st != http.StatusOK {
		return nil, fmt.Errorf("device start: HTTP %d %s", st, snippet(raw))
	}
	var r struct {
		SessionID  string `json:"session_id"`
		PollSecret string `json:"poll_secret"`
		UserCode   string `json:"user_code"`
		URL        string `json:"verification_uri_complete"`
		Plain      string `json:"verification_uri"`
		ExpiresIn  int    `json:"expires_in"`
		Interval   int    `json:"interval"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	url := r.URL
	if url == "" {
		url = r.Plain
	}
	if r.SessionID == "" {
		return nil, fmt.Errorf("device start: unexpected reply %s", snippet(raw))
	}
	if r.Interval <= 0 {
		r.Interval = 5
	}
	if r.ExpiresIn <= 0 {
		r.ExpiresIn = 900
	}
	return &Signin{Mode: "device", SessionID: r.SessionID, PollSecret: r.PollSecret,
		URL: url, Code: r.UserCode, Interval: r.Interval, ExpiresIn: r.ExpiresIn}, nil
}

// Consent accepts the ad/training terms. free-pi rejects /auth/connect/poll and
// /auth/token with consent_required until this has been posted.
func (u *Upstream) Consent(ctx context.Context, sessionID string) error {
	st, raw, err := u.post(ctx, "/auth/consent", map[string]any{
		"session_id":      sessionID,
		"consent_version": "4",
	}, nil)
	if err != nil {
		return err
	}
	if st != http.StatusOK {
		return fmt.Errorf("consent: HTTP %d %s", st, snippet(raw))
	}
	return nil
}

// Poll waits for the user to finish sign-in and returns the JWT.
func (u *Upstream) Poll(ctx context.Context, s *Signin, onWait func()) (string, error) {
	endpoint := "/auth/connect/poll"
	if s.Mode == "device" {
		endpoint = "/auth/token"
	}
	deadline := time.Now().Add(time.Duration(s.ExpiresIn) * time.Second)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if time.Now().After(deadline) {
			return "", errors.New("sign-in timed out")
		}
		st, raw, err := u.post(ctx, endpoint, map[string]any{
			"session_id":  s.SessionID,
			"poll_secret": s.PollSecret,
			"timezone":    "Asia/Jakarta",
			"locale":      "en-US",
		}, nil)
		if err != nil {
			// transient: keep polling, like the CLI's 6-strike rule but lazier
			time.Sleep(time.Duration(s.Interval) * time.Second)
			continue
		}
		var r struct {
			Token string `json:"token"`
			JWT   string `json:"jwt"`
			Code  string `json:"code"`
			Msg   string `json:"message"`
		}
		_ = json.Unmarshal(raw, &r)
		if tok := firstNonEmpty(r.Token, r.JWT); tok != "" && st == http.StatusOK {
			return tok, nil
		}
		switch st {
		case http.StatusUnauthorized, http.StatusForbidden:
			if r.Code == "consent_required" {
				if err := u.Consent(ctx, s.SessionID); err != nil {
					return "", err
				}
				continue
			}
		}
		if onWait != nil {
			onWait()
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Duration(s.Interval) * time.Second):
		}
	}
}

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

func atoi(s string, def int) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

// ResetSessions calls free-pi's /session/reset (the CLI's /close-other-session).
// free-pi allows 4 concurrent sessions per account and each headless login
// leaves one behind, so this frees a slot when completions return 409
// concurrent_session.
func (u *Upstream) ResetSessions(ctx context.Context, token string) (int, error) {
	st, raw, err := u.post(ctx, "/session/reset", nil, map[string]string{
		"authorization": "Bearer " + token,
	})
	if err != nil {
		return 0, err
	}
	if st != http.StatusOK {
		return 0, fmt.Errorf("session reset: HTTP %d %s", st, snippet(raw))
	}
	var out struct {
		Released *int `json:"released"`
	}
	_ = json.Unmarshal(raw, &out)
	if out.Released == nil {
		return 0, nil
	}
	return *out.Released, nil
}
