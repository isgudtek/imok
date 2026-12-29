# imok tunnel — audit report

Date: 2026-12-29
Version: 0.4.1
Repo: https://github.com/isgudtek/imok (public, branch `main`)
Release: not published yet (last release: `v0.4.0`)
Live service: `*.botarena.fun` (operator VPS; details not in this repo)

This file describes the software as it is now. No secrets, IP addresses or
tokens are in this file. Keep it that way if you edit it. Rewrite this file
after each milestone so it never lies about the code.

## 1. What it is

imok is a self-hosted HTTP tunnel in one Go binary (`imok server` on a VPS,
`imok http <port>` on the owner machine, `imok mcp` for AI agents). The client
opens one outbound WebSocket, so the local app needs no open port. Each tunnel
gets a free subdomain and HTTPS through a wildcard certificate.

Offers on top of the plain tunnel:

- **Ask-first access** (`--approve`): the owner allows or denies each visitor
  request in the terminal (60 s timeout = deny).
- **One-way data diode** (`--one-way`): the visitor gets `202 Accepted` at
  once; everything the local app sends back is discarded on the server.
- **Credits** (`--price`, `--budget`): each allowed request costs N credits;
  over budget → `402` with `X-Imok-Cost`. Counter only without a Stripe key.
- **Stripe paywall** (`--stripe-key` / token record `stripe_key`): on a priced
  tunnel the `402` becomes a real Stripe Checkout paywall. Visitors buy a
  credit pack at `/_imok/pay`, unlock a visitor pass at `/_imok/unlock`
  (cookie `imok_pass` or `Authorization: Bearer imok_pass_...`), and each
  request spends `price` credits from that pass. API callers get JSON, browsers
  get a dark HTML page with a Pay with Stripe button.
- **Caps** (`--max-requests`, `--max-bytes`): hard limits per session → `429`.
- **Anonymous sandbox**: no token → random name only, 15m / 50 req / 5 MB, and
  at most 5 creations per IP per hour.
- **Flood limits**: per-IP token bucket and max open requests per tunnel.
- **Sold token store** (`--tokens-file`): per-user tokens bound to vanity
  names/domains, ceilings and policy locks; shop admin REST API.
- **Compliance audit log** (`--audit-log`): append-only JSONL events for
  request outcomes and tunnel lifecycle.
- **Go SDK** (`imok/pkg/imok`) and **MCP server** (`imok mcp`, 3 tools).

The server enforces all of it; the client only reports and answers. No
database: state is in memory plus the optional token JSON file, pass JSON file
(`--passes-file`) and audit JSONL file.

## 2. Features in 0.4.1 (0.4.0 base)

### Milestone 1 — persistent per-user token store and shop admin API

- Server flags: `--tokens-file` (env `IMOK_TOKENS_FILE`, optional). Empty =
  legacy single-token mode (`--token` / `IMOK_TOKEN`) for local dev. With a
  store, the legacy token is still accepted as an operator token.
- `tokens.go`: `tokenRecord` schema (token, label, allowed_names,
  allowed_domains, max_lifetime, max_requests, max_bytes, force_one_way,
  force_approve, created_at); `tokenStore` with `sync.RWMutex`, JSON array on
  disk, atomic write (temp file in the same folder, 0600, fsync, rename, folder
  fsync). Corrupt file = startup error (fail shut); missing file = empty store.
- Token lookup uses constant-time comparison over stored tokens (no map probe
  on the secret).
- Register auth (`authRegister`): store lookup first, then legacy `--token`
  constant-time compare; empty token on a protected server = sandbox; bad
  token = `invalid token`.
- Vanity locks: `allowed_names` (label; `name.base-domain` accepted; empty
  `--name` auto-claims a single allowed name; several names need a choice) →
  wrong name `E token not authorized for this subdomain`. `allowed_domains`
  (scheme/path stripped, `https://Acme.com/` → `acme.com`) → wrong domain
  `E token not authorized for this domain`. A token with any lock cannot claim
  an unlisted name or domain; an unrestricted token record behaves like the
  operator token.
- Ceilings clamped by `applyGrant` and `sessionLimit`: `max_lifetime` (Go
  duration, `"0s"` = none) caps the session length; `max_requests` and
  `max_bytes` are upper bounds (0 = none). The client may ask for less; the
  effective value is the lower one.
- Enterprise policy locks: `force_one_way` forces `policy.OneWay = true`;
  `force_approve` forces `policy.Access = "ask"`. Client flags cannot undo
  them.
- Admin REST API on the control host (behind the admin token, Bearer or Basic):
  - `POST /api/tokens`: create; generates `imok_live_<24 random bytes hex>` when
    `token` is empty; `201` with the full record; duplicate → `409`; invalid
    field → `400`; body limit 1 MB.
  - `GET /api/tokens`: JSON array, token masked as `imok_live_…abcd` (or
    `…abcd` for other prefixes); `?reveal=1` returns full values.
  - `DELETE /api/tokens/{token}`: remove from memory and disk, then
    `kickToken` sends `E token revoked`, closes the WebSocket and closes
    streams for every live tunnel of that token; `200 {"revoked":true,
    "disconnected":N}`; unknown → `404`.
  - No store configured → `404 token store not configured (use --tokens-file)`.
- Tunnel remembers `token`, `tokenLabel` (record label, `"shared"`, or
  `"sandbox"`).

### Milestone 2 — sandbox anti-abuse guard

- `limiter.go`: `countLimiter`, a fixed-window counter per key with pruning
  above 10k keys.
- Server flag `--sandbox-per-hour` (default 5, `0` = off), window 1 hour, key =
  WebSocket client IP (first `X-Forwarded-For`, else `RemoteAddr`).
- Checked at register for sandbox grants before any host is claimed: over the
  limit → `E sandbox rate limit exceeded: set IMOK_TOKEN for unlimited
  tunnels` and the socket closes. Counted per registration attempt.

### Milestone 3 — tamper-evident JSONL compliance audit log

- Server flag `--audit-log` (env `IMOK_AUDIT_LOG`, optional). `audit.go`:
  append-only file (create, 0600), one JSON line per event, mutex-serialized,
  fsync on close.
- Fields (always present): `ts` (UTC `RFC3339Nano`), `event`, `tunnel_host`,
  `token_label`, `visitor_ip`, `method`, `path`, `status`, `one_way`,
  `decision`, `cost`, `bytes_in`, `bytes_out`.
- Events: `tunnel_open`, `tunnel_close`, `request_allowed`, `request_denied`,
  `request_metered` (written in addition when `cost > 0`).
- Decisions: `open`, `approved`, `denied`, `timeout`, `rate_limited` (caps,
  flood limits, 413), `budget`. Ask deny → `denied`; ask timeout → `timeout`;
  tunnel offline/closed/bad body → `denied`.
- `bytes_in` = request body bytes; `bytes_out` = response body bytes (one-way:
  the 202 JSON); lifecycle events use status 0, empty method/path/ip.
- Never logs request bodies or header values (`Authorization`, `Cookie`, ...).
- Not a hash chain: tamper-evidence comes from append-only writes; ship or
  seal the file externally for stronger guarantees.

### Milestone 4 (0.4.0) — Stripe restricted key support

- `tokens.go`: `tokenRecord` adds `stripe_key` (omitempty; restricted keys only:
  `rk_live_...` or `rk_test_...`), `stripe_currency` (default `eur`, 3-letter
  lowercase code) and `unit_amount_cents` (int, >= 0; price of one credit in
  cents). Bad key prefix, bad currency or negative cents → validation error
  (`400` on POST).
- `GET /api/tokens` masks `stripe_key` with the same mask helper as the token
  unless `?reveal=1`; reveal returns the full value. `stripe_key` never enters
  the audit log, the inspector, `requests.json` or tunnel stats. Server logs
  only report Stripe failures (status + Stripe message), not the key.
- Client flags on `imok http`: `--stripe-key` (env `IMOK_STRIPE_KEY`),
  `--currency` (default `eur`), `--unit-cents` (default `100`, must be >= 1).
  They travel in `registerMsg.policy` (`stripeKey`, `currency`, `unitCents`).
  `pkg/imok.Config` gains `StripeKey`, `Currency`, `UnitCents`.
- Precedence: if the tunnel's token record has `stripe_key`, the record wins
  (and its currency/unit cents win when set), whatever the client sent.
- `stripe.go` (stdlib only: `net/http`, `net/url`, `encoding/json`):
  - `createCheckoutSession(stripeKey, successURL, cancelURL, tunnelHost,
    currency, credits, unitCents)`: `POST /v1/checkout/sessions` with
    `mode=payment`, one line item (`currency`, `unit_amount = credits *
    unitCents`, `quantity=1`, product name `imok credits for <host>`),
    `metadata[tunnel_host]`, `metadata[credits]`, Bearer key. Returns the
    Checkout URL and session id.
  - `verifyCheckoutSession(stripeKey, sessionID)`: `GET
    /v1/checkout/sessions/{id}`; paid only when `payment_status == "paid"`;
    credits from `metadata[credits]` (must parse and be > 0).
  - `stripeAPIBase` is a package variable (default `https://api.stripe.com`,
    the real Stripe API host) so tests point it at an `httptest` server.
  - Errors: non-2xx replies become `stripe <status>: <message>`; network and
    decode errors are wrapped.

### Milestone 5 (0.4.0) — visitor passes and the 402 edge paywall

- Tunnel state (under `policyMu`): `stripeKey`, `currency`, `unitCents`.
  `setPolicy` sets them from the register policy (sandbox tunnels clear the
  Stripe key and credits); `applyGrant` applies the token record's Stripe
  key/currency/unit cents. In 0.4.1 visitor passes and redeemed Stripe session
  ids moved to the Server-wide `passStore` (see Milestone 6).
- Visitor pass lookup (`passFromRequest`): `Authorization: Bearer imok_pass_...`
  first, then cookie `imok_pass` with the same prefix. Anything else is no pass.
- `admit` on a paywalled tunnel (`stripeKey != ""` and `price > 0`): before
  asking the owner and again under the lock, the pass must exist and hold at
  least `price` credits. Refusal → `402` with sentinel message
  `payment_required` and audit decision `budget`. On success `price` credits
  are deducted from the pass, `spent` and `allowed` are updated,
  `entry.Cost = price` (so `X-Imok-Cost` and `request_metered` still happen).
  `--budget` sizes the pack and no longer caps total sales on a paywalled
  tunnel (each pass is paid separately); caps (`--max-requests`, `--max-bytes`,
  flood limits) still apply. Without a Stripe key, credits and budget behave as
  in 0.3.0.
- `402` paywall response (`servePaywall`):
  - `Accept: application/json` or `X-Imok-Format: json`: `402` JSON
    `{"error":"payment_required","price":N,"pay_url":"https://<host>/_imok/pay"}`.
  - Otherwise: `402` dark HTML page with the tunnel host, price per request
    (`N credits` and the money value, e.g. `EUR 1.00`) and a **Pay with
    Stripe** button linking to `/_imok/pay`. No Stripe key or pass appears in
    the page.
  - Both send `Cache-Control: no-store`, `WWW-Authenticate: Bearer realm="imok
    pass"` and audit `request_denied` with decision `budget`.
- Reserved edge routes (`handleRequest`, after the concurrency and per-IP
  rate-limit guards, before caps and passes) exist
  only when the tunnel has a Stripe key; otherwise the paths go to the local
  app. Only `GET` is allowed (`405` otherwise). They do not deduct passes or
  count against caps/budget; they do get a normal request log row and audit
  line (`request_allowed` open / `request_denied` denied or budget).
  - `GET /_imok/pay` (`303 See Other` → Stripe Checkout URL): creates a
    session for a credit pack of `max(budget, price*10)` credits with
    `success_url=https://<host>/_imok/unlock?session_id={CHECKOUT_SESSION_ID}`
    (the literal placeholder is not escaped) and `cancel_url=https://<host>/`.
    Stripe errors → `502 payment provider error, try again soon`.
  - `GET /_imok/unlock?session_id=...`: missing id → `400`; already redeemed
    → `409 this checkout session was already redeemed` (checked before Stripe
    verification and atomically again when redeeming in the `passStore` after
    verification); Stripe verify error / unknown session → `502 payment
    provider error, try again soon`; not paid → `402 payment not completed
    yet, pay first: /_imok/pay`; paid → mint `imok_pass_<24 random bytes
    hex>`, store its credits in the `passStore`, mark the session used, set
    `Set-Cookie: imok_pass=...; Path=/; HttpOnly; Secure; SameSite=Lax;
    Max-Age=86400`, and return `200` with JSON
    `{"pass":"imok_pass_...","credits":N,"price":N}` for API callers or a dark
    HTML page showing the token for browsers.

### Milestone 6 (0.4.1) — pass persistence, failed-request refunds, edge guards

- Edge-route flood guards: `handleRequest` checks max concurrent requests and
  the per-IP rate limiter before the reserved `/_imok/pay` and `/_imok/unlock`
  routes (same order as 0.4.0; documented and tested in 0.4.1). Rapid
  `/_imok/pay` hits return `429` before a new Stripe POST; rapid `/_imok/unlock`
  is also `429`; audit decision `rate_limited`.
- `passes.go`: Server-wide `passStore` (mutex) with `passes map[string]int64`
  keyed by `tunnelHost + ":" + passToken`, and global `usedSessions
  map[string]bool` keyed by Stripe session id. `openPassStore(path)` loads the
  JSON file: missing/empty = empty store, corrupt JSON or an invalid entry
  (empty key, negative credits) = startup error (fail shut).
- Server flag `--passes-file` (env `IMOK_PASSES_FILE`, default empty =
  in-memory store on `Server`). With a path, each mint, deduction and refund
  saves the whole store atomically: temp file in the same folder, mode 0600,
  fsync, rename, folder fsync. `deduct`, `refund` and `redeem` roll back memory
  on a save error. Mint/deduction save failures return `500 could not save
  pass`; no free request and no unusable pass.
- Pass store is no longer reset by `setPolicy`: a pass works again when the
  same host reconnects, and with `--passes-file` it survives a server reload.
  Redeemed session ids are global, so a replay returns `409` across reconnects,
  tunnels and restarts.
- Refund on failed service: `refundFailedRequest` runs only for a two-way
  request on a Stripe-paywalled tunnel with `entry.Cost > 0` and a visitor
  pass. It is called when sending the new stream or data fails (`502 tunnel
  offline` / `tunnel write failed`), when `http.ReadResponse` fails (`502
  tunnel error`: local app closed, offline or timed out), and when the local
  app answers with status `>= 500`. It adds the charge back to the pass
  (`passStore.refund`, persisted when `--passes-file` is set), subtracts
  `spent`, and sets `entry.Cost = 0` so the failed response has no
  `X-Imok-Cost` and no `request_metered` line. One-way diode requests keep the
  charge (`202 Accepted` at the edge). Refund errors are logged and the charge
  stays.

### Kept from 0.3.0

- Control host auth (admin token, Bearer or Basic); per-IP rate limit
  (`--rate-limit` 5, `--rate-burst` 10); `--max-concurrent` 32.
- One-way data diode (`--one-way`): stream forgotten, client frames dropped,
  202 JSON at once, request bytes count toward `--max-bytes`.
- Anonymous sandbox: random name only, 15m / 50 req / 5 MB, 2 req/s burst 4,
  8 open requests, no credits, sandbox banner in the CLI.
- SDK `imok/pkg/imok` (`Listen`, `Config`, `Tunnel`, `ErrSessionLimit`,
  `ErrRefused`); CLI uses it.
- MCP `imok mcp`: `open_tunnel` (ttl default 10m, one-way default),
  `list_requests`, `close_tunnel`.

## 3. Stack

| Part | What |
|---|---|
| Language | Go 1.26, module `imok` |
| WebSocket | `github.com/coder/websocket` v1.8.17 |
| Terminal | `golang.org/x/term` v0.13.0 |
| QR code | `rsc.io/qr` v0.2.0 |
| Indirect | `golang.org/x/sys` v0.29.0 |
| SDK | `imok/pkg/imok` (stdlib + coder/websocket) |
| MCP | `mcp.go`: bufio scanner + encoding/json |
| Storage | token JSON file (atomic) and audit JSONL (append-only); no DB |
| Reverse proxy / TLS | Caddy with Cloudflare DNS module, wildcard cert |
| Process manager | systemd, listens `172.18.0.1:8088` |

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

shop backend ── POST/GET/DELETE /api/tokens (admin token) ──► control host
files: tokens.json (atomic writes, 0600) · audit.jsonl (append-only, 0600)
```

Control host (`--control-host`): `/ws` (open), `/` inspector, `/requests.json`,
`/_ask`, `/api/tokens[...]` (admin token required on all but `/ws`).

## 5. Workflows

### 5.1 Start a tunnel (CLI / SDK / MCP)

1. Register `R {name, domain, token, policy{access, price, budget,
   maxRequests, maxBytes, oneWay}}`.
2. `authRegister`: empty token on a protected server → sandbox grant; else
   store lookup (constant time), else legacy token compare; bad → `invalid
   token`.
3. Sandbox grant → hourly per-IP creation check (`--sandbox-per-hour`).
4. `registerTunnel`: vanity locks (names/domains), reserved names, host claim
   (random for sandbox), records `t.sandbox`, `t.token`, `t.tokenLabel`.
5. `setPolicy` (sandbox clamps; flood settings per tier),
   `applyGrant(rec)` (force_one_way / force_approve, request/byte ceilings),
   `lifetimeCeiling` = record `max_lifetime`.
6. `sessionLimit(t)` = min(server `--max-lifetime`, sandbox 15m, token
   ceiling). Reply `A {host, url, hosts, sandbox, expiresIn}`; audit
   `tunnel_open`.
7. Stats once per second; Ctrl+C / Close / revoke / expiry ends the tunnel;
   `handleWS` defer audits `tunnel_close`, unregisters hosts.

### 5.2 Visitor request

1. `/` unknown host → `404` offline page.
2. `handleRequest`: active++ → concurrency cap (`429`) → per-IP rate limit
   (`429`) → `admit` (ask, budget, caps) with decision string.
3. Body read (32 MB, `413`), `X-Forwarded-*` headers set, request written; `N`
   + `D` frames to the client.
4. Client forwards to `127.0.0.1:<port>`, returns response (`D`, `C`).
5. Server `http.ReadResponse`, copies headers (hop-by-hop removed),
   `X-Imok-Cost` when priced, streams the body, updates stats/log and audits
   `request_allowed` (+ `request_metered` when cost > 0).
6. Refusals: `deny` logs, writes the plain-text refusal and audits
   `request_denied` with the decision (`rate_limited`, `budget`, `denied`,
   `timeout`).

### 5.3 One-way diode (`--one-way` or `force_one_way`)

Same offer checks; after `N` + `D` are sent the stream entry is deleted (client
`D` frames dropped), `down += request bytes`, visitor gets `202
{"status":"accepted","stream_id":N}` JSON, audit `request_allowed` with
`one_way: true`; stream is cleaned up when the client closes it or after 60 s.

### 5.4 Token sale and revocation (shop flow)

1. Shop backend pays → calls `POST /api/tokens` with the package (label,
   allowed_names/domains, ceilings, locks) using the admin token.
2. Server validates, generates `imok_live_<48 hex>`, writes `tokens.json`
   atomically, returns `201` with the record. Shop sends the token to the
   buyer.
3. Buyer runs `imok http 3000 --token imok_live_...` (name optional if the
   token has exactly one allowed name).
4. Revoke: `DELETE /api/tokens/{token}` removes it from disk/memory and closes
   live sessions (`E token revoked`). The client treats the refusal as fatal;
   reconnecting with the old token gets `invalid token`.
5. `GET /api/tokens` lists masked tokens; `?reveal=1` for support cases.

### 5.5 Audit log

Every event is one line written by `auditLogger.log` from: `tunnel_open` /
`tunnel_close` (handleWS), `request_allowed` / `request_metered` /
`request_denied` (`handleRequest` / `deny`). The file is opened at startup
(`openAuditLog`, creates folders, 0600) and closed with fsync on server exit.

### 5.6 Stripe paywall flow

1. Priced tunnel registers with `policy{price, budget, stripeKey, currency,
   unitCents}` (or a token record with `stripe_key`, which wins).
2. Visitor request: `handleRequest` flood guards → `admit`. Paywalled tunnel and
   no valid pass → `402` (`servePaywall`: JSON for API callers, dark HTML with a
   Pay with Stripe button for browsers) + audit `request_denied` (`budget`).
3. `GET /_imok/pay` → `createCheckoutSession` (`POST /v1/checkout/sessions`,
   pack = `max(budget, price*10)`) → `303` to Stripe Checkout.
4. Visitor pays. Stripe redirects to `/_imok/unlock?session_id=...` with
   `{CHECKOUT_SESSION_ID}` filled in.
5. `handleUnlock` rejects a redeemed id (`409`), calls `verifyCheckoutSession`
   (`GET /v1/checkout/sessions/{id}`, `payment_status == "paid"`), rejects
   unpaid (`402`), then mints `imok_pass_...`, stores credits and marks the
   session used atomically in the Server `passStore` (saved to
   `--passes-file` when set), sets the `imok_pass` cookie and returns the pass
   (JSON or HTML).
6. Later requests with the cookie or `Authorization: Bearer imok_pass_...`
   pass the `admit` check, spend `price` credits from the pass (saved when
   `--passes-file` is set), and are audited as `request_allowed` +
   `request_metered` (`cost = price`). When the pass has fewer than `price`
   credits, the visitor gets the `402` paywall again.
7. If a two-way paywalled request fails before an answer (tunnel offline,
   read/tunnel error, local timeout) or the local app returns `5xx`, the
   charged `price` credits go back to that pass and the response has no meter
   cost. A one-way diode request keeps the charge because the `202` was
   delivered at the edge.

### 5.7 Self-host and local dev

- Self-host: README "Install your own copy". Deploy templates:
  `deploy/imok-tunnel.service` (token, admin token, tokens file, audit log,
  limits) and `deploy/Caddyfile`.
- Local dev: `./imok server --listen 127.0.0.1:8088 --public-scheme http
  --token testtoken --admin-token admin123 --tokens-file tokens.json
  --passes-file passes.json --audit-log audit.jsonl --sandbox-per-hour 2`;
  `./imok http 9112 --name demo1 --server ws://127.0.0.1:8088/ws --token
  testtoken`.

## 6. Configuration

Client env: `IMOK_TOKEN`, `IMOK_SERVER`.
Client flags: `--server`, `--name`, `--domain`, `--token`, `--local-host`,
`--access open|ask`, `--approve`, `--one-way`, `--price`, `--budget`,
`--max-requests`, `--max-bytes`, `--stripe-key` (`IMOK_STRIPE_KEY`),
`--currency` (default `eur`), `--unit-cents` (default `100`).
Server flags: `--listen` (127.0.0.1:8088), `--base-domain` (botarena.fun),
`--control-host` (`control.<base-domain>`), `--token` / `IMOK_TOKEN`,
`--admin-token` / `IMOK_ADMIN_TOKEN` (fallback token), `--public-scheme`,
`--max-lifetime` (0), `--rate-limit` (5), `--rate-burst` (10),
`--max-concurrent` (32), `--tokens-file` / `IMOK_TOKENS_FILE` (empty),
`--passes-file` / `IMOK_PASSES_FILE` (empty), `--sandbox-per-hour` (5),
`--audit-log` / `IMOK_AUDIT_LOG` (empty).
MCP: env `IMOK_SERVER`, `IMOK_TOKEN`; tool args `port`, `ttl`, `one_way`,
`name`, `token`.

## 7. Wire protocol (0.3.0, unchanged on the wire)

Binary frames `[1 byte][4 bytes stream id][payload]`, stream 0 = control.

| Type | Dir | Meaning |
|---|---|---|
| `R` | c→s | `{name, domain, token, policy{access, price, budget, maxRequests, maxBytes, oneWay}}` |
| `A` | s→c | `{host, url, hosts, sandbox, expiresIn}` |
| `E` | s→c | error text (`invalid token`, `token not authorized for this subdomain`, `token not authorized for this domain`, `token revoked`, `sandbox rate limit exceeded: ...`, `session limit reached: ...`) |
| `N` / `D` / `C` | both | new stream / data chunk (≤32 KB) / close stream |
| `S` / `T` | c→s / s→c | stats request / `statsMsg` |
| `Q` / `q` / `K` | s→c / s→c / c→s | ask / ask done / owner decision |

## 8. Repository layout

| Path | Lines | Role |
|---|---|---|
| `main.go` | 464 | flags, wizard, `runServer`, `runHTTP`, `runMCP` entry, usage |
| `server.go` | 1641 | registry, proxy, offer policy, sandbox, flood guard, diode, admin auth, token auth/grant, audit hooks, inspector |
| `passes.go` | 217 | server-wide pass store, atomic JSON file, deduct/refund, session redemption |
| `tokens.go` | 374 | token records, atomic JSON store, constant-time lookup, masks |
| `tokens_api.go` | 115 | `/api/tokens` GET/POST/DELETE, `kickToken` |
| `audit.go` | 97 | append-only JSONL audit logger |
| `stripe.go` | 158 | Stripe Checkout client (stdlib only): create/verify sessions, `IMOK_STRIPE_API_BASE` demo override |
| `stripe_test.go` | 813 | mock Stripe server, paywall tests, reconnect/reload persistence, refunds |
| `limiter.go` | 141 | per-IP token bucket, fixed-window counter, client IP |
| `protocol.go` | 128 | frames and JSON messages (server side) |
| `stream.go` | 55 | queued reader for one stream |
| `client.go` | 113 | CLI reconnect loop, SDK callbacks, stats conversion |
| `approve.go` | 159 | terminal approver (`y`/`a`/`n`) |
| `cli.go` | 601 | terminal dashboard |
| `mcp.go` | 368 | MCP JSON-RPC 2.0 stdio server, 3 tools |
| `pkg/imok/imok.go` | 655 | embeddable SDK |
| `server_test.go` | 1115 | auth, limits, diode, budget, ask, tokens, sandbox cap, audit |
| `sdk_mcp_test.go` | 590 | sandbox, SDK end to end, MCP |
| `skills/imok-tunnel/SKILL.md` | 133 | agent skill |
| `README.md` | 687 | user/operator docs |
| `deploy/` | ~44 | systemd + Caddy templates (placeholders only) |
| `AUDIT.md` | this file | audit report |

## 9. Tests and verification (what was actually run)

- `gofmt -l -w *.go pkg/imok/*.go` clean, `go vet ./...` clean,
  `go test ./...` pass, `go test -race ./...` pass.
- 26 Go tests (all pass, race-clean). New in 0.4.0 (`stripe_test.go`):
  - `TestStripePaywallFlow`: mock Stripe `httptest` server (`POST` and `GET`
    `/v1/checkout/sessions`). Unpaid request → `402` HTML (contains host,
    `Pay with Stripe`, `/_imok/pay`, price) and `402` JSON via `Accept:
    application/json` and `X-Imok-Format: json` (`error payment_required`,
    `price 2`, `pay_url`). `GET /_imok/pay` → `303` to mock Stripe URL; form
    checked: `mode=payment`, currency `eur`, `unit_amount 1000` (20 credits ×
    50 cents), `quantity 1`, `metadata[tunnel_host]`, `metadata[credits] 20`,
    `success_url` with the literal `{CHECKOUT_SESSION_ID}`, `cancel_url`,
    `Authorization: Bearer rk_test_flowkey`. `GET /_imok/unlock?session_id=
    cs_test_123` → `200`, pass `imok_pass_` + 48 hex, cookie `HttpOnly`,
    `Secure`, `SameSite=Lax`, JSON credits 20 / price 2. Replay `cs_test_123`
    → `409`. 10 requests with the cookie or Bearer pass → `200` with
    `X-Imok-Cost: 2`; 11th → `402` JSON again. Browser unlock
    (`cs_test_browser`, 2 credits) → HTML with the pass; one request `200`,
    next `402`. Unpaid session → `402`; unknown session → `502`; missing
    `session_id` → `400`. Without a Stripe key, `/_imok/pay` goes to the local
    app (`200`).
  - `TestStripeTokenRecordPrecedenceAndMasking`: record with `stripe_key`,
    `USD`, 50 cents → `GET /api/tokens` masks the key (`…9876`) and hides the
    full value, `?reveal=1` shows it; client policy key `rk_test_client_key_0000`
    is overridden by the record (Stripe call uses the record key; form uses
    `usd` and unit amount 1000 for 20 credits). A `402` refusal is audited;
    the audit log, inspector and `/requests.json` contain no `rk_test_` value.
    Bad key (`sk_live_`), bad currency (`euro`), negative cents → record
    validation error.
  - `TestStripePayRateLimited`: with `rateLimit=1`, `rateBurst=2`, two quick
    `GET /_imok/pay` calls give `303` and two mock Stripe POSTs; the third
    gives `429 rate limit exceeded` and no new Stripe POST; a rapid
    `/_imok/unlock` also gets `429`. The request log and audit file record
    `request_denied` with decision `rate_limited`, and the audit line has no
    Stripe key.
  - `TestStripeCLIFlags`: `parseHTTPArgs` accepts `--stripe-key`, `--currency`
    (lowercased), `--unit-cents`; defaults `eur` / `100` / empty key; rejects
    non-restricted key, bad currency, `0` and non-numeric cents; protocol
    JSON carries `stripeKey`, `currency`, `unitCents`.
- New in 0.4.1 (`stripe_test.go`):
  - `TestStripePassPersistsAcrossReconnectAndReload`: with `--passes-file`,
    pay → unlock gives a 20-credit pass; one request leaves 18 and writes the
    file atomically with mode 0600. Close the tunnel and reconnect the same
    host → pass works again (16 credits) and replaying the session id → `409`.
    Stop the server and start a fresh one from the same passes file → pass
    works (14 credits) and replaying the session id → `409`.
  - `TestStripeRefundOnLocalFailure`: local app `500` → visitor gets `500`,
    balance returns to 20, no `X-Imok-Cost`. Offline tunnel (client closes
    while request is in flight) → visitor gets `502`, balance returns to 20.
    One-way diode request → `202`, balance stays 18 (charge kept).
  - `TestStripePayRateLimited` (from 0.4.0) covers fix 1: rapid `/_imok/pay`
    returns `429` before a new Stripe POST, and rapid `/_imok/unlock` returns
    `429`.
- 20 tests from 0.3.0 and earlier still pass unchanged (control host auth, rate limit,
  concurrency, diode leak, budget/caps, ask-first, sandbox register/limits,
  token API/revoke, sandbox cap, audit, client IP, SDK, MCP).
  - `TestTokensAdminAPIAndPersistence`: `/api/tokens` needs auth (401);
    POST generates `imok_live_` + 48 hex, `201`, normalizes domain
    `https://acme.com` → `acme.com`, `created_at` set; file is a JSON array,
    mode 0600, holds the token; reload from disk finds the same record;
    GET masks (`imok_live_…abcd`) and `?reveal=1` shows; token tunnel claims
    its allowed name, `force_one_way` applied, ceilings clamped (10 req, 1 MB,
    expires 30m), `sandbox` false; single allowed name auto-claimed; two-name
    token without a name → `name required for this token`; wrong name →
    `token not authorized for this subdomain`; wrong domain →
    `token not authorized for this domain`; allowed domain accepted; token
    with only domains auto-claims one, refuses others; `force_approve` turns
    `Access` to `ask` with a client asking for `open`; client asking for fewer
    requests than the ceiling keeps 2; lifetime ceiling 10m; duplicate token
    → 409; bad `max_lifetime` / bad name → 400.
  - `TestTokenDeleteRevokesLiveSession`: request works, DELETE without auth
    401, DELETE → `{"revoked":true,"disconnected":1}`, live WebSocket closes,
    token gone from memory and disk, tunnel unregistered, re-register →
    `invalid token`, second DELETE → 404, legacy shared token still works with
    a store configured, API without store → 404.
  - `TestSandboxPerHourLimit`: limit 2 → two registrations pass, third →
    `sandbox rate limit exceeded: set IMOK_TOKEN for unlimited tunnels`;
    another IP (`X-Forwarded-For: 9.9.9.9`) still passes; limit 0 = off
    (4 pass); `countLimiter` unit: limit, other key, limit 0, window reset.
  - `TestAuditLog`: priced tunnel → `request_allowed` (POST `/paid?x=1`, 200,
    decision `open`, cost 2, bytes_in 15, bytes_out 5, host, label `shared`,
    visitor IP set) + `request_metered` (cost 2); over budget → 402 decision
    `budget`; ask deny → 403 decision `denied`; rate limit 429 → decision
    `rate_limited`; one-way → 202 `one_way: true`; sandbox request label
    `sandbox`; `tunnel_open`/`tunnel_close` for shared and sandbox; every
    `ts` parses as RFC3339Nano; every decision in the allowed set; file
    contains none of `TOPSECRETBODY`, `secret-auth-value`,
    `secret-cookie-value`, `Authorization`, `Cookie`, `secret-response`,
    `testtoken`.
  - `TestClientIPPrecedence`: `CF-Connecting-IP` wins over `X-Forwarded-For`;
    a non-IP value falls back to the first XFF entry; no headers → `RemoteAddr`.
  - 15 tests from 0.2.0 still pass unchanged (control host auth, rate limit,
    concurrency, diode leak, budget/caps, ask-first, sandbox register/limits,
    SDK, MCP).
- Local CLI/API checks with real binaries (0.3.0): POST token → `201` with
  `imok_live_…`; GET masked + reveal; `tokens.json` mode `-rw-------`;
  CLI tunnel with the sold token and `--name shop1` shows `diode one-way`
  (forced) and visitor gets `202 {"status":"accepted","stream_id":1}`; wrong
  name stops the client with `server refused tunnel: token not authorized for
  this subdomain`; DELETE live token → `{"disconnected":1,"revoked":true}`;
  audit file has `tunnel_open` (label `shop-acme`, `one_way true`),
  `request_allowed` (POST `/hook`, 202, bytes_in 2, bytes_out 36, visitor
  127.0.0.1) and `tunnel_close`; sandbox with `--sandbox-per-hour 2`: two
  anonymous CLI tunnels up, third refused with the exact message.
- Unit tests cover logic; live VPS checks are in section 9.1 below.

0.4.1 local checks: `gofmt` clean, `go vet ./...` clean, full
`go test -race ./...` pass with the mock Stripe server above; `./imok version`
prints `imok 0.4.1`. 0.4.0 is live on the VPS and was checked separately (see
the deploy note in the commit); 0.4.1 is not deployed yet. Real Stripe Checkout
is not called in tests (mock only); no live Stripe key was used.

### 9.1 Live VPS verification (after deploy)

Deployed `imok-server` 0.3.0 to the VPS (binary replaced, unit updated with
`IMOK_TOKENS_FILE`, `IMOK_AUDIT_LOG`, `--rate-limit 5 --rate-burst 10
--max-concurrent 32 --sandbox-per-hour 5`; service active; log shows
`tokens file true · audit log true · sandbox 5/h per IP`). Live results:

- `POST /api/tokens` on `hub.botarena.fun` with Bearer admin token → `201`
  `imok_live_…` (`label live-shop`, `allowed_names [liveshop]`,
  `force_one_way true`, `max_requests 5`, `max_lifetime 20m`); file
  `tokens.json` created on the server, mode 0600.
- `GET /api/tokens` → masked token `imok_live_…3b46`; record fields shown.
- CLI tunnel with the sold token and `--name liveshop` (no `--one-way` flag)
  → terminal shows `diode one-way` (forced by token); `curl -d hello
  https://liveshop.botarena.fun/live-hook?z=1` → `202
  {"status":"accepted","stream_id":1}`.
- CLI with the same token and a wrong name → `server refused tunnel: token
  not authorized for this subdomain` (client stops, no retry loop).
- `DELETE /api/tokens/<token>` while the tunnel was live → `{"disconnected":1,
  "revoked":true}`; token gone from `tokens.json`; later `POST` created
  `live-shop2` (`liveshop2`), visitor 202, `DELETE` → `revoked` (tunnel had
  already closed).
- Audit log on the VPS: `tunnel_open` (label `live-shop`, `one_way true`),
  `request_allowed` (POST `/live-hook?z=1`, 202, bytes_in 5, bytes_out 36),
  `tunnel_close`; `audit.jsonl` mode 0600. First live check showed
  `visitor_ip 172.68.234.243` (a Cloudflare edge IP, because XFF is the CF
  edge). Fixed `clientIP` to prefer `CF-Connecting-IP`, redeployed, and a
  second check logged the real visitor IP `46.11.246.241`.
- Live sandbox creation cap (5/h per IP): six anonymous CLI starts from the
  same IP → first five got random `*.botarena.fun` URLs, the sixth got
  `server refused tunnel: sandbox rate limit exceeded: set IMOK_TOKEN for
  unlimited tunnels` (client stops).

Note: the proxy is on (orange cloud) for `*.botarena.fun`, so Cloudflare sets
`CF-Connecting-IP`; a host served without Cloudflare could spoof that header
unless Caddy `trusted_proxies` is configured.

Not tested or not present: ask timeout event live (decision `timeout` path is
code-reviewed only; 60 s timer not exercised in tests), token revoke racing an
in-flight request, concurrent `POST /api/tokens` from two processes (single
server process holds the file), disk-full behaviour of the atomic write,
Windows build, MCP against a real Claude Code / Cursor client, browser visual
check of the inspector, hash-chained audit log, `GET /api/tokens/{token}` single
record (not offered).

## 10. Security posture and gaps

Built in 0.3.0:

- Token store on disk: atomic writes, 0600, constant-time compare, fail shut on
  corrupt file; token values masked in list responses.
- Vanity name/domain locks and server-side ceilings and policy locks cannot be
  overridden by the client.
- Revocation drops live sessions immediately.
- Sandbox creation capped per IP per hour (in memory).
- Append-only audit log without bodies or headers.
- Existing: control host auth, rate/concurrency limits, diode enforcement,
  sandbox, TLS at Caddy, 32 MB body limit, 1 MB WS frame limit, sanitized
  templates.

Still open:

- **Token values are stored in plain text** in `tokens.json` (needed to look
  them up); mode 0600 and server-side only. Hash-at-rest would need a different
  lookup (prefix + hash). Back up the file like a secret.
- **One admin token** for inspector, `/api/tokens`, `/_ask`. No separate shop
  role, no per-admin accounts, no audit of who called the API.
- **No token status field**: revoke = delete. No expiry date on token records
  (only max tunnel lifetime), no usage quota across sessions.
- **Sandbox creation counter is in memory** and resets on restart; fixed hour
  window from the first registration. No global cap on anonymous tunnels.
- **Audit log**: append-only but not hash-chained or signed; a local root user
  can rewrite it. No rotation (grows forever), no log of admin API calls.
  Path includes the query string.
- **Stripe paywall limits**: passes live in a Server-wide store keyed by
  `tunnelHost + ":" + passToken`; redeemed Stripe session ids are global.
  Reconnects on the same host keep passes; with `--passes-file` they and the
  redeemed ids also survive a server restart (atomic 0600 JSON; corrupt file =
  startup error). Without `--passes-file` they are in memory only and a
  restart loses paid credits. The pass file holds live pass tokens, so treat
  it as a secret. There is no Stripe refund, ledger or webhook check; payment
  is verified only by `payment_status == "paid"` from the restricted key's
  GET session call. Failed two-way requests refund pass credits when the local
  app is offline, times out or returns `5xx`; a one-way diode request keeps
  the charge. `/_imok/pay` and `/_imok/unlock` are unauthenticated by design
  (the visitor pays) but sit behind the tunnel's concurrency and per-IP
  rate-limit guards, so hammering `/_imok/pay` hits `429` before a new Stripe
  call is made (`TestStripePayRateLimited`). The Stripe key travels in the
  tunnel register message like the token and in the token JSON file in plain
  text; logs never print it. The Stripe API host is `https://api.stripe.com`
  (the website host `stripe.com` is not the API); `IMOK_STRIPE_API_BASE`
  overrides it for mock demos and must stay unset in production.
- **State per session**: reconnect resets meter, budget, caps.
- **Approval is terminal only**; no browser approval page, no SSO.
- **One-way**: request body read fully (up to 32 MB) before 202; slow clients
  hold a request slot.
- **MCP**: the agent process inherits `IMOK_TOKEN`; one tunnel per MCP process.
- **Client IP trust**: `CF-Connecting-IP` is trusted when it is a valid IP.
  Without Cloudflare in front, a visitor can spoof it to dodge per-IP limits;
  set Caddy `trusted_proxies` or keep the orange cloud on.
- **Single VPS, single process**: no HA; restart drops all tunnels. Sandbox
  creation counters and rate buckets reset on restart.
- **Secrets to rotate** (outside the repo): VPS root password, Cloudflare API
  token shared in chat, `/tmp/imok_token.txt`. Move SSH to keys.
- **x402, audit log rotation/shipping, rate-limit tests over refill time,
  fuzzing** are not done.

## 11. Roadmap options (not built)

1. Hash-chained or signed audit log + external shipping + rotation.
2. Token usage tracking across sessions, token expiry date, key rotation.
3. x402 v2 on `402`: `PAYMENT-REQUIRED` header, facilitator verify/settle,
   `PAYMENT-RESPONSE`. (Stripe Checkout 0.4.0 covers card payment: `/_imok/pay`
   + `/_imok/unlock`.)
4. Browser approval page (owner login) beside the terminal.
5. Global per-IP limits on anonymous tunnel creation.
6. WebSocket passthrough, raw TCP/UDP listeners.
7. `/.well-known/imok` metadata for agents.
8. Custom domains with on-demand TLS + TXT ownership check.
9. Inspector/admin accounts and API audit trail.
10. Rotate VPS password, Cloudflare token; SSH keys.
