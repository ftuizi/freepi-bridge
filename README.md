# free-pi bridge (Go)

Satu binary: **proxy OpenAI-compatible** untuk `api.freepi.ai` + **dashboard web**
buat login/refresh-login. Integrasi ke 9router (atau router lain) sengaja manual —
dashboard cuma kasih tahu base URL + API key yang harus ditempel di sana.

```
router / client -> :8901 (binary ini) -> https://api.freepi.ai
 |-- GET  /v1/models            (dijawab lokal, vendor 404)
 |-- POST /v1/chat/completions  (passthrough, SSE utuh, failover antar akun)
 |-- POST /a/<id>/v1/*          (akun dipin, tanpa failover)
 |-- GET  /dashboard            (login, akun, refresh login, opsi failover)
```

Multi akun: tiap sign-in jadi satu entri di `accounts.json`. API key akun memilih
akunnya sendiri, `/a/<id>/v1` memin akun tanpa tebak-tebakan, dan ada tiga mode
pemilihan akun (lihat bawah). Rotasi antar connection router tetap urusan router;
mode di sini cuma soal apa yang dilakukan bridge dengan akun yang dipegangnya.

## Multi akun

| Hal | Perilaku |
|---|---|
| tambah akun | dashboard → isi label → Login browser / Device code |
| re-login akun sama | di-key by JWT `sub`, token lama di-refresh, tidak jadi duplikat |
| hapus | tombol `hapus`; kalau yang dihapus default, default pindah ke akun pertama |
| reset sesi | `POST /api/accounts/<id>/reset` → `/session/reset` (slot 4 sesi free-pi) |
| storage | `accounts.json` (0600), `token.json` lama diimpor otomatis sekali |
| status kredit | `GET /me` per akun (setara halaman dashboard free-pi), cache 60 detik |

## Status kredit

Tiap akun di dashboard menampilkan sisa kredit hari ini (`remaining_credits_today` /
`allowance_credits`), jam isi ulang, dan tier — diambil dari `GET /me` milik akun
itu (endpoint yang sama yang dipakai situs free-pi), bukan dihitung sendiri.
Cache 60 detik supaya render halaman tidak nunggu jaringan; `?refresh=1` atau
`GET /api/accounts/<id>/usage` memaksa ambil ulang. Kalau `/me` gagal, akun diberi
tanda "kredit tidak terbaca" dan sisanya tetap jalan.

Contoh balasan: `{"allowance_credits":4000,"remaining_credits_today":3988,
"cap_usd_today":0.3,"remaining_usd_today":0.299096,"tier":"new",
"refill_at":"2026-12-05T00:00:00.000Z"}`

## Mode pemilihan akun

`settings.json` → `mode` (dashboard: dropdown "mode"):

| Mode | Perilaku |
|---|---|
| `off` | hanya akun yang kuncinya dikirim, tidak pernah pindah |
| `failover` (default) | akun itu dulu; pindah ke akun lain kalau ia menolak |
| `loadbalance` | **round-robin** semua akun; akun yang menolak dilewati ke berikutnya |

`loadbalance` menyebar **percakapan**, bukan turn: request pertama sebuah
percakapan memilih akun (round-robin), lalu percakapan itu menempel (sticky,
TTL 30 menit). Akun yang di-pin lewat `/a/<id>/v1` tetap satu akun.

### Kenapa harus sticky (temuan dari uji langsung)

free-pi menyimpan registry sesi per **(akun, `x-session-id`)**. Dibuktikan ke
`api.freepi.ai` dengan satu akun:

| Uji | Hasil |
|---|---|
| 4 `x-session-id` berbeda | 200 semua |
| `x-session-id` ke-5 | `409 concurrent_session` |
| pakai ulang salah satu sid di atas | 200 (tidak makan slot baru) |
| tanpa `x-session-id` | 200 (tidak dihitung) |

Artinya pasangan (sub, session id) itu identitas percakapan bagi mereka. Kalau
satu jendela percakapan dilayani dua akun berbeda, mereka bisa menandainya
sebagai "This conversation belongs to another free-pi account. Sharing or
rotating accounts isn't allowed" — dan memang itu yang terjadi sebelum sticky.

Sinyal lain yang ikut terlihat: satu IP keluar, `user-agent`/`x-client-version`
yang sama untuk semua akun, laporan device (timezone/locale), dan prompt cache
global (di uji kami `cached_tokens` dari akun A terpakai oleh akun B, jadi
konten prompt tidak dipakai sebagai pembeda).

Mitigasi yang dipakai bridge:

1. **`x-session-id` per akun**, diturunkan stabil dari `hostname + account id`
   (`sessionIDForAccount`), jadi dua akun tidak pernah tampil dengan identitas
   sesi yang sama.
2. **Sticky conversation → akun** (`session.go`, TTL 30 menit): loadbalance
   memindahkan beban antar percakapan, bukan di tengah percakapan.

```bash
POST /api/settings {"mode":"loadbalance","failover_5xx":false}
```

Payload lama `{"failover":true|false}` masih diterima (true → `failover`, false → `off`).

## Failover: kapan jalan, kapan TIDAK

Aturannya sengaja konservatif supaya gangguan jaringan tidak salah dibaca sebagai
"akun ditolak provider":

| Kejadian | Dianggap | Failover? |
|---|---|---|
| 401 / 402 / 403 / 409 / 429 dari vendor | akun ditolak (`refused`) | ya, akun berikutnya |
| 409 concurrent_session | slot penuh (`refused`) | ya + akun itu di-`/session/reset` dulu |
| 5xx dari vendor | `vendor` (model mati dsb) | tidak, kecuali opsi `failover_5xx` dinyalakan |
| 400 / 404 / 422 | `vendor` | tidak (salah request kita) |
| DNS gagal / TCP reset / TLS / timeout | `network` | **tidak** — balas 502 `upstream_unreachable` |

Response sukses menyertakan `x-bridge-account: <id>` supaya kelihatan akun mana
yang melayani. Status per akun (`ok` / `refused` / `vendor` / `network` + jam)
tampil di dashboard; disimpan di memori saja.

Toggle: dashboard (checkbox `failover` dan `failover_5xx`) atau
`POST /api/settings {"failover":false,"failover_5xx":true}` → `settings.json`.

## Kenapa harus ada proxy

`POST https://api.freepi.ai/v1/chat/completions` + `Authorization: Bearer <jwt>`
sudah jalan tanpa proxy. Yang bikin 9router merah bukan key-nya:

1. `GET /v1/models` di free-pi **404**. 9router memakai itu untuk tombol
   test/validate, Import from `/models`, dan probe katalog → badge
   `failed: Invalid API key or base URL`.
2. CLI asli selalu kirim `x-client-version` + `x-session-id`; form node 9router
   tidak punya field header dinamis.
3. JWT free-pi hidup **90 hari** dan tidak ada endpoint refresh — tanpa bridge,
   tiap 3 bulan connection harus di-`PUT` manual.

Bridge menutup tiga hal itu tanpa menyentuh body request/response: katalog
dijawab lokal, header ditempel, token dibaca ulang dari disk **tiap request**.

## Build & run

```bash
cd free-pi-bridge
go build -o freepi-bridge .
./freepi-bridge            # listen 0.0.0.0:8901
```

Dashboard **tanpa auth**: siapa pun yang bisa menjangkau port bisa lihat JWT akun.
Kalau port tidak di jaringan tepercaya, jalankan dengan `FP_BIND=127.0.0.1` atau
batasi lewat firewall — jangan taruh langsung di internet.

## Konfigurasi (env atau flag)

| Env | Flag | Default |
|---|---|---|
| `FP_BIND` | `-bind` | `0.0.0.0` |
| `FP_PORT` | `-port` | `8901` |
| `FP_UPSTREAM` | `-upstream` | `https://api.freepi.ai` |
| `FP_ACCOUNTS_FILE` | `-accounts-file` | `~/.free-pi-bridge/accounts.json` |
| `FP_SETTINGS_FILE` | – | `~/.free-pi-bridge/settings.json` |
| `FP_MODE` | – | `failover` (seed `settings.json` saat pertama start; `off`/`failover`/`loadbalance`) |
| `FP_FAILOVER` | – | `1`/`0` — alias lama untuk `FP_MODE` |
| `FP_TOKEN_FILE` | – | `~/.free-pi-bridge/token.json` (impor legacy, sekali) |
| `FP_PUBLIC_BASE` | `-public-base` | `http://localhost:<port>/v1` |
| `FP_CLIENT_VERSION` | – | `0.6.30` |

## Alur login (reverse dari free-pi-cli 0.6.30)

```
connect (browser, GitHub/Google/email)
  POST /auth/connect/start {consent_version,client}   header x-signin-exp: 1
    -> session_id, poll_secret, confirm_code, connect_url
  POST /auth/consent {session_id, consent_version:"4"}
  user buka connect_url, cocokkan confirm_code, tekan Connect
  POST /auth/connect/poll {session_id,poll_secret} -> {token:<jwt>}

device (GitHub saja, tanpa browser)
  POST /auth/github/device {poll_secret:true}
  POST /auth/consent   POST /auth/token
```

JWT: HS256, `sub` = user id, `exp` = iat + 90 hari. Guest trial sekarang
`guest_unavailable` (disabled), jadi login wajib.

## Integrasi router (manual)

Dashboard menampilkan base URL + API key. Di 9router:

| Field | Nilai |
|---|---|
| tipe | `openai-compatible`, apiType `chat` |
| baseUrl | URL yang dashboard tampilkan (`FP_PUBLIC_BASE`, default `http://localhost:8901/v1`) |
| apiKey | JWT dari dashboard (tombol reveal/copy) |
| model | daftarkan id dari tabel dashboard → ref jadi `<prefix>/deepseek-v4.1-flash` |

Base URL **harus** berakhir `/v1`, bukan `/v1/chat/completions`. Bridge tidak
mengurus jaringan: kalau router jalan di container/host lain, pastikan dia bisa
menjangkau port bridge — itu urusan setup router, bukan binary ini.

## Endpoint

| Path | Auth | Fungsi |
|---|---|---|
| `GET /login`, `/logout` | – | redirect ke `/dashboard` (tidak ada sesi) |
| `GET /dashboard` | – | daftar akun, status per akun, login, toggle failover |
| `GET /api/status` | – | JSON: akun, settings, attempts, flow |
| `POST /api/login/start` | – | mulai flow (`{"mode":"connect"|"device","label":"akun-2"}`) |
| `GET /api/login/status` | – | polling status flow |
| `GET /api/accounts` | – | list akun + default |
| `POST /api/accounts/<id>/default` | – | jadikan default |
| `GET /api/accounts/<id>/usage` | – | status kredit akun (paksa ambil ulang) |
| `POST /api/accounts/<id>/reset` | – | reset sesi akun itu |
| `DELETE /api/accounts/<id>` | – | hapus akun |
| `GET/POST /api/settings` | – | baca/ubah `mode` (off/failover/loadbalance), `failover_5xx` |
| `GET /v1/models` | – | katalog (10 model free) |
| `POST /v1/*` | Bearer JWT akun | akun dipilih dari token, failover sesuai settings |
| `POST /a/<id>/v1/*` | Bearer JWT akun itu | akun dipin, tanpa failover |
| `GET /health` | – | liveness + jumlah akun |

## Vision / image input

Free-pi menolak input gambar di level akun, bukan model: `403
{"code":"image_input_not_allowed","message":"image input is not available for
this account"}` — berlaku untuk semua model free. Bridge memberi tiga sinyal
supaya harness tahu sebelum/ tanpa membakar request:

1. **Katalog jujur.** `GET /v1/models` menyertakan
   `capabilities.vision=false` (+ `supports_vision:false`, `input_modalities:
   ["text"]`, `architecture.input_modalities: ["text"]`) untuk semua model.
2. **Gagal cepat.** Request yang membawa part gambar dijawab lokal
   `400 {"error":{"code":"image_input_not_allowed"}}` dalam <1 ms, tanpa
   menyentuh free-pi dan tanpa memakai kredit. Harness bisa baca `code` itu.
3. **Alias khusus teks yang opaque**: `text/ds41`, `text/glm53`, `text/hy4`,
   `text/ling31`, `text/ling30`, `text/solar4`, `text/qwen37`, `text/oss20b`,
   `text/ds4`, `text/ds41q`. Alias ini diteruskan ke model aslinya tapi tidak
   mengandung nama model yang dikenal router, jadi router yang menebak
   kemampuan dari nama (9router melakukannya) akan memakai entri katalog →
   `vision=false`. 9router bahkan otomatis membuang part gambar untuk model-id
   seperti ini (diuji: request bergambar dibalas 200 dengan jawaban teks).
   Sebaliknya `freepi/deepseek-v4.1-flash` tetap tampil `vision=true` di 9router
   karena 9router punya matriks kemampuan sendiri untuk nama model itu.

Kalau akun nanti dapat vision, set `FP_ALLOW_IMAGES=1` → katalog berubah jadi
`vision=true` dan part gambar diteruskan apa adanya.

## Model free vs premium (probe 2026-12-04, akun uji)

Free: `deepseek-v4.1-flash` (upstream `deepseek-v4.1-flash-1017`, text+image,
420k ctx), `deepseek-v4-flash`, `deepseek-v4.1-flash-600tps`, `glm-5.3-flash`,
`hy4-flash`, `ling-3.1-flash`, `ling-3.0-flash`, `solar-mini-4`,
`qwen3.7-flash`, `gpt-oss-20b`.

403 `needs premium credits`: `deepseek-v4-pro`, `kimi-k3.1-pro`, `gpt-6.2-astra`,
`qwen3.5-35b-darkbloom`, `abliterated-large-v2`,
`deepseek-v4.1-flash-1017-ultrafast`, `deepseek-v4.1-flash-600tps` gated? (tidak).
502 `upstream 404`: `ling-3.0-tiny`. Katalog ini statis di `main.go` — tambah id
begitu ketemu yang baru free.

## systemd (user unit)

```ini
[Unit]
Description=free-pi bridge (proxy + dashboard)
After=network-online.target

[Service]
Type=simple
Environment=FP_PORT=8901
Environment=FP_PUBLIC_BASE=http://localhost:8901/v1
ExecStart=/path/to/free-pi-bridge/freepi-bridge   # sesuaikan
Restart=always
RestartSec=3

[Install]
WantedBy=default.target
```

```bash
systemctl --user daemon-reload && systemctl --user enable --now free-pi-bridge
```

## Test

```bash
go test ./...                    # unit: 12 test, tanpa jaringan
python3 scripts/e2e-test.py      # live end-to-end ke bridge yang sedang jalan
```

`scripts/e2e-test.py` menembak `http://127.0.0.1:8901` (ubah `BASE`/`KEY` di
atas file) dan mencetak tabel PASS/FAIL: auth, katalog, non-stream, SSE,
tool_calls, semua model, konteks panjang, malformed body, route per akun,
sticky vs spread, 8 request paralel, abort di tengah stream, kredit, health,
settings. Hasil terakhir: **30/30 pass**.

Catatan perilaku vendor yang ikut terukur:

| Temuan | Detail |
|---|---|
| id model tak dikenal | tetap 200, dilayani `particle-ai/particle-1` — bridge tidak bisa mendeteksi typo |
| `deepseek-v4.1-flash-600tps` | dilayani `particle-ai/particle-1` (bukan deepseek) |
| model premium | 403 `needs premium credits` (pass-through apa adanya) |
| burst paralel | sebagian 429 (rolling cap vendor), diteruskan apa adanya, bridge tetap sehat |
| konteks 120k karakter | 200, `prompt_tokens` ≈ 28k |
| latensi | non-stream 0.5–4.4s, TTFT stream 1–2s |

Covers: JWT claim parse, upsert-by-sub, migrasi token legacy, klasifikasi
401/403/429 vs 5xx vs error jaringan, failover 429→akun berikutnya, failover OFF,
network error tanpa failover, `/v1/models`, pin `/a/<id>`, accounts API, dashboard tanpa auth.

## Peringatan

free-pi itu ad-supported dan terms-nya membolehkan training atas datamu. Semua
request lewat bridge ini pergi ke API mereka di bawah consent akunmu sendiri.
Jangan pakai buat trafik orang lain.

## Batas

- Katalog model statis (vendor tidak punya `/v1/models`).
- Failover bridge itu *sekuensial* (akun terpilih → urutan registrasi), bukan
  rotasi/load-balance. Rotasi tetap di router.
- Streaming diteruskan apa adanya; sekali 200 mulai mengalir, request tidak bisa
  di-failover lagi (byte sudah dikirim ke client).
- `usage`/`reasoning_content` ikut dari vendor.
- Rotasi token = refresh login akun itu di dashboard (service tidak perlu restart).
