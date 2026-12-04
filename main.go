package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed web/*.html
var webFS embed.FS

type Config struct {
	Bind          string
	Port          int
	UpstreamBase  string
	ClientVersion string
	AccountsFile  string
	LegacyTokens  string // pre-multi-account token.json, imported once
	PassFile      string
	Password      string
	PublicBase    string // base URL advertised to routers (dashboard copies this)
	SettingsFile  string
	AllowImages   bool   // pass image input through instead of rejecting it locally
	Mode          string // env seed for settings.json on first start
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func loadConfig() Config {
	home, _ := os.UserHomeDir()
	dir := envOr("FP_STATE_DIR", filepath.Join(home, ".free-pi-bridge"))
	def := Config{
		Bind:          envOr("FP_BIND", "0.0.0.0"),
		UpstreamBase:  envOr("FP_UPSTREAM", "https://api.freepi.ai"),
		ClientVersion: envOr("FP_CLIENT_VERSION", "0.6.30"),
		AccountsFile:  envOr("FP_ACCOUNTS_FILE", filepath.Join(dir, "accounts.json")),
		LegacyTokens:  envOr("FP_TOKEN_FILE", filepath.Join(dir, "token.json")),
		PublicBase:    os.Getenv("FP_PUBLIC_BASE"),
		SettingsFile:  envOr("FP_SETTINGS_FILE", filepath.Join(dir, "settings.json")),
		AllowImages:   envOr("FP_ALLOW_IMAGES", "0") == "1",
		Mode:          envOr("FP_MODE", envOr("FP_FAILOVER", "1")),
	}
	def.Port = atoi(envOr("FP_PORT", "8901"), 8901)
	flag.StringVar(&def.Bind, "bind", def.Bind, "listen address")
	flag.IntVar(&def.Port, "port", def.Port, "listen port")
	flag.StringVar(&def.UpstreamBase, "upstream", def.UpstreamBase, "free-pi API base")
	flag.StringVar(&def.AccountsFile, "accounts-file", def.AccountsFile, "accounts store")
	flag.StringVar(&def.PublicBase, "public-base", def.PublicBase, "base URL advertised to routers")
	flag.Parse()
	if def.Mode == "1" || def.Mode == "" {
		def.Mode = ModeFailover
	} else if def.Mode == "0" {
		def.Mode = ModeOff
	}
	if !validMode(def.Mode) {
		def.Mode = ModeFailover
	}
	if def.PublicBase == "" {
		def.PublicBase = fmt.Sprintf("http://localhost:%d/v1", def.Port)
	}
	return def
}

type Flow struct {
	mu      sync.Mutex
	mode    string
	label   string
	url     string
	code    string
	status  string // "" | pending | done | error
	err     string
	account string
	started time.Time
	cancel  context.CancelFunc
}

func (f *Flow) snapshot() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return map[string]string{"mode": f.mode, "label": f.label, "url": f.url,
		"code": f.code, "status": f.status, "error": f.err, "account": f.account}
}

func (f *Flow) set(mode, label, url, code, status, errText string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mode, f.label, f.url, f.code, f.status, f.err = mode, label, url, code, status, errText
	if status != "done" {
		f.account = ""
	}
	f.started = time.Now()
}

type Server struct {
	cfg  Config
	up   *Upstream
	flow Flow

	attempts attemptLog
	usage    usageCache
	stick    stickTable
	lbSeq    uint64

	mu       sync.Mutex
	sessions map[string]time.Time
}

func NewServer(cfg Config) *Server {
	return &Server{cfg: cfg, up: NewUpstream(cfg.UpstreamBase, cfg.ClientVersion),
		sessions: map[string]time.Time{}}
}

var (
	models = []Model{
		{"deepseek-v4.1-flash", "DeepSeek V4.1 Flash", 420000, true, true},
		{"deepseek-v4-flash", "DeepSeek V4 Flash", 420000, false, true},
		{"deepseek-v4.1-flash-600tps", "DeepSeek V4.1 Flash 600tps", 200000, false, true},
		{"glm-5.3-flash", "GLM 5.3 Flash", 420000, false, true},
		{"hy4-flash", "Hunyuan 4 Flash", 420000, false, false},
		{"ling-3.1-flash", "Ling 3.1 Flash", 420000, false, false},
		{"ling-3.0-flash", "Ling 3.0 Flash", 262144, false, false},
		{"solar-mini-4", "Solar Mini 4", 420000, false, false},
		{"qwen3.7-flash", "Qwen 3.7 Flash", 185000, false, false},
		{"gpt-oss-20b", "GPT-OSS 20B", 131072, false, false},
	}
	lp, _ = template.ParseFS(webFS, "web/*.html")
)

type Model struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Context   int    `json:"context_length"`
	Vision    bool   `json:"vision"`
	Reasoning bool   `json:"reasoning"`
}

func (m Model) caps() map[string]bool {
	c := map[string]bool{}
	if m.Vision {
		c["vision"] = true
	}
	if m.Reasoning {
		c["reasoning"] = true
	}
	return c
}

// ---- store access ----

func (s *Server) store() (*Store, error) {
	st, err := loadStore(s.cfg.AccountsFile)
	if err != nil {
		return nil, err
	}
	if st.migrateLegacy(s.cfg.LegacyTokens) {
		_ = saveStore(s.cfg.AccountsFile, st)
	}
	return st, nil
}

// rootURL strips the trailing /v1 from the advertised base so per-account URLs
// can be built from it.
func (s *Server) rootURL() string {
	return strings.TrimSuffix(strings.TrimRight(s.cfg.PublicBase, "/"), "/v1")
}

func (s *Server) accountBase(id string) string {
	return s.rootURL() + "/a/" + id + "/v1"
}

// ---- pages ----

type AccountView struct {
	ID       string
	Label    string
	Sub      string
	Expires  string
	DaysLeft int
	Default  bool
	APIKey   string
	Base     string

	LastKind  string
	LastCode  int
	LastError string
	LastAt    string

	Credits   int64
	Allowance int64
	CredPct   int
	Tier      string
	USDLeft   float64
	USDCap    float64
	Refill    string
	UsageErr  string
}

type pageData struct {
	PublicBase  string
	Port        int
	Accounts    []AccountView
	Models      []Model
	Error       string
	Mode        string
	Failover5xx bool
}

func (s *Server) data(forceUsage bool) pageData {
	d := pageData{PublicBase: s.cfg.PublicBase, Port: s.cfg.Port, Models: models}
	st, err := s.store()
	if err != nil {
		d.Error = err.Error()
		return d
	}
	defID := ""
	if a := st.def(); a != nil {
		defID = a.ID
	}
	set, _ := s.settings()
	states := s.attempts.snapshot()
	d.Mode, d.Failover5xx = set.Mode, set.Failover5xx
	for _, a := range st.Accounts {
		v := AccountView{ID: a.ID, Label: a.Label, Sub: a.Sub, Default: a.ID == defID,
			APIKey: a.Token, Base: s.accountBase(a.ID)}
		if exp, ok := jwtExp(a.Token); ok {
			v.Expires = exp.Format("2006-01-02 15:04 MST")
			v.DaysLeft = int(time.Until(exp).Hours() / 24)
		}
		if st, ok := states[a.ID]; ok {
			v.LastKind, v.LastCode, v.LastError, v.LastAt = string(st.Kind), st.Code, st.Error, st.At
		}
		if v.Sub == "" {
			v.Sub = jwtSub(a.Token)
		}
		if v.Label == "" || v.Label == v.Sub || len(v.Label) > 28 {
			// Default label is the account sub (a UUID): show something human.
			v.Label = "akun " + a.ID[:6]
		}
		d.Accounts = append(d.Accounts, v)
	}

	// Credit status comes from GET /me; fan out so a slow account does not
	// block the page, and let the cache absorb repeated renders.
	var wg sync.WaitGroup
	for i := range d.Accounts {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			acc := st.byID(d.Accounts[i].ID)
			if acc == nil {
				return
			}
			e := s.usageFor(context.Background(), acc, forceUsage)
			if e.err != "" {
				d.Accounts[i].UsageErr = e.err
				return
			}
			if e.usage == nil {
				return
			}
			u := e.usage
			d.Accounts[i].Credits = u.Remaining
			d.Accounts[i].Allowance = u.Allowance
			d.Accounts[i].Tier = u.Tier
			d.Accounts[i].USDLeft = u.RemainingUSD
			d.Accounts[i].USDCap = u.CapUSD
			d.Accounts[i].Refill = shortTime(u.RefillAt)
			if u.Allowance > 0 {
				d.Accounts[i].CredPct = int(float64(u.Remaining) / float64(u.Allowance) * 100)
			}
		}(i)
	}
	wg.Wait()
	return d
}

// shortTime renders free-pi's RFC3339 refill stamp as HH:MM UTC date-free when
// it is today, so the dashboard stays readable.
func shortTime(s string) string {
	if s == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return s
	}
	return t.UTC().Format("02 Jan 15:04 UTC")
}

func render(w http.ResponseWriter, name string, d any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := lp.ExecuteTemplate(w, name, d); err != nil {
		log.Printf("template %s: %v", name, err)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// ---- handlers: dashboard ----

// No auth on the dashboard: whoever can reach the port gets the page. Bind to
// 127.0.0.1 (FP_BIND) if that port is not on a trusted network.
func (s *Server) handleLoginRedirect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	render(w, "dash.html", s.data(r.URL.Query().Get("refresh") == "1"))
}

func modelsWithCaps() []map[string]any {
	out := make([]map[string]any, 0, len(models))
	for _, m := range models {
		out = append(out, map[string]any{"id": m.ID, "name": m.Name,
			"context_length": m.Context, "caps": m.caps()})
	}
	return out
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	d := s.data(false)
	accts := make([]map[string]any, 0, len(d.Accounts))
	for _, a := range d.Accounts {
		accts = append(accts, map[string]any{"id": a.ID, "label": a.Label, "sub": a.Sub,
			"expires": a.Expires, "daysLeft": a.DaysLeft, "default": a.Default,
			"apiKey": a.APIKey, "base": a.Base,
			"credits": map[string]any{
				"remaining": a.Credits, "allowance": a.Allowance, "percent": a.CredPct,
				"tier": a.Tier, "usd_left": a.USDLeft, "usd_cap": a.USDCap,
				"refill_at": a.Refill, "error": a.UsageErr,
			}})
	}
	out := map[string]any{
		"accounts":   accts,
		"publicBase": d.PublicBase,
		"models":     modelsWithCaps(),
		"flow":       s.flow.snapshot(),
	}
	if set, err := s.settings(); err == nil {
		out["settings"] = set
	}
	out["attempts"] = s.attempts.snapshot()
	if d.Error != "" {
		out["error"] = d.Error
	}
	writeJSON(w, 200, out)
}

// ---- handlers: sign-in flow (one pending flow, per account label) ----

func (s *Server) handleStartLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Mode  string `json:"mode"`
		Label string `json:"label"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&body)
	if body.Mode != "device" {
		body.Mode = "connect"
	}
	label := strings.TrimSpace(body.Label)
	if label == "" {
		label = "account"
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.flow.mu.Lock()
	if s.flow.cancel != nil {
		s.flow.cancel()
	}
	s.flow.cancel = cancel
	s.flow.mu.Unlock()

	var signin *Signin
	var err error
	if body.Mode == "device" {
		signin, err = s.up.StartDevice(ctx)
	} else {
		signin, err = s.up.StartConnect(ctx)
	}
	if err != nil {
		s.flow.set(body.Mode, label, "", "", "error", err.Error())
		writeJSON(w, 502, map[string]string{"error": err.Error()})
		return
	}
	if err := s.up.Consent(ctx, signin.SessionID); err != nil {
		cancel()
		s.flow.set(signin.Mode, label, signin.URL, signin.Code, "error", err.Error())
		writeJSON(w, 502, map[string]string{"error": err.Error()})
		return
	}
	s.flow.set(signin.Mode, label, signin.URL, signin.Code, "pending", "")

	go func() {
		tok, err := s.up.Poll(ctx, signin, nil)
		if err != nil {
			s.flow.set(signin.Mode, label, signin.URL, signin.Code, "error", err.Error())
			return
		}
		st, err := loadStore(s.cfg.AccountsFile)
		if err != nil {
			s.flow.set(signin.Mode, label, signin.URL, signin.Code, "error", err.Error())
			return
		}
		acc, _ := st.upsert(Account{Label: label, Sub: jwtSub(tok), Token: tok,
			ObtainedAt: time.Now().UTC().Format(time.RFC3339), SessionID: signin.SessionID})
		if err := saveStore(s.cfg.AccountsFile, st); err != nil {
			s.flow.set(signin.Mode, label, signin.URL, signin.Code, "error", err.Error())
			return
		}
		s.flow.mu.Lock()
		s.flow.account = acc.ID
		s.flow.mu.Unlock()
		s.flow.set(signin.Mode, label, "", "", "done", "")
		log.Printf("sign-in ok (%s, label %q) -> account %s", signin.Mode, label, acc.ID)
		if _, uerr := s.up.Me(context.Background(), tok); uerr == nil {
			s.usageFor(context.Background(), &acc, true)
		}
	}()
	writeJSON(w, 200, map[string]string{"mode": signin.Mode, "url": signin.URL,
		"code": signin.Code, "label": label})
}

func (s *Server) handleLoginStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.flow.snapshot())
}

// ---- handlers: account management ----

// handleAccounts acts on /api/accounts[/<id>[/<action>]].
func (s *Server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/accounts"), "/"), "/")
	id, action := "", ""
	if len(parts) > 0 {
		id = parts[0]
	}
	if len(parts) > 1 {
		action = parts[1]
	}

	if id == "" && r.Method == http.MethodGet {
		st, err := s.store()
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"accounts": st.Accounts, "default": st.DefaultID})
		return
	}
	if id == "" {
		writeJSON(w, 400, map[string]string{"error": "account id required"})
		return
	}

	st, err := s.store()
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	acc := st.byID(id)
	if acc == nil {
		writeJSON(w, 404, map[string]string{"error": "account not found"})
		return
	}

	switch {
	case action == "" && r.Method == http.MethodDelete:
		st.remove(id)
		if err := saveStore(s.cfg.AccountsFile, st); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		log.Printf("account %s deleted", id)
		writeJSON(w, 200, map[string]any{"deleted": id})
	case action == "default":
		st.DefaultID = id
		if err := saveStore(s.cfg.AccountsFile, st); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"default": id})
	case action == "usage":
		e := s.usageFor(r.Context(), acc, true)
		if e.err != "" {
			writeJSON(w, 502, map[string]string{"error": e.err})
			return
		}
		writeJSON(w, 200, e.usage)
	case action == "reset":
		n, err := s.up.ResetSessions(r.Context(), acc.Token)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		log.Printf("account %s session reset: released %d", id, n)
		writeJSON(w, 200, map[string]any{"released": n})
	default:
		writeJSON(w, 400, map[string]string{"error": "unknown action"})
	}
}

// ---- OpenAI-compatible surface ----

// modelsJSON advertises what the free tier can actually do. Free-pi answers
// image input with 403 image_input_not_allowed (account-level, every model), so
// vision is declared false here; harnesses that read capabilities skip images
// instead of sending them and eating a 403.
func modelsJSON(allowImages bool) map[string]any {
	data := make([]map[string]any, 0, len(models))
	for _, m := range models {
		data = append(data, map[string]any{
			"id": m.ID, "object": "model", "owned_by": "free-pi", "name": m.Name,
			"context_length": m.Context,
			"capabilities": map[string]bool{
				"vision": allowImages, "tools": true, "reasoning": m.Reasoning,
			},
			// OpenRouter / LiteLLM / 9router-compatible spellings of the same fact
			"input_modalities": []string{"text"},
			"architecture":     map[string]any{"input_modalities": []string{"text"}, "output_modalities": []string{"text"}},
			"supports_vision":  allowImages,
		})
	}
	return map[string]any{"object": "list", "data": data}
}

// splitAccountPath turns /a/<id>/v1/foo into (/v1/foo, id) and leaves plain
// /v1/foo with an empty id. "" means the path is not an API path at all.
func splitAccountPath(p string) (path, id string) {
	if strings.HasPrefix(p, "/a/") {
		rest := strings.TrimPrefix(p, "/a/")
		i := strings.Index(rest, "/")
		if i < 0 {
			return "", ""
		}
		id, p = rest[:i], rest[i:]
	}
	if p != "/v1" && !strings.HasPrefix(p, "/v1/") {
		return "", ""
	}
	return p, id
}

// classify decides whether an upstream result should burn another account.
// Account-level refusals (401/402/403/409/429) failover. A vendor 5xx only
// fails over when explicitly enabled, because it usually means "model dead",
// not "account refused". Network failures are never failover material.
func classify(code int, failover5xx bool) attemptKind {
	switch code {
	case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden,
		http.StatusConflict, http.StatusTooManyRequests:
		return kindRefused
	}
	if code >= 500 && failover5xx {
		return kindRefused
	}
	if code >= 500 {
		return kindVendor
	}
	return kindVendor
}

// pick resolves who serves the request and, when failover is on, appends the
// other accounts as fallbacks. Order is stable (chosen account first, then
// registration order): picking/rotating accounts is the router's job, not ours.
func (s *Server) pick(st *Store, key, wantID, convKey string) ([]*Account, int, string) {
	byTok := st.byToken(key)
	if wantID != "" {
		acc := st.byID(wantID)
		if acc == nil {
			return nil, 404, "account not found"
		}
		if byTok != nil && byTok.ID == acc.ID {
			return []*Account{acc}, 0, ""
		}
		return nil, 401, "invalid api key for this account"
	}
	if byTok == nil {
		return nil, 401, "free-pi bridge: send an account api key (copy it from the dashboard)"
	}
	set, err := s.settings()
	if err != nil {
		set = defaultSettings()
	}
	switch set.Mode {
	case ModeOff:
		return []*Account{byTok}, 0, ""
	case ModeLoadBalance:
		// Sticky: one conversation keeps one account, otherwise every turn
		// could look like account rotation to the vendor.
		if id, ok := s.stick.get(convKey); ok {
			if acc := st.byID(id); acc != nil {
				return s.chainFrom(st, acc), 0, ""
			}
		}
		acc := s.nextAccount(st)
		s.stick.put(convKey, acc.ID)
		return s.chainFrom(st, acc), 0, ""
	default: // failover
		return s.chainFrom(st, byTok), 0, ""
	}
}

// nextAccount returns where the round-robin currently points.
func (s *Server) nextAccount(st *Store) *Account {
	n := atomic.AddUint64(&s.lbSeq, 1) - 1
	return &st.Accounts[int(n%uint64(len(st.Accounts)))]
}

// chainFrom puts first at the front and appends every other account in
// registration order, so a refusal still falls through to a working account.
func (s *Server) chainFrom(st *Store, first *Account) []*Account {
	out := []*Account{first}
	for i := range st.Accounts {
		if st.Accounts[i].ID != first.ID {
			out = append(out, &st.Accounts[i])
		}
	}
	return out
}

func (s *Server) upstreamRequest(r *http.Request, acc *Account, path string, body []byte) (*http.Response, error) {
	target := s.up.Base + path
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(body))
	for _, h := range []string{"content-type", "accept"} {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	req.Header.Set("authorization", "Bearer "+acc.Token)
	req.Header.Set("user-agent", "free-pi-cli/"+s.cfg.ClientVersion)
	req.Header.Set("x-client-version", s.cfg.ClientVersion)
	req.Header.Set("x-session-id", sessionIDForAccount(acc.ID))
	return (&http.Client{}).Do(req)
}

// handleV1 serves /v1/* (account picked by bearer) and /a/<id>/v1/* (pinned
// account). On a refusal from one account it retries the next one; a started
// 200 stream is never replayed.
func (s *Server) handleV1(w http.ResponseWriter, r *http.Request) {
	path, wantID := splitAccountPath(r.URL.Path)
	if path == "" {
		writeJSON(w, 404, map[string]string{"error": "expected /v1/... or /a/<account>/v1/..."})
		return
	}

	st, err := s.store()
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": "read body: " + err.Error()})
		return
	}

	// `text/<model>` is the text-only alias: a harness (or a router that
	// carries its own capability matrix) can pick an id that never claims
	// vision, while the bridge forwards the real model id upstream.
	if id := modelInBody(body); strings.HasPrefix(id, "text/") {
		body, err = rewriteModel(body, resolveTextAlias(id))
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": "bad model field: " + err.Error()})
			return
		}
	}

	// Free-pi refuses image input at account level (403 image_input_not_allowed),
	// so answer locally: a harness gets a deterministic 400 code instead of
	// spending a request to learn the same thing from a 403.
	if !s.cfg.AllowImages && hasImageInput(body) {
		writeJSON(w, 400, map[string]any{"error": map[string]any{
			"message": "free-pi free tier accepts text only; send no image parts (set FP_ALLOW_IMAGES=1 to forward anyway)",
			"code":    "image_input_not_allowed",
			"type":    "invalid_request_error"}})
		return
	}

	candidates, status, msg := s.pick(st, bearer(r), wantID, conversationKey(r, body))
	if status != 0 {
		writeJSON(w, status, map[string]any{"error": map[string]string{
			"message": msg, "code": "unauthorized"}})
		return
	}

	// Catalog is static: the vendor has no /v1/models.
	if strings.TrimSuffix(path, "/") == "/v1/models" {
		w.Header().Set("x-bridge-account", candidates[0].ID)
		writeJSON(w, 200, modelsJSON(s.cfg.AllowImages))
		return
	}

	set, err := s.settings()
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "settings: " + err.Error()})
		return
	}

	var (
		lastStatus int
		lastRaw    []byte
		lastCT     string
		lastErr    error
		lastKind   attemptKind
	)
	for i, acc := range candidates {
		resp, err := s.upstreamRequest(r, acc, path, body)
		if err != nil {
			// Transport failure = our side (DNS/TCP/TLS/timeout). Never fail
			// over on this: a dead uplink must not look like a rejected account.
			s.attempts.set(acc.ID, attemptState{Kind: kindNetwork, Error: err.Error()})
			log.Printf("unreachable (account %s): %v — no failover", acc.ID, err)
			writeJSON(w, 502, map[string]any{"error": map[string]string{
				"message": "free-pi bridge: cannot reach upstream (network): " + err.Error(),
				"code":    "upstream_unreachable"}})
			return
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			s.attempts.set(acc.ID, attemptState{Kind: kindOK, Code: resp.StatusCode})
			w.Header().Set("x-bridge-account", acc.ID)
			for _, h := range []string{"content-type", "cache-control"} {
				if v := resp.Header.Get(h); v != "" {
					w.Header().Set(h, v)
				}
			}
			w.WriteHeader(resp.StatusCode)
			fl, canFlush := w.(http.Flusher)
			buf := make([]byte, 32*1024)
			defer resp.Body.Close()
			for {
				n, rerr := resp.Body.Read(buf)
				if n > 0 {
					if _, werr := w.Write(buf[:n]); werr != nil {
						return
					}
					if canFlush {
						fl.Flush()
					}
				}
				if rerr != nil {
					return
				}
			}
		}

		lastStatus = resp.StatusCode
		lastCT = resp.Header.Get("content-type")
		lastRaw, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		lastErr = nil
		lastKind = classify(resp.StatusCode, set.Failover5xx)
		s.attempts.set(acc.ID, attemptState{Kind: lastKind, Code: resp.StatusCode,
			Error: snippet(lastRaw)})

		if lastKind != kindRefused || i == len(candidates)-1 {
			break
		}
		if resp.StatusCode == http.StatusConflict {
			// 409 concurrent_session: free this account's slot, then move on.
			if n, rerr := s.up.ResetSessions(r.Context(), acc.Token); rerr == nil {
				log.Printf("failover: account %s reset, released %d session(s)", acc.ID, n)
			}
		}
		log.Printf("failover: account %s refused HTTP %d, trying %s", acc.ID, resp.StatusCode,
			candidates[i+1].ID)
	}

	if lastStatus == 0 {
		writeJSON(w, 502, map[string]string{"error": "upstream: " + errText(lastErr)})
		return
	}
	if lastKind == kindVendor {
		log.Printf("vendor error HTTP %d passed through (no failover)", lastStatus)
	}
	if lastCT != "" {
		w.Header().Set("content-type", lastCT)
	}
	w.WriteHeader(lastStatus)
	_, _ = w.Write(lastRaw)
}

func errText(err error) string {
	if err == nil {
		return "no account could serve the request"
	}
	return err.Error()
}

func bearer(r *http.Request) string {
	h := r.Header.Get("authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func (s *Server) settings() (Settings, error) {
	return loadSettings(s.cfg.SettingsFile)
}

// handleSettings reads or flips the runtime knobs: failover on/off and whether a
// vendor 5xx also counts as "try the next account".
func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	set, err := s.settings()
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	if r.Method == http.MethodPost {
		var body struct {
			Mode        *string `json:"mode"`
			Failover    *bool   `json:"failover"` // legacy alias
			Failover5xx *bool   `json:"failover_5xx"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&body); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		if body.Mode != nil {
			if !validMode(*body.Mode) {
				writeJSON(w, 400, map[string]string{"error": "mode must be off, failover or loadbalance"})
				return
			}
			set.Mode = *body.Mode
		} else if body.Failover != nil {
			if *body.Failover {
				set.Mode = ModeFailover
			} else {
				set.Mode = ModeOff
			}
		}
		if body.Failover5xx != nil {
			set.Failover5xx = *body.Failover5xx
		}
		if err := saveSettings(s.cfg.SettingsFile, set); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		log.Printf("settings: mode=%s failover_5xx=%v", set.Mode, set.Failover5xx)
	}
	writeJSON(w, 200, map[string]any{"settings": set, "attempts": s.attempts.snapshot()})
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
	})
	mux.HandleFunc("/login", s.handleLoginRedirect)
	mux.HandleFunc("/logout", s.handleLoginRedirect)
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		st, _ := s.store()
		n := 0
		if st != nil {
			n = len(st.Accounts)
		}
		writeJSON(w, 200, map[string]any{"ok": true, "accounts": n,
			"session": s.up.SessionID})
	})
	mux.HandleFunc("/dashboard", s.handleDashboard)
	mux.HandleFunc("/api/status", s.handleStatus)
	mux.HandleFunc("/api/login/start", s.handleStartLogin)
	mux.HandleFunc("/api/login/status", s.handleLoginStatus)
	mux.HandleFunc("/api/accounts", s.handleAccounts)
	mux.HandleFunc("/api/accounts/", s.handleAccounts)
	mux.HandleFunc("/api/settings", s.handleSettings)
	mux.HandleFunc("/v1/", s.handleV1)
	mux.HandleFunc("/a/", s.handleV1)
	return logRequests(mux)
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1/") && !strings.HasPrefix(r.URL.Path, "/a/") {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		next.ServeHTTP(w, r)
		log.Printf("%s %s (%s)", r.Method, r.URL.Path, time.Since(start).Round(time.Millisecond))
	})
}

func main() {
	cfg := loadConfig()
	st, err := loadStore(cfg.AccountsFile)
	if err != nil {
		log.Fatalf("accounts: %v", err)
	}
	if st.migrateLegacy(cfg.LegacyTokens) {
		if err := saveStore(cfg.AccountsFile, st); err != nil {
			log.Fatalf("accounts: %v", err)
		}
		log.Printf("imported legacy token from %s", cfg.LegacyTokens)
	}
	if len(st.Accounts) == 0 {
		log.Printf("no accounts yet — sign in from the dashboard")
	}
	set, err := loadSettings(cfg.SettingsFile)
	if err != nil {
		log.Fatalf("settings: %v", err)
	}
	if _, statErr := os.Stat(cfg.SettingsFile); errors.Is(statErr, os.ErrNotExist) {
		set = defaultSettings()
		set.Mode = cfg.Mode
		if err := saveSettings(cfg.SettingsFile, set); err != nil {
			log.Fatalf("settings: %v", err)
		}
	}
	addr := net.JoinHostPort(cfg.Bind, strconv.Itoa(cfg.Port))
	log.Printf("free-pi bridge on http://%s  accounts: %d  mode: %s  dashboard: no auth",
		addr, len(st.Accounts), set.Mode)
	log.Printf("advertised base URL: %s   accounts file: %s", cfg.PublicBase, cfg.AccountsFile)
	err = http.ListenAndServe(addr, NewServer(cfg).routes())
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

// MARKER-TEST

// hasImageInput reports whether a chat request carries any image part, whatever
// the client called it (OpenAI image_url, Responses input_image, bare image).
func hasImageInput(body []byte) bool {
	if len(body) == 0 || !bytes.Contains(body, []byte(`"image`)) && !bytes.Contains(body, []byte(`"input_image"`)) {
		return false
	}
	var payload struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	for _, msg := range payload.Messages {
		if len(msg.Content) == 0 || msg.Content[0] != '[' {
			continue
		}
		var parts []map[string]json.RawMessage
		if json.Unmarshal(msg.Content, &parts) != nil {
			continue
		}
		for _, p := range parts {
			var kind string
			if v, ok := p["type"]; ok {
				_ = json.Unmarshal(v, &kind)
			}
			switch kind {
			case "image_url", "input_image", "image":
				return true
			}
		}
	}
	return false
}

// modelInBody pulls just the model id out of a chat request.
func modelInBody(body []byte) string {
	var probe struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(body, &probe) != nil {
		return ""
	}
	return probe.Model
}

// rewriteModel swaps the model id while leaving everything else intact.
func rewriteModel(body []byte, model string) ([]byte, error) {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	repl, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	payload["model"] = repl
	return json.Marshal(payload)
}

// textAliases are opaque ids: routers that infer capabilities from the model
// name (9router does substring matching against its own matrix) would otherwise
// keep advertising vision. Opaque names fall back to the catalog entry, which
// says vision:false.
var textAliases = map[string]string{
	"text/ds41":   "deepseek-v4.1-flash",
	"text/ds4":    "deepseek-v4-flash",
	"text/ds41q":  "deepseek-v4.1-flash-600tps",
	"text/glm53":  "glm-5.3-flash",
	"text/hy4":    "hy4-flash",
	"text/ling31": "ling-3.1-flash",
	"text/ling30": "ling-3.0-flash",
	"text/solar4": "solar-mini-4",
	"text/qwen37": "qwen3.7-flash",
	"text/oss20b": "gpt-oss-20b",
}

func resolveTextAlias(id string) string {
	if real, ok := textAliases[id]; ok {
		return real
	}
	return strings.TrimPrefix(id, "text/")
}
