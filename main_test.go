package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func fakeJWT(sub string, exp int64) string {
	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	p, _ := json.Marshal(map[string]any{"sub": sub, "iat": exp - 100, "exp": exp})
	return h + "." + base64.RawURLEncoding.EncodeToString(p) + ".sig"
}

func tempCfg(t *testing.T) Config {
	t.Helper()
	dir := t.TempDir()
	return Config{
		Bind: "127.0.0.1", Port: 0, UpstreamBase: "http://127.0.0.1:1",
		ClientVersion: "0.6.30",
		AccountsFile:  t.TempDir() + "/accounts.json",
		SettingsFile:  dir + "/settings.json",
		PassFile:      dir + "/pw",
		PublicBase:    "http://localhost:8901/v1",
	}
}

// fakeUpstream answers per bearer token so tests can make one account refuse.
func fakeUpstream(t *testing.T, byToken map[string]int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/session/reset" {
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(`{"released":1}`))
			return
		}
		tok := strings.TrimPrefix(r.Header.Get("authorization"), "Bearer ")
		code, ok := byToken[tok]
		if !ok {
			code = 401
		}
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"model":"deepseek-v4.1-flash-1017","choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func seedAccounts(t *testing.T, cfg Config, accts ...Account) {
	t.Helper()
	st := &Store{}
	for _, a := range accts {
		st.upsert(a)
	}
	if err := saveStore(cfg.AccountsFile, st); err != nil {
		t.Fatal(err)
	}
}

func TestJWTClaims(t *testing.T) {
	exp := time.Now().Add(90 * 24 * time.Hour).Unix()
	tok := fakeJWT("user-abc", exp)
	if got := jwtSub(tok); got != "user-abc" {
		t.Fatalf("sub = %q", got)
	}
	got, ok := jwtExp(tok)
	if !ok || got.Unix() != exp {
		t.Fatalf("exp = %v ok=%v", got, ok)
	}
	if _, ok := jwtExp("not-a-jwt"); ok {
		t.Fatal("garbage token reported an exp")
	}
}

func TestStoreUpsertKeysOnSub(t *testing.T) {
	st := &Store{}
	first, created := st.upsert(Account{Label: "A", Sub: "sub-a", Token: "tok-1"})
	if !created || st.DefaultID != first.ID {
		t.Fatalf("created=%v default=%q", created, st.DefaultID)
	}
	second, created := st.upsert(Account{Label: "A2", Sub: "sub-a", Token: "tok-2"})
	if created || second.ID != first.ID || len(st.Accounts) != 1 ||
		st.Accounts[0].Token != "tok-2" {
		t.Fatalf("re-login must refresh in place: %+v", st.Accounts)
	}
	st.upsert(Account{Label: "B", Sub: "sub-b", Token: "tok-3"})
	if len(st.Accounts) != 2 {
		t.Fatalf("accounts = %d", len(st.Accounts))
	}
	if !st.remove(first.ID) || st.DefaultID != st.Accounts[0].ID {
		t.Fatalf("remove/repoint broken: default=%q", st.DefaultID)
	}
}

func TestClassify(t *testing.T) {
	for _, code := range []int{401, 402, 403, 409, 429} {
		if got := classify(code, false); got != kindRefused {
			t.Fatalf("%d -> %s, want refused", code, got)
		}
	}
	if got := classify(500, false); got != kindVendor {
		t.Fatalf("500 with failover_5xx off -> %s, want vendor", got)
	}
	if got := classify(503, true); got != kindRefused {
		t.Fatalf("503 with failover_5xx on -> %s, want refused", got)
	}
	if got := classify(400, true); got != kindVendor {
		t.Fatalf("400 -> %s, want vendor", got)
	}
}

func TestSettingsDefaultAndToggle(t *testing.T) {
	cfg := tempCfg(t)
	s := NewServer(cfg)
	set, err := s.settings()
	if err != nil || set.Mode != ModeFailover || set.Failover5xx {
		t.Fatalf("defaults: %+v err=%v", set, err)
	}
	on := true
	rec := httptest.NewRecorder()
	body, _ := json.Marshal(map[string]any{"mode": ModeLoadBalance, "failover_5xx": on})
	s.handleSettings(rec, httptest.NewRequest(http.MethodPost, "/api/settings", strings.NewReader(string(body))))
	if rec.Code != 200 {
		t.Fatalf("post: %d %s", rec.Code, rec.Body.String())
	}
	set, _ = s.settings()
	if set.Mode != ModeLoadBalance || !set.Failover5xx {
		t.Fatalf("mode not persisted: %+v", set)
	}

	// Legacy payload written by older dashboards: {"failover": false}.
	rec = httptest.NewRecorder()
	s.handleSettings(rec, httptest.NewRequest(http.MethodPost, "/api/settings",
		strings.NewReader(`{"failover":false}`)))
	if rec.Code != 200 {
		t.Fatalf("legacy post: %d %s", rec.Code, rec.Body.String())
	}
	if set, _ = s.settings(); set.Mode != ModeOff {
		t.Fatalf("legacy failover:false -> %q, want off", set.Mode)
	}

	// Bad mode is rejected, not silently coerced.
	rec = httptest.NewRecorder()
	s.handleSettings(rec, httptest.NewRequest(http.MethodPost, "/api/settings",
		strings.NewReader(`{"mode":"banana"}`)))
	if rec.Code != 400 {
		t.Fatalf("invalid mode accepted: %d", rec.Code)
	}
}

// Loadbalance: requests are spread round-robin over all accounts, and the
// starting account still falls through to the others when it refuses.
func TestLoadBalanceSpread(t *testing.T) {
	cfg := tempCfg(t)
	tokA := fakeJWT("sub-a", time.Now().Add(time.Hour).Unix())
	tokB := fakeJWT("sub-b", time.Now().Add(time.Hour).Unix())
	seedAccounts(t, cfg, Account{Label: "A", Sub: "sub-a", Token: tokA},
		Account{Label: "B", Sub: "sub-b", Token: tokB})
	if err := saveSettings(cfg.SettingsFile, Settings{Mode: ModeLoadBalance}); err != nil {
		t.Fatal(err)
	}
	up := fakeUpstream(t, map[string]int{tokA: 200, tokB: 200})
	cfg.UpstreamBase = up.URL
	s := NewServer(cfg)
	idA := s.mustAccountID(t, "sub-a")
	idB := s.mustAccountID(t, "sub-b")

	seen := map[string]int{}
	for i := 0; i < 6; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
		req.Header.Set("authorization", "Bearer "+tokA) // key no longer decides in loadbalance
		// A fresh conversation each time: loadbalance spreads conversations,
		// never turns inside one conversation (that would trip the vendor).
		req.Header.Set("x-session-id", fakeJWT("conv", int64(1000+i)+time.Now().Unix()))
		rec := httptest.NewRecorder()
		s.handleV1(rec, req)
		if rec.Code != 200 {
			t.Fatalf("req %d: %d %s", i, rec.Code, rec.Body.String())
		}
		seen[rec.Header().Get("x-bridge-account")]++
	}
	if seen[idA] != 3 || seen[idB] != 3 {
		t.Fatalf("loadbalance not spread evenly: %+v", seen)
	}
}

// In loadbalance a refusing account still falls through to the next one.
func TestLoadBalanceKeepsFallback(t *testing.T) {
	cfg := tempCfg(t)
	tokA := fakeJWT("sub-a", time.Now().Add(time.Hour).Unix())
	tokB := fakeJWT("sub-b", time.Now().Add(time.Hour).Unix())
	seedAccounts(t, cfg, Account{Label: "A", Sub: "sub-a", Token: tokA},
		Account{Label: "B", Sub: "sub-b", Token: tokB})
	if err := saveSettings(cfg.SettingsFile, Settings{Mode: ModeLoadBalance, Failover5xx: false}); err != nil {
		t.Fatal(err)
	}
	up := fakeUpstream(t, map[string]int{tokA: 429, tokB: 200})
	cfg.UpstreamBase = up.URL
	s := NewServer(cfg)

	for i := 0; i < 4; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
		req.Header.Set("authorization", "Bearer "+tokA)
		rec := httptest.NewRecorder()
		s.handleV1(rec, req)
		if rec.Code != 200 {
			t.Fatalf("req %d: %d (every request should land on the working account)", i, rec.Code)
		}
	}
}

// One account refuses -> the next one serves, and the header says which.
func TestFailoverServesNextAccount(t *testing.T) {
	cfg := tempCfg(t)
	tokA := fakeJWT("sub-a", time.Now().Add(time.Hour).Unix())
	tokB := fakeJWT("sub-b", time.Now().Add(time.Hour).Unix())
	seedAccounts(t, cfg, Account{Label: "A", Sub: "sub-a", Token: tokA},
		Account{Label: "B", Sub: "sub-b", Token: tokB})

	up := fakeUpstream(t, map[string]int{tokA: 429, tokB: 200})
	cfg.UpstreamBase = up.URL
	s := NewServer(cfg)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	req.Header.Set("authorization", "Bearer "+tokA)
	rec := httptest.NewRecorder()
	s.handleV1(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code %d body %s", rec.Code, rec.Body.String())
	}
	idB := s.mustAccountID(t, "sub-b")
	if got := rec.Header().Get("x-bridge-account"); got != idB {
		t.Fatalf("account header = %q want %q", got, idB)
	}
	if st := s.attempts.snapshot()[s.mustAccountID(t, "sub-a")]; st.Kind != kindRefused {
		t.Fatalf("refused account state = %+v", st)
	}
}

// Failover off -> the refusal is returned as-is.
func TestFailoverDisabledPassesRefusal(t *testing.T) {
	cfg := tempCfg(t)
	tokA := fakeJWT("sub-a", time.Now().Add(time.Hour).Unix())
	tokB := fakeJWT("sub-b", time.Now().Add(time.Hour).Unix())
	seedAccounts(t, cfg, Account{Label: "A", Sub: "sub-a", Token: tokA},
		Account{Label: "B", Sub: "sub-b", Token: tokB})
	if err := saveSettings(cfg.SettingsFile, Settings{Mode: ModeOff}); err != nil {
		t.Fatal(err)
	}
	up := fakeUpstream(t, map[string]int{tokA: 429, tokB: 200})
	cfg.UpstreamBase = up.URL
	s := NewServer(cfg)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	req.Header.Set("authorization", "Bearer "+tokA)
	rec := httptest.NewRecorder()
	s.handleV1(rec, req)
	if rec.Code != 429 {
		t.Fatalf("code %d want 429 passthrough", rec.Code)
	}
	if rec.Header().Get("x-bridge-account") != "" {
		t.Fatal("failed account must not be advertised as server")
	}
}

// Network failure is NOT a provider refusal: no failover, honest error.
func TestNetworkErrorDoesNotFailover(t *testing.T) {
	cfg := tempCfg(t)
	tokA := fakeJWT("sub-a", time.Now().Add(time.Hour).Unix())
	tokB := fakeJWT("sub-b", time.Now().Add(time.Hour).Unix())
	seedAccounts(t, cfg, Account{Label: "A", Sub: "sub-a", Token: tokA},
		Account{Label: "B", Sub: "sub-b", Token: tokB})

	// .invalid never resolves: dial fails before any HTTP status exists.
	cfg.UpstreamBase = "http://upstream.invalid:9"
	s := NewServer(cfg)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	req.Header.Set("authorization", "Bearer "+tokA)
	rec := httptest.NewRecorder()
	s.handleV1(rec, req)
	if rec.Code != 502 {
		t.Fatalf("code %d want 502", rec.Code)
	}
	var out struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Error.Code != "upstream_unreachable" {
		t.Fatalf("error code = %q body %s", out.Error.Code, rec.Body.String())
	}
	states := s.attempts.snapshot()
	if st := states[s.mustAccountID(t, "sub-a")]; st.Kind != kindNetwork {
		t.Fatalf("state = %+v want network", st)
	}
	if _, tried := states[s.mustAccountID(t, "sub-b")]; tried {
		t.Fatal("second account must not be tried on a network failure")
	}
}

func (s *Server) mustAccountID(t *testing.T, sub string) string {
	t.Helper()
	st, err := s.store()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range st.Accounts {
		if a.Sub == sub {
			return a.ID
		}
	}
	t.Fatalf("account %q not found", sub)
	return ""
}

func TestHandleV1RoutesByTokenAndPinsAccount(t *testing.T) {
	cfg := tempCfg(t)
	tokA := fakeJWT("sub-a", time.Now().Add(24*time.Hour).Unix())
	tokB := fakeJWT("sub-b", time.Now().Add(24*time.Hour).Unix())
	seedAccounts(t, cfg, Account{Label: "A", Sub: "sub-a", Token: tokA},
		Account{Label: "B", Sub: "sub-b", Token: tokB})
	s := NewServer(cfg)
	idB := s.mustAccountID(t, "sub-b")

	cases := []struct {
		path, key string
		want      int
	}{
		{"/v1/models", "", 401},
		{"/v1/models", "sk-nope", 401},
		{"/v1/models", tokA, 200},
		{"/v1/models", tokB, 200},
		{"/a/" + idB + "/v1/models", tokB, 200},
		{"/a/" + idB + "/v1/models", tokA, 401},
		{"/a/missing/v1/models", tokA, 404},
		{"/a/missing", tokA, 404},
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodGet, c.path, nil)
		if c.key != "" {
			req.Header.Set("authorization", "Bearer "+c.key)
		}
		rec := httptest.NewRecorder()
		s.handleV1(rec, req)
		if rec.Code != c.want {
			t.Fatalf("%s key=%q -> %d want %d", c.path, c.key, rec.Code, c.want)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("authorization", "Bearer "+tokA)
	rec := httptest.NewRecorder()
	s.handleV1(rec, req)
	var out struct {
		Object string                   `json:"object"`
		Data   []map[string]interface{} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Object != "list" || len(out.Data) != len(models) {
		t.Fatalf("object=%s n=%d", out.Object, len(out.Data))
	}
}

func TestAccountsAPI(t *testing.T) {
	cfg := tempCfg(t)
	tokA := fakeJWT("sub-a", time.Now().Add(time.Hour).Unix())
	seedAccounts(t, cfg, Account{Label: "A", Sub: "sub-a", Token: tokA},
		Account{Label: "B", Sub: "sub-b", Token: fakeJWT("sub-b", time.Now().Add(time.Hour).Unix())})
	s := NewServer(cfg)
	idA := s.mustAccountID(t, "sub-a")
	idB := s.mustAccountID(t, "sub-b")

	rec := httptest.NewRecorder()
	s.handleAccounts(rec, httptest.NewRequest(http.MethodPost, "/api/accounts/"+idB+"/default", nil))
	if rec.Code != 200 {
		t.Fatalf("default: %d %s", rec.Code, rec.Body.String())
	}
	if st, _ := s.store(); st.DefaultID != idB {
		t.Fatalf("default = %q", st.DefaultID)
	}

	rec = httptest.NewRecorder()
	s.handleAccounts(rec, httptest.NewRequest(http.MethodDelete, "/api/accounts/"+idB, nil))
	if rec.Code != 200 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	st, _ := s.store()
	if len(st.Accounts) != 1 || st.Accounts[0].ID != idA || st.DefaultID != idA {
		t.Fatalf("delete left %+v default=%q", st.Accounts, st.DefaultID)
	}
}

// No auth on the dashboard: the page renders for anyone who can reach the port,
// and /login just funnels to it.
func TestDashboardIsOpen(t *testing.T) {
	cfg := tempCfg(t)
	seedAccounts(t, cfg, Account{Label: "A", Sub: "sub-a",
		Token: fakeJWT("sub-a", time.Now().Add(time.Hour).Unix())})
	s := NewServer(cfg)

	rec := httptest.NewRecorder()
	s.handleDashboard(rec, httptest.NewRequest(http.MethodGet, "/dashboard", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "copy key") {
		t.Fatalf("dashboard: %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	s.handleLoginRedirect(rec, httptest.NewRequest(http.MethodGet, "/login", nil))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("/login: %d", rec.Code)
	}
}

// Credit status comes from GET /me and is cached so the dashboard stays fast.
func TestUsageMeAndCache(t *testing.T) {
	cfg := tempCfg(t)
	tok := fakeJWT("sub-a", time.Now().Add(time.Hour).Unix())
	seedAccounts(t, cfg, Account{Label: "A", Sub: "sub-a", Token: tok})

	var hits int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/me" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("authorization") != "Bearer "+tok {
			w.WriteHeader(401)
			return
		}
		hits++
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"handle":"edu","tier":"new","lane":"standard",
			"allowance_credits":4000,"remaining_credits_today":3988,
			"cap_usd_today":0.3,"remaining_usd_today":0.299096,"credit_usd":0,
			"premium_credits":0,"refill_at":"2026-12-05T00:00:00.000Z"}`))
	}))
	defer up.Close()
	cfg.UpstreamBase = up.URL
	s := NewServer(cfg)
	acc := &Account{ID: "a1", Token: tok}

	e := s.usageFor(context.Background(), acc, false)
	if e.err != "" || e.usage == nil {
		t.Fatalf("usage err=%q", e.err)
	}
	u := e.usage
	if u.Allowance != 4000 || u.Remaining != 3988 || u.Tier != "new" {
		t.Fatalf("parsed usage = %+v", u)
	}
	if _, err := time.Parse(time.RFC3339, u.RefillAt); err != nil {
		t.Fatalf("refill_at not RFC3339: %q", u.RefillAt)
	}

	s.usageFor(context.Background(), acc, false)
	if hits != 1 {
		t.Fatalf("/me called %d times, want 1 (cache miss only)", hits)
	}
	s.usageFor(context.Background(), acc, true)
	if hits != 2 {
		t.Fatalf("force refresh should hit /me again, hits=%d", hits)
	}

	d := s.data(false)
	if len(d.Accounts) != 1 || d.Accounts[0].Credits != 3988 || d.Accounts[0].CredPct != 99 {
		t.Fatalf("dashboard usage = %+v", d.Accounts)
	}
}

// A conversation stays on the account it started on, otherwise every turn looks
// like account rotation to free-pi.
func TestLoadBalanceIsStickyPerConversation(t *testing.T) {
	cfg := tempCfg(t)
	tokA := fakeJWT("sub-a", time.Now().Add(time.Hour).Unix())
	tokB := fakeJWT("sub-b", time.Now().Add(time.Hour).Unix())
	seedAccounts(t, cfg, Account{Label: "A", Sub: "sub-a", Token: tokA},
		Account{Label: "B", Sub: "sub-b", Token: tokB})
	if err := saveSettings(cfg.SettingsFile, Settings{Mode: ModeLoadBalance}); err != nil {
		t.Fatal(err)
	}
	up := fakeUpstream(t, map[string]int{tokA: 200, tokB: 200})
	cfg.UpstreamBase = up.URL
	s := NewServer(cfg)

	call := func(sid string) string {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
		req.Header.Set("authorization", "Bearer "+tokA)
		req.Header.Set("x-session-id", sid)
		rec := httptest.NewRecorder()
		s.handleV1(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", sid, rec.Code, rec.Body.String())
		}
		return rec.Header().Get("x-bridge-account")
	}

	one := call("conv-1")
	for i := 0; i < 5; i++ {
		if got := call("conv-1"); got != one {
			t.Fatalf("conversation moved accounts: %q then %q", one, got)
		}
	}
	two := call("conv-2")
	if two == one {
		t.Fatal("two conversations landed on the same account; loadbalance not spreading")
	}
}

// Each account gets its own stable upstream session id — never shared.
func TestSessionIDPerAccount(t *testing.T) {
	a := sessionIDForAccount("acct-a")
	b := sessionIDForAccount("acct-b")
	if a == b {
		t.Fatal("two accounts share one x-session-id")
	}
	if a != sessionIDForAccount("acct-a") {
		t.Fatal("session id not stable for the same account")
	}
	if len(a) != 36 || a[8] != '-' || a[13] != '-' || a[18] != '-' || a[23] != '-' {
		t.Fatalf("not uuid-shaped: %q", a)
	}
}

// Free-pi refuses images at account level, so the bridge must say so locally —
// with a machine-readable code a harness can branch on.
func TestImageInputRejectedLocally(t *testing.T) {
	cfg := tempCfg(t)
	tok := fakeJWT("sub-a", time.Now().Add(time.Hour).Unix())
	seedAccounts(t, cfg, Account{Label: "A", Sub: "sub-a", Token: tok})
	up := fakeUpstream(t, map[string]int{tok: 200})
	cfg.UpstreamBase = up.URL
	s := NewServer(cfg)

	body := `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":[` +
		`{"type":"text","text":"what is this"},` +
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,AAA"}}]}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	s.handleV1(rec, req)
	if rec.Code != 400 {
		t.Fatalf("image accepted: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Error.Code != "image_input_not_allowed" {
		t.Fatalf("code = %q", out.Error.Code)
	}

	// Text-only body still goes through.
	rec = httptest.NewRecorder()
	s.handleV1(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code == 400 {
		t.Fatalf("text request rejected: %s", rec.Body.String())
	}
}

// /v1/models must advertise the truth so a harness can skip images up front.
func TestModelsAdvertiseCapabilities(t *testing.T) {
	m := modelsJSON(false)
	data := m["data"].([]map[string]any)
	if len(data) == 0 {
		t.Fatal("empty catalog")
	}
	caps := data[0]["capabilities"].(map[string]bool)
	if caps["vision"] {
		t.Fatal("vision advertised while free tier refuses it")
	}
	if data[0]["supports_vision"] != false {
		t.Fatal("supports_vision must be false")
	}
	arch := data[0]["architecture"].(map[string]any)
	if mods := arch["input_modalities"].([]string); len(mods) != 1 || mods[0] != "text" {
		t.Fatalf("input_modalities = %v", mods)
	}
	if caps["tools"] != true {
		t.Fatal("tools should be advertised")
	}
	if modelsJSON(true)["data"].([]map[string]any)[0]["capabilities"].(map[string]bool)["vision"] != true {
		t.Fatal("AllowImages should flip vision to true")
	}
}

// `text/<model>` alias: text-only id for harnesses that trust capability
// metadata, forwarded upstream as the real model.
func TestTextAliasRewritesModel(t *testing.T) {
	cfg := tempCfg(t)
	tok := fakeJWT("sub-a", time.Now().Add(time.Hour).Unix())
	seedAccounts(t, cfg, Account{Label: "A", Sub: "sub-a", Token: tok})

	var seen string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var probe struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&probe)
		seen = probe.Model
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer up.Close()
	cfg.UpstreamBase = up.URL
	s := NewServer(cfg)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"text/deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	s.handleV1(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code %d %s", rec.Code, rec.Body.String())
	}
	if seen != "deepseek-v4.1-flash" {
		t.Fatalf("upstream got model %q, want deepseek-v4.1-flash", seen)
	}
}

func TestOpaqueTextAlias(t *testing.T) {
	if got := resolveTextAlias("text/ds41"); got != "deepseek-v4.1-flash" {
		t.Fatalf("opaque alias -> %q", got)
	}
	if got := resolveTextAlias("text/glm-5.3-flash"); got != "glm-5.3-flash" {
		t.Fatalf("passthrough alias -> %q", got)
	}
}
