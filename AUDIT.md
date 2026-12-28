# imok tunnel — audit report

Date: 2026-12-28 (evening)
Version: 0.2.0
Repo: https://github.com/isgudtek/imok (public, branch `main`)
Release: `v0.2.0` (`imok-linux-amd64`, `imok-darwin-arm64`)
Live service: `*.botarena.fun` (operator VPS; details not in this repo)

This file describes the software as it is now. No secrets, IP addresses or
tokens are in this file. Keep it that way if you edit it. Rewrite this file
after each milestone so it never lies about the code.

## 1. What it is

imok is a self-hosted HTTP tunnel in one Go binary (`imok server` on a VPS,
`imok http <port>` on the owner machine, `imok mcp` for AI agents). The client
opens one outbound WebSocket, so the local app needs no open port. Each tunnel
gets a free subdomain and HTTPS through a wildcard certificate.

On top of the plain tunnel:

- **Ask-first access** (`--approve`): the owner allows or denies each visitor
  request in the terminal (60 s timeout = deny).
- **One-way data diode** (`--one-way`): the visitor gets `202 Accepted` at
  once; everything the local app sends back is discarded on the server.
- **Credits** (`--price`, `--budget`): each allowed request costs N credits;
  over budget → `402` with `X-Imok-Cost`. Counter only, not money.
- **Caps** (`--max-requests`, `--max-bytes`): hard limits per session → `429`.
- **Anonymous sandbox**: no token → random name only, 15m / 50 req / 5 MB.
- **Flood limits**: per-IP token bucket and max open requests per tunnel.
- **Embeddable Go SDK** (`imok/pkg/imok`) and **MCP server** (`imok mcp`, 3
  tools over JSON-RPC 2.0 on stdio).

The server enforces all of it; the client only reports and answers. State is
in memory only; no database.

## 2. Features in 0.2.0

### Milestone 1 — control host and flood limits

- Control host (`--control-host`, default `control.<base-domain>`, plus
  `localhost` and any direct IP): `/ws` stays open (it checks the register
  token); `/`, `/requests.json` and `/_ask` need the **admin token**:
  `Authorization: Bearer <admin token>` or HTTP Basic with the admin token as
  password (any user name). Else `401` with `WWW-Authenticate: Basic`.
- Admin token: `--admin-token` / `IMOK_ADMIN_TOKEN`, fallback to `--token`.
  Both empty (local dev) → control host open, warning logged.
- Per-IP rate limit (token bucket) per tunnel: `--rate-limit` (default 5/s,
  0 = off), `--rate-burst` (default 10). Key = tunnel host + visitor IP.
  Visitor IP = first `X-Forwarded-For` entry (Caddy sets it), else
  `RemoteAddr`. Refused requests count too. `429 rate limit exceeded`.
- Max open requests per tunnel: `--max-concurrent` (default 32, 0 = off).
  Over → `429 too many concurrent requests`.
- Limiter memory bounded: table pruned above 10k keys (idle > 10 min removed).
- Checked before the offer (ask/budget/caps), so floods never reach the owner.

### Milestone 2 — one-way data diode (`--one-way`)

- `policyMsg.OneWay`, `statsMsg.OneWay`, client flag `--one-way`, wizard
  question, `diode one-way` in the terminal right column.
- Server: ask-first, budget and caps apply as usual; request head and body go
  to the client (`N` + `D`); server forgets the stream id, so any `D` frames
  from the client are dropped; visitor gets `202 Accepted` with
  `{"status":"accepted","stream_id":N}` (JSON, `X-Imok-Cost` when priced);
  stream is cleaned up when the client closes it or after 60 s.
- No `http.ReadResponse` runs in one-way mode: no status, header or body from
  the local app can reach the visitor (verified by test with a `500`,
  `X-Secret` header and stack trace).
- Client in one-way mode drains and discards the local app response, then
  sends `C`, so the app never blocks. Server discard is still the enforcement.
- Request bytes count toward `--max-bytes` in one-way mode (no response bytes
  exist to count). `max-requests` and budget work unchanged.

### Milestone 3 — anonymous sandbox

- Server with a token configured (`--token` / `IMOK_TOKEN`): a register
  message without a token is accepted as a sandbox tunnel. Wrong token is
  still refused (`invalid token`). Server without any token: no sandbox (all
  tunnels behave as before; local dev).
- Sandbox rules (server-clamped; client values cannot raise them):
  random subdomain only (`--name`/`--domain` → `custom names need a token`);
  lifetime `min(server max-lifetime, 15m)`; max requests 50; max bytes 5 MB;
  price and budget forced to 0; flood limits 2 req/s (burst 4), 8 open
  requests; expiry message says sandbox + "set IMOK_TOKEN for longer tunnels".
- `acceptedMsg` and `statsMsg` carry `sandbox` and `expiresIn`.
- CLI: `sandbox mode (15m / 50 req) · set IMOK_TOKEN for custom names and
  higher limits` banner; wizard offers `token (blank = anonymous sandbox)`.
- Client stops on hard refusals (`server refused tunnel: ...`) instead of
  reconnecting forever.

### Milestone 4 — embeddable Go SDK (`pkg/imok`)

- Package `imok/pkg/imok` (import path `imok/pkg/imok`): client tunnel, stream
  forwarding, policy, ask callbacks, stats. Only dependency: `coder/websocket`.
  No terminal code.
- `imok.Listen(ctx, imok.Config{...}) (*Tunnel, error)` returns after the
  server accepts, so `t.URL` is live.
- `Config`: `LocalAddr` (host:port or port), `ServerURL`, `Token`, `Name`,
  `Domain`, `Access` ("open"/"ask"), `OneWay`, `Price`, `Budget`,
  `MaxRequests`, `MaxBytes`, `OnAsk func(AskEvent) bool`,
  `OnAskAlways func(ctx, AskEvent) (allow, always bool)`, `OnAskDone`, `OnStats`,
  `Logger`.
- `Tunnel`: `URL`, `Host`, `Hosts`, `Sandbox`, `OneWay`, `Close()`, `Done()`,
  `Err()`, `Requests()` (recent request metadata from stats).
- Errors: `imok.ErrSessionLimit` (time ran out; do not reconnect),
  `imok.ErrRefused` (bad token/name; do not retry).
- CLI (`main.go`, `client.go`, `approve.go`) now uses the SDK: reconnect loop
  in `runClient`, terminal approver in `approve.go` via `OnAskAlways` /
  `OnAskDone`.

### Milestone 5 — MCP server (`imok mcp`)

- `imok mcp` reads JSON-RPC 2.0 lines on stdin, writes one line per request on
  stdout. Notifications (no `id`) get no reply. Handles `initialize`, `ping`,
  `tools/list`, `tools/call`; unknown method → `-32601`; bad JSON → `-32700`.
- Tools:
  - `open_tunnel {port, ttl?, one_way?, name?, token?}`: TTL default `10m`
    (Go duration), `one_way` default `true`; uses `IMOK_SERVER` /
    `IMOK_TOKEN` when args are empty. One tunnel at a time; a second call is a
    tool error. The tunnel closes by itself when the TTL ends (context
    timeout). Returns the URL and mode.
  - `list_requests`: JSON array of `{time, method, path, status}` from the
    tunnel's recent stats. No headers, bodies or IPs.
  - `close_tunnel`: closes now; "no tunnel is open" if none.
- On stdin close the server closes any open tunnel and exits 0.
- No external MCP library.

## 3. Stack

| Part | What |
|---|---|
| Language | Go 1.26, module `imok` |
| WebSocket | `github.com/coder/websocket` v1.8.17 |
| Terminal | `golang.org/x/term` v0.13.0 (TTY check, stdin lines) |
| QR code | `rsc.io/qr` v0.2.0 |
| Indirect | `golang.org/x/sys` v0.29.0 |
| SDK | `imok/pkg/imok` (stdlib + coder/websocket) |
| MCP | `mcp.go`: bufio scanner + encoding/json |
| Reverse proxy | Caddy with Cloudflare DNS module (`deploy/Caddyfile`) |
| TLS | Wildcard `*.botarena.fun` via Cloudflare DNS-01 |
| Process manager | systemd (`deploy/imok-tunnel.service`), listens `172.18.0.1:8088` |
| Storage | none (RAM only) |

## 4. Architecture

```
visitor (HTTPS)
  │
  ▼
Caddy (VPS)  ── wildcard TLS, reverse_proxy ──►  imok server 172.18.0.1:8088
                                                     │  /ws, one WebSocket per tunnel
                                                     ▼
                                             imok http  (pkg/imok SDK)
                                             imok mcp   (pkg/imok SDK, stdio JSON-RPC)
                                             Go apps    (import imok/pkg/imok)
                                                     │  HTTP to 127.0.0.1:<port>
                                                     ▼
                                             owner's local app
```

Control host (`--control-host`): `/ws` (open), `/` inspector, `/requests.json`,
`/_ask` (admin token required).

## 5. Workflows

### 5.1 Start a tunnel (CLI)

1. `imok` / `imok http <port> [flags]` → wizard or args → `clientConfig`.
2. `clientAttempt` → `imok.Listen` → dial `/ws`, send `R` register
   `{name, domain, token, policy{access, price, budget, maxRequests,
   maxBytes, oneWay}}`.
3. Server: token check (missing → sandbox; wrong → `invalid token`); name or
   domain claims (sandbox: refused); register host; `setPolicy` (sandbox clamps
   limits and flood settings); `max-lifetime`/15m timer; reply `A accepted
   {host, url, hosts, sandbox, expiresIn}`.
4. CLI shows dashboard + QR; polls stats (`S`/`T`) once per second.
5. Ctrl+C → context cancel → WS closes → server removes hosts and closes
   streams. Session expiry → `E session limit ...` → client stops, no retry.
   Other disconnects → reconnect with backoff 1 s→15 s (new random name unless
   `--name` given, unless token name claim).

### 5.2 Visitor request (open or allowed)

1. Request to `<host>`; no tunnel → `404` offline page.
2. `handleRequest`: active++ → concurrency cap (`429`) → rate limit (`429`) →
   `admit` (ask, budget, caps).
3. Body read (32 MB limit, `413`); request rebuilt with `X-Forwarded-Host`,
   `X-Forwarded-Proto`, `X-Forwarded-For`; `N` + `D` frames to client.
4. Client (`pkg/imok`): dial `127.0.0.1:<port>`, write request, read response,
   `D` back, `C` close.
5. Server `http.ReadResponse`, copies headers (hop-by-hop removed), adds
   `X-Imok-Cost` when priced, streams body with flush; `down += bytes`;
   `finishLog` (recent, counters, inspector log).

### 5.3 Ask-first

1. `admit` checks budget/caps before asking; owner not bothered for blocked
   requests.
2. `Q askMsg{id, method, path, ip, price}` → client `OnAsk`/`OnAskAlways`
   (CLI: `y` allow once, `a` allow all + tunnel becomes open, `n` deny, 60 s
   timeout = deny).
3. Client `K decisionMsg{id, allow, always}` → server `resolveAsk`; `q
   askDoneMsg{id, result}` for UI cleanup. Deny → `403`; timeout → `403`;
   continue as 5.2 when allowed.

### 5.4 One-way diode

1. Steps 1–3 of 5.2 or 5.3 (offer still enforced).
2. After `N` + `D` sent: server deletes the stream entry (later `D` frames
   dropped), `down += request bytes`, writes `202` JSON, logs 202, returns.
3. Cleanup goroutine waits for client `C` (`sr.done`) or 60 s, then sends
   `C` to client and deletes state.
4. Client writes the request to the local app; its response is drained and
   discarded, then `C` is sent.

### 5.5 Budget and caps

- `spent + price > budget` → `402`; `allowed >= maxRequests` → `429`;
  `down >= maxBytes` → `429`. Re-checked after an ask resolves.
- Session state resets on reconnect (new tunnel, meter, budget, flood buckets
  per host change).

### 5.6 Sandbox

- Register without token on a token-protected server → random host; limits
  clamped (15m, 50 req, 5 MB, 2/s burst 4, 8 concurrent, no credits).
- Wizard: blank token; banner in terminal; refused `--name` stops the client
  with a clear message.

### 5.7 SDK and MCP

- SDK: `imok.Listen(ctx, sdk.Config{LocalAddr, OneWay, OnAsk, OnStats, ...})`
  → `*Tunnel{URL, ...}`; `Close()`, `Done()`, `Err()`, `Requests()`.
- MCP: `initialize` → `tools/list` → `tools/call open_tunnel {port, ttl,
  one_way}` → URL; visitor request; `list_requests`; `close_tunnel`; TTL
  closes the tunnel via context timeout.

### 5.8 Self-host and local dev

- Self-host steps in README ("Install your own copy"): DNS (wildcard + `hub`
  A records, proxy off), Caddy with Cloudflare DNS module, Linux binary,
  `deploy/imok-tunnel.service` (`IMOK_TOKEN`, `IMOK_ADMIN_TOKEN`,
  `--max-lifetime 1h --rate-limit 5 --rate-burst 10 --max-concurrent 32`),
  `systemctl enable --now`, reload Caddy.
- Local dev: `./imok server --listen 127.0.0.1:8088 --public-scheme http
  --token testtoken --admin-token admin123`; `./imok http 9112 --name demo1
  --server ws://127.0.0.1:8088/ws --token testtoken`; `curl -H 'Host:
  demo1.botarena.fun' http://127.0.0.1:8088/`.

## 6. Configuration

Client env: `IMOK_TOKEN`, `IMOK_SERVER`.
Client flags: `--server`, `--name`, `--domain`, `--token`, `--local-host`,
`--access open|ask`, `--approve`, `--one-way`, `--price`, `--budget`,
`--max-requests`, `--max-bytes`. No token → sandbox (when server has token).
Server flags: `--listen` (127.0.0.1:8088), `--base-domain` (botarena.fun),
`--control-host` (default `control.<base-domain>`), `--token` /
`IMOK_TOKEN`, `--admin-token` / `IMOK_ADMIN_TOKEN` (fallback token),
`--public-scheme`, `--max-lifetime` (0), `--rate-limit` (5), `--rate-burst`
(10), `--max-concurrent` (32).
MCP: env `IMOK_SERVER`, `IMOK_TOKEN`; tool args `port`, `ttl`, `one_way`,
`name`, `token`.

## 7. Wire protocol (0.2.0)

Binary frames `[1 byte][4 bytes stream id][payload]`, stream 0 = control.

| Type | Dir | Meaning |
|---|---|---|
| `R` | c→s | `{name, domain, token, policy{access, price, budget, maxRequests, maxBytes, oneWay}}` |
| `A` | s→c | `{host, url, hosts, sandbox, expiresIn}` |
| `E` | s→c | error text (`invalid token`, `custom names need a token ...`, `session limit reached: ...`) |
| `N` / `D` / `C` | both | new stream / data chunk (≤32 KB) / close stream |
| `S` / `T` | c→s / s→c | stats request / `statsMsg` incl. `oneWay`, `sandbox` |
| `Q` / `q` / `K` | s→c / s→c / c→s | ask / ask done / owner decision |

## 8. Repository layout

| Path | Lines | Role |
|---|---|---|
| `main.go` | 401 | flags, wizard, `runServer`, `runHTTP`, `runMCP` entry, usage |
| `server.go` | 1127 | registry, proxy, offer policy, sandbox, flood guard, diode, admin auth, inspector |
| `limiter.go` | 83 | per-IP token bucket, visitor IP |
| `protocol.go` | 122 | frames and JSON messages (server side) |
| `stream.go` | 55 | queued reader for one stream |
| `client.go` | 110 | CLI reconnect loop, SDK callbacks, stats conversion |
| `approve.go` | 159 | terminal approver (`y`/`a`/`n`) |
| `cli.go` | 601 | terminal dashboard: QR, log, meter, diode line, sandbox banner |
| `mcp.go` | 368 | MCP JSON-RPC 2.0 stdio server, 3 tools |
| `pkg/imok/imok.go` | 642 | embeddable SDK: `Listen`, `Config`, `Tunnel`, streams, ask, stats |
| `server_test.go` | 485 | auth, rate limit, concurrency, diode, budget, ask |
| `sdk_mcp_test.go` | 590 | sandbox, SDK end-to-end, MCP tools/framing |
| `skills/imok-tunnel/SKILL.md` | 133 | agent skill |
| `README.md` | 473 | user/operator docs |
| `deploy/` | 40 | systemd + Caddy templates (placeholders only) |
| `AUDIT.md` | this file | audit report |

## 9. Tests and verification (what was actually run)

- `gofmt -l -w *.go pkg/imok/*.go` clean, `go vet ./...` clean,
  `go test ./...` pass, `go test -race ./...` pass.
- 15 Go tests, all pass:
  - `TestControlHostAuth`: 401 without/wrong auth for `/`, `/requests.json`,
    `/_ask`; Bearer 200; Basic (right/wrong password) 200/401; `WWW-Authenticate`;
    `/ws` still works; empty admin token leaves control host open.
  - `TestRateLimitPerIP`: burst 2 at 1/s → 200, 200, 429; other IP 200.
  - `TestMaxConcurrent`: 1 open request blocks a second with 429.
  - `TestOneWayDiode`: local `500` + `X-Secret` + trace never reaches visitor;
    visitor gets 202 JSON; request reaches local app; stats/log show 202,
    `OneWay` true.
  - `TestOneWayBudgetAndCaps`: 202 with `X-Imok-Cost: 2`, 202, 402.
  - `TestOneWayAskFirst`: deny → 403; allow → 202.
  - `TestSandboxRegister`: anonymous accepted (sandbox, 900 s, random host,
    50 req, 5 MB, price/budget 0, flood 2/4/8); client policy cannot raise
    caps; name/domain refused; wrong token refused; token tunnel named, no
    sandbox, server limits.
  - `TestSandboxLifetimeOutlivesServerLimit`: 15m sandbox vs 1h token; tighter
    server 5m wins.
  - `TestSDKOpenAndForward`: `Listen` → URL, POST forwarded, stats callback,
    `Requests()` metadata, `Close` closes `Done`.
  - `TestSDKOneWayDiode`: SDK one-way against local 500 + secret header +
    password body → 202, no leak, local app hit.
  - `TestSDKAskAndAllowAll`: allow/deny/allow-all callbacks end to end, no
    ask after allow-all.
  - `TestSDKSandboxWithoutToken`: sandbox tunnel works; named no-token refused.
  - `TestMCPTools`: initialize, tools/list (3 names), open_tunnel (one-way
    default, TTL), second open refused, 202 visitor, list_requests JSON with
    only time/method/path/status, close_tunnel, list after close.
  - `TestMCPUnknownAndBadInput`: bad port, bad ttl, unknown method.
  - `TestMCPServeFraming`: 3 replies for 3 requests, notification gets none.
- Local CLI checks: inspector 401 / Bearer 200 / Basic 200; `--one-way` CLI
  shows `diode one-way`, visitor 202; sandbox CLI shows banner, random host,
  200; named without token stops with `custom names need a token`; local
  sandbox sequential 10 requests → 4×200 then 429.
- Real `imok mcp` binary against local server: open (one-way, TTL 8s), POST →
  202, list_requests shows `{method POST, path /mcp-hook?q=1, status 202}`,
  close, exit 0.
- Deployed to VPS (`imok-server` replaced, service restarted, log shows
  `rate 5.0/s burst 10 · max concurrent 32`, `admin auth true`). Live checks:
  `hub.botarena.fun` inspector 401 without auth, 200 with Bearer, 200 with
  Basic; `ldiode.botarena.fun --one-way` → `202 {"status":"accepted",...}` for
  valid and missing paths, terminal shows `diode one-way`; anonymous sandbox
  `ryhamu99.botarena.fun` shows sandbox banner, 15m/50 req, 5 MB; 8 fast
  sequential curls all 200 (new TLS connection each, tokens refill), 12
  parallel curls → 4×200 + 8×429; named tunnel without token refused;
  `imok mcp` against prod: URL `https://mcplive.botarena.fun`, curl POST →
  202, list_requests shows POST `/mcp-check?q=1` 202, close OK.

Not tested or not present: 60 s ask timeout live (unit only via code, not
timer); ask-first live after this deploy (local + unit tests only);
WebSocket-through-tunnel; bodies near 32 MB; Windows build; MCP against a real
Claude Code / Cursor client (only raw JSON-RPC); browser visual check of the
inspector after auth; long-run memory of limiter over many IPs; sandbox
expiry message live (unit checks limit calculation, not the 15-minute timer
firing).

Note seen live: Python `urllib` to a tunnel host got Cloudflare `403 error
code: 1010` (Cloudflare blocks the TLS fingerprint, not imok); `curl` works.
If agents call tunnel URLs with Python clients, the DNS proxy setting matters.

## 10. Security posture and gaps

Built in 0.2.0:

- Control host protected by admin token (Bearer or Basic), constant-time
  compare; `401` with Basic challenge.
- Per-IP rate limit and per-tunnel concurrency cap before the offer; sandbox
  gets tighter values.
- One-way diode enforcement on the server (stream forgotten, frames dropped,
  202 at once). Verified with a leaking local app.
- Anonymous sandbox: random name, server-clamped caps, no credits.
- Client stops on hard refusals and session expiry (no infinite retry).
- Existing: offer enforced server-side, approval from owner terminal only,
  inspector renders with `textContent`, server on Docker bridge only, TLS at
  Caddy, 32 MB body limit, 1 MB WS frame limit, templates sanitized.

Still open:

- **One shared token** (`IMOK_TOKEN`) gives full tunnels; one shared admin
  token. No per-user tokens, no revocation, no token→vanity-domain binding.
  Planned: token store (`--tokens-file`, one record per sold package: token,
  vanity name/domain, limits) plus admin API `POST/GET/DELETE /api/tokens`
  behind the admin token for a shop backend; not built yet.
- **Credits are not money**: no payment provider, no x402. `402` is plain text
  with no `PAYMENT-REQUIRED` header; no `PAYMENT-SIGNATURE`, no facilitator.
- **State is per session**: reconnect resets meter, budget, caps; flood
  buckets are per host + IP and reset on server restart; no persistence.
- **Approval is terminal only**: no browser approval page, no SSO.
- **No per-user accounts on the inspector**: one admin token; Basic auth over
  TLS is fine but no audit trail of who viewed it.
- **No disk audit log**; inspector history is the last 200 requests in RAM.
- **Sandbox abuse**: a determined user can open new anonymous tunnels forever
  (each gets 15m / 50 req / 5 MB). No global per-IP tunnel creation limit and
  no global anonymous cap yet.
- **No WebSocket upgrade passthrough / raw TCP / UDP / HTTP/2 to local app.**
- **One-way semantics**: body is read fully up to 32 MB before 202; slow
  clients hold a request slot until body is read.
- **MCP**: the agent process inherits `IMOK_TOKEN` and can open named tunnels;
  `open_tunnel` allows one tunnel per MCP process; no rate limit of its own.
- **Single VPS, single process**: no HA; restart drops all tunnels.
- **Secrets to rotate** (from earlier work, outside the repo): VPS root
  password (password login on a custom port), Cloudflare API token shared in
  chat, `/tmp/imok_token.txt` on the operator machine. Move SSH to keys.
- **x402, custom-domain TXT verification, rate-limit tests for refill over
  time, fuzzing** are not done.
- **Docs**: README, SKILL.md, AUDIT.md updated for 0.2.0. The VPS copy of the
  repo/README is not refreshed automatically.

## 11. Roadmap options (not built)

1. Token store tied to vanity domains + admin API for a shop that sells
   packages (next step per the current plan).
2. x402 v2 on `402`: `PAYMENT-REQUIRED` header, facilitator verify/settle,
   `PAYMENT-RESPONSE`.
3. Browser approval page (owner login) beside the terminal.
4. Persistent meter keyed by token or name.
5. Global per-IP limits on anonymous tunnel creation.
6. WebSocket passthrough, raw TCP/UDP listeners.
7. `/.well-known/imok` metadata for agents (price, access mode, contact).
8. Custom domains with on-demand TLS + TXT ownership check.
9. Inspector accounts, on-disk audit log.
10. Rotate VPS password, Cloudflare token; SSH keys.
