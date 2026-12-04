# free-pi-bridge KNOWLEDGE BASE

**Score:** 9/24 — domain berbeda dari skrip Python root; 8 file Go, 2.025 LOC, 25 deklarasi exported, `go.mod` sendiri, hotspot `main.go` 868 baris.

## OVERVIEW
Modul Go `freepi-bridge` (go 1.24): proxy OpenAI-compatible + dashboard multi-akun untuk `api.freepi.ai`. Integrasi router sengaja manual; bridge hanya memberi base URL dan JWT.

## WHERE TO LOOK
| Task | Location | Notes |
|------|----------|-------|
| Routing endpoint | `main.go:790` `routes()` | `/dashboard`, `/api/*`, `/v1/`, `/a/`; `/login` cuma redirect |
| Proxy + failover | `main.go:617` `handleV1` | SSE flush; 200 yang sudah mengalir tidak diulang |
| Aturan failover | `main.go:545` `classify`, `:563` `pick` | 401/402/403/409/429 = refused; 5xx opt-in; network tidak pernah |
| Alur login vendor | `freepi.go` | `StartConnect`, `StartDevice`, `Consent`, `Poll`, `ResetSessions` |
| Akun + default | `accounts.go` | `upsert` by `sub`; `saveStore` tmp+rename 0600; impor token legacy sekali |
| Mode akun | `settings.go` | `mode`: off / failover / loadbalance + `failover_5xx`; payload lama `failover:bool` masih dipetakan |
| JWT helper | `store.go` | `jwtExp`/`jwtSub` tanpa verifikasi; `randomID` |
| Kredit akun | `usage.go` | `GET /me`, cache 60 detik; gagal = catatan, bukan fatal |
| Dashboard | `web/dash.html` | Di-embed via `//go:embed web/*.html`; tanpa auth |
| Test | `main_test.go` | 10 test: JWT, store, classify, failover, network, usage, API |
| Env/flag | `main.go:48` `loadConfig()` | `FP_*` dulu, lalu flag override |

## CONVENTIONS
- Semua Go code satu `package main`; tidak ada `internal/` atau `pkg/`.
- `Config` punya field `PassFile`/`Password`, tetapi tidak ada implementasi auth; jangan mengira password dipakai.
- Header upstream diset di dua tempat: `freepi.go:50 headers()` untuk login, `main.go:592 upstreamRequest` untuk completions. Perubahan harus sinkron.
- `models` (`main.go:121`) statis. Dashboard memakai `modelsWithCaps()`, `/v1/models` memakai `modelsJSON()` — bentuk JSON berbeda, jangan disamakan.
- State attempt (`attemptLog`) hanya di memori; tidak ditulis ke disk.
- Settings dan akun sengaja dua file agar toggle tidak menulis ulang token.

## ANTI-PATTERNS
- Jangan failover pada `kindNetwork` (DNS/TCP/TLS/timeout): itu bukan penolakan akun.
- Jangan jadikan default account fallback implisit untuk `/v1/*`; bearer harus cocok atau pin `/a/<id>`.
- Jangan anggap 400/404/422 sebagai refusal; itu kesalahan request kita.
- Jangan taruh dashboard di antarmuka publik: JWT akun bisa dibaca siapa pun yang menjangkau port.
- Jangan menyunting binary `freepi-bridge/` (ELF) sebagai source; hasil build dari `go build`.
- Jangan campur `~/.free-pi-bridge/` dengan `~/.free-pi-9router/` milik stack Python.
- Jangan menambah model premium ke `models` tanpa probe 1-token.

## NOTES
- `README.md` di dir ini adalah kontrak operasional: endpoint, env, systemd unit, dan batas failover. Baca sebelum mengubah perilaku proxy.
- `x-bridge-account` dikirim pada response sukses untuk menunjukkan akun yang melayani.
- `409 concurrent_session` memicu `/session/reset` sebelum pindah akun (free-pi punya 4 slot sesi).
