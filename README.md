# imok tunnel

Instant public URLs for localhost. One Go binary. No account. Any subdomain gets HTTPS on first request.

```
  imok http 3000
  → https://myapp.botarena.fun -> http://127.0.0.1:3000
```

## Download

Prebuilt binaries: https://github.com/isgudtek/imok/releases/latest (`imok-darwin-arm64`, `imok-linux-amd64`). Or build it: `go build -o imok .` (Go 1.26+). One binary runs both `imok server` and `imok http`.

An agent skill for this repo lives in [`skills/imok-tunnel/SKILL.md`](skills/imok-tunnel/SKILL.md): where to download, how to configure, and recipes.

Want your own copy with your own domain? Jump to [Install your own copy](#install-your-own-copy-self-host).

## Why this is better than ngrok / Cloudflare Tunnel / Pinggy

| | imok | ngrok | Cloudflare Tunnel | Pinggy |
|---|---|---|---|---|
| Account needed | No | Yes | Yes + domain on Cloudflare | No (short free sessions) |
| Free random URL | Yes | 1 static-ish URL | Yes, needs config | Yes, expires |
| Chosen name without signup | Yes (first come) | Paid | Needs account | Paid |
| Zero-config custom subdomain + TLS | Yes, cert issued on first request | Paid / custom domain setup | Needs DNS route per name | Paid |
| Requested custom domain | Yes, connect with `--domain` | Paid | Needs hostname on your CF zone | Paid |
| Self-hosted, unlimited bandwidth | Yes | No | No | No |
| Live inspector (tunnels + request log) | Yes, built in | Paid parts | No | No |
| Open source core in one binary | Yes (Go) | No | No | No |
| Raw TCP / UDP | Roadmap | Paid for some | Yes | Limited |
| Global anycast edge / DDoS shield | No (one VPS) | Yes | Yes | Yes |

Honest trade-off: ngrok and Cloudflare have a global network. This project wins on zero signup, zero config, your own domain, self-hosting, and a built-in inspector. For a hackathon, that is the demo: one command, a new URL under our domain, HTTPS works at once, no account, no DNS edit per tunnel.

## How it works

```
Browser ──HTTPS──▶ Caddy (443, one wildcard cert for *.botarena.fun via DNS-01)
                      │
                      ▼
                imok server (Go, 127.0.0.1:8088)
                 ├─ routes Host: name.botarena.fun -> tunnel session
                 ├─ /ws   control channel (one WebSocket per client)
                 └─ /     inspector page (hub.botarena.fun)
                      ▲
                      │ outbound WebSocket (wss://hub.botarena.fun/ws)
                imok http 3000 (your machine)
                      │
                      ▼
                127.0.0.1:3000
```

- One outbound WebSocket from the client carries many streams. Streams are framed as `[1 byte type][4 byte stream id][payload]`.
- For each public HTTP request, the server asks the client to open one stream to the local port, sends the HTTP request on it, and streams the response back. The local app does not need HTTP support in the client, so raw TCP streams are possible later.
- Caddy holds one Let's Encrypt wildcard certificate for `*.botarena.fun`. It obtains and renews it automatically with a DNS-01 challenge through the Cloudflare API. New tunnel names need no new certificate.
- Each tunnel keeps small counters (total, active, up/down bytes, status classes) and the last 20 requests, so the client can show live stats in the terminal.
- The server still exposes `/_ask` as an allow-list for on-demand TLS, in case a fallback site block for custom domains is added later.
- Server memory: one process, a few goroutines and small buffers per tunnel. For 1000 open tunnels expect roughly 100–250 MB RAM. Set `LimitNOFILE=65536` for the service.

## Run the server

```
go build -o imok .
./imok server --listen 127.0.0.1:8088 --base-domain botarena.fun --control-host hub.botarena.fun
```

Flags:
- `--listen` address (default `127.0.0.1:8088`)
- `--base-domain` domain for tunnel names (default `botarena.fun`)
- `--control-host` host for control and inspector (default `control.<base-domain>`)
- `--token` optional shared secret; when set, clients must pass `--token` (or set `IMOK_TOKEN`). The deploy sets it in the systemd unit.
- `--max-lifetime` close each tunnel after this duration, e.g. `1h` (default 0 = no limit). The deploy uses `1h` (free plan session). The client shows the time left, stops when the limit is reached, and does not reconnect.
- `--passes-file` JSON file for visitor passes and redeemed Stripe sessions (or `IMOK_PASSES_FILE`; default empty = memory only). Writes are atomic with mode 0600. With this flag, paid credits and single-use session ids survive tunnel reconnects and server restarts.
- `--public-scheme` scheme printed in URLs (default `https`)

## Run the client

No arguments in a terminal starts a quick setup. Type the port, then enter or
change the offer flags; Enter keeps the value in brackets:

```
imok quick setup — Enter keeps the value in brackets
  server wss://hub.botarena.fun/ws, Ctrl+D cancels
  token (blank = anonymous sandbox):
  local port [3000]: 9112
  name (blank = random; needs a token): myapp
  access: open or ask [open]: ask
  one-way diode: discard app responses? yes or no [no]:
  price per request in credits (0 = free) [0]: 5
  budget in credits (0 = no limit) [0]: 100
  max requests (0 = no limit) [0]:
  max bytes, e.g. 10MB (0 = no limit) [0]:
```

If `IMOK_TOKEN` is not set, the setup asks for the token first. Leave it blank
for the anonymous sandbox. A wrong token is refused (`server refused tunnel:
invalid token`) and the client stops.

`./imok` with no arguments and `./imok http` with no port both start this setup when
stdin is a terminal. Ctrl+D cancels. With stdin as a pipe, both keep the old
behaviour (usage or error), so scripts are not affected.

```
imok http 3000                          # random name, e.g. https://k7f2xq9a.botarena.fun
imok http 3000 --name myapp             # https://myapp.botarena.fun
imok http 3000 --domain app.example.com # custom domain (CNAME to the tunnel server first)
```

Flags: `--server` (default `wss://hub.botarena.fun/ws`, or `IMOK_SERVER`), `--name`, `--domain`, `--token` (or `IMOK_TOKEN`), `--local-host` (default `127.0.0.1`), `--one-way`.

### Anonymous sandbox (no token)

When the server has a token configured, a client with no token still works.
It gets a limited sandbox tunnel:

- random subdomain only (`--name` and `--domain` are refused with `custom names need a token`),
- lifetime 15 minutes, 50 requests, 5 MB of traffic,
- tighter flood limits: 2 requests/s per IP (burst 4), 8 open requests,
- no credits: `--price` and `--budget` are ignored,
- the terminal shows `sandbox mode (15m / 50 req) · set IMOK_TOKEN for custom names and higher limits`.

With the token, the tunnel gets the server defaults (for example 1 hour on the
public service, 5 requests/s per IP burst 10, 32 open requests).

### One-way data diode (`--one-way`)

`imok http 3000 --one-way` turns the tunnel into a one-way gate:

- ask-first, budget and caps work as usual;
- the visitor's request (headers and body) is forwarded to the local app;
- the visitor gets `202 Accepted` at once with `{"status":"accepted","stream_id":N}`;
- every byte the local app sends back is discarded on the server, so status
  codes, headers, stack traces and secrets never reach the visitor;
- the client also drains and discards the local app response, so the app does
  not block;
- request bytes count toward `--max-bytes` (no response bytes exist to count);
- the terminal shows `diode one-way` in the right column.

### Permissioned and metered tunnels (the offer)

The client can offer a tunnel that is not open to all. The server enforces the offer for every visitor request (plus the server's flood limits: rate per visitor IP and max open requests per tunnel):

```sh
imok http 3000 --approve                          # ask-first access
imok http 3000 --price 5 --budget 100              # priced requests, 100-credit budget
imok http 3000 --max-requests 50 --max-bytes 100MB # caps for the session
imok http 3000 --approve --price 2 --budget 10     # all of it together
```

- `--approve` (same as `--access ask`): every new visitor request stops and shows up in the owner's terminal as `ASK GET /book from <ip> — y+Enter allow · a always · n deny`. Type `y` and Enter to allow this one request, `a` and Enter to allow all requests for the rest of the session, or `n` and Enter to deny. No answer in 60 s means deny. The visitor gets `403` with the reason. When the owner allows all, the access mode changes to `open`.
- `--price N` and `--budget N`: each allowed request costs `N` credits (the meter counts them, the server adds an `X-Imok-Cost` response header). When the next request would pass the budget, the visitor gets `402` with the credits left and the price. Without a Stripe key, credits are a plain counter. With `--stripe-key`, the `402` becomes a real paywall (next section).
- `--max-requests N`: after `N` allowed requests the visitor gets `429`.
- `--max-bytes SIZE` (for example `30KB`, `100MB`): after that many response bytes the visitor gets `429`.
- Default (no flags) is `open` and unmetered, same as before.

The terminal shows the offer in the right column: `mode ask-first` or `mode open`, `meter 4/5 cr @2`, and the caps `req 2/4 · 42 B/1.0 MB`. The left log keeps refused requests too, with their status codes (`403`, `402`, `429`).

The deploy needs the shared token: `imok http 3000 --token <token>` or `export IMOK_TOKEN=<token>`.

In a terminal, the client uses two columns. The right column holds a small QR code (half-height blocks) and the stats summary: request count, active requests, status classes (2xx/3xx/4xx/5xx), bytes down/up. The left column shows the tunnel URL, the local URL, the time left on the free plan, and the request log, which flows upward with the newest request at the bottom. On small terminals (below about 83 columns or too few rows) it falls back to one column. The client asks the server for stats once per second over the same WebSocket (`frameStatsReq` / `frameStats`). The server keeps only small counters and the last 20 requests per tunnel. When output is not a terminal, the QR is skipped and stats print as one plain line when they change.

The client reconnects by itself with backoff. Ctrl+C stops cleanly.

### Stripe paywall (`402` → real checkout) for priced tunnels

Add `--stripe-key` to a priced tunnel and the `402` becomes a real paywall. Only
Go's standard library is used (`net/http`, `net/url`, `encoding/json`); there is
no Stripe SDK. Stripe restricted keys only (`rk_live_...` or `rk_test_...`).

```sh
imok http 3000 --price 2 --budget 20 --stripe-key rk_live_...   # 2 credits per call, 20-credit pack
imok http 3000 --price 1 --stripe-key rk_test_... --currency usd --unit-cents 50
```

Flags: `--stripe-key` (or `IMOK_STRIPE_KEY`; the token record's `stripe_key`
wins), `--currency` (default `eur`), `--unit-cents` (price of one credit in
cents, default `100`; `50` = 0.50 per credit).

How it works:

- The tunnel record in the store may carry `stripe_key`, `stripe_currency` and
  `unit_amount_cents`. If `stripe_key` is set there, it takes precedence over
  the client's `--stripe-key`, and its currency/unit cents win too. The key is
  masked in `GET /api/tokens` like the token itself, unless `?reveal=1`. It is
  never written to the audit log, the inspector or `requests.json`.
- A request to a paywalled tunnel needs a visitor pass: `Authorization: Bearer
  imok_pass_...` or the `imok_pass` cookie. The server keeps a server-wide pass
  store: passes are keyed by tunnel host + pass token, so they work again when
  the same host reconnects; redeemed Stripe session ids are global keys, so a
  session id cannot be replayed on any tunnel or after a restart. With
  `--passes-file` (or `IMOK_PASSES_FILE`) the store is saved atomically (mode
  0600) on every mint, deduction and refund; without it the store is in memory
  only.
- No pass, or too few credits left → `402 Payment Required`:
  - API callers (`Accept: application/json` or `X-Imok-Format: json`):
    `{"error":"payment_required","price":N,"pay_url":"https://<host>/_imok/pay"}`
  - Browsers: a dark HTML page with the tunnel host, the price per request
    and a **Pay with Stripe** button.
- A pass with enough credits pays the request: the server deducts `price`
  credits and allows the request (it still counts as `request_metered` in
  `audit.jsonl`, with `cost`). When the pass runs out, the visitor gets `402`
  again. With a Stripe key, `--budget` only sizes the credit pack; it does not
  cap total sales, because each pass is paid for separately.
- Refund on failed service: on a two-way paywalled tunnel, if the local app is
  offline, times out, the tunnel fails before an answer, or the local app
  returns a `5xx`, the server adds `price` credits back to that visitor's pass
  and omits `X-Imok-Cost` / the metered cost. One-way diode requests keep the
  charge, because the `202 Accepted` was delivered at the edge. The refund is
  saved to `--passes-file` too.
- `GET /_imok/pay` on the tunnel host creates a Stripe Checkout Session for a
  credit pack of `max(budget, price*10)` credits:
  `mode=payment`, one line item with `unit_amount = credits * unitCents`,
  quantity 1, `metadata[tunnel_host]` and `metadata[credits]`,
  `success_url=https://<host>/_imok/unlock?session_id={CHECKOUT_SESSION_ID}`,
  `cancel_url=https://<host>/`. The visitor gets `303 See Other` to Stripe.
- `GET /_imok/unlock?session_id=...` asks Stripe for that session and checks
  `payment_status == "paid"`. A session id can be redeemed only once (globally,
  across reconnects, tunnels and restarts with `--passes-file`): a replay
  gets `409 Conflict`. On success the server mints `imok_pass_<48 hex>`, adds
  the credits to the pass store, sets the cookie
  `imok_pass=...; Path=/; HttpOnly; Secure; SameSite=Lax; Max-Age=86400` and
  returns the pass: JSON (`{"pass":"imok_pass_...","credits":N,"price":N}`)
  for API callers, or a dark HTML page with the token for browsers.
- The two edge routes exist only on tunnels with a Stripe key; otherwise the
  request goes to the local app as usual. They sit behind the tunnel's
  concurrency and per-IP rate-limit guards (`429` when exceeded), and do not
  count against caps, budget or passes.
- The Stripe API base is `https://api.stripe.com`; tests replace it with a
  mock server. For a demo without real payments, set `IMOK_STRIPE_API_BASE`
  to a mock Stripe server URL on the server; leave it unset in production.

```sh
# 1. unlock with curl after paying on the Stripe page
curl -s -H 'Accept: application/json' \
  "https://<host>/_imok/unlock?session_id=cs_test_..."
# -> {"pass":"imok_pass_...","credits":20,"price":2}

# 2. use the pass as a Bearer token until the credits run out
curl -s -H "Authorization: Bearer imok_pass_..." https://<host>/api/data
# -> 200 ... X-Imok-Cost: 2
```

### What a visitor sees

| Situation | Status | Body |
|---|---|---|
| Request allowed (open, or owner allowed) | app's status | app's response |
| Tunnel name is not online | `404` | small HTML page: "No tunnel is online at <host>" |
| Ask-first, owner denied | `403` | `access denied by the owner` |
| Ask-first, no owner answer in 60 s | `403` | `access request timed out: the owner did not answer` |
| Ask-first, tunnel closed while waiting | `502` | `tunnel closed` |
| Priced tunnel, budget would be passed (no Stripe key) | `402` | `payment required: N credits left, this request costs M credits` |
| Priced tunnel with Stripe key, no pass or pass empty | `402` | JSON `{"error":"payment_required","price":N,"pay_url":"..."}` or dark HTML page with **Pay with Stripe** |
| Stripe key set: `GET /_imok/pay` | `303` | redirect to Stripe Checkout for a `max(budget, price*10)` credit pack |
| Stripe key set: `GET /_imok/unlock?session_id=...`, session paid and new | `200` | pass token (JSON or HTML) + `Set-Cookie: imok_pass=...` |
| Same session id redeemed again | `409` | `this checkout session was already redeemed` |
| Session not paid yet | `402` | `payment not completed yet, pay first: /_imok/pay` |
| Stripe error or unknown session | `502` | `payment provider error, try again soon` |
| Request cap reached | `429` | `request limit reached: this tunnel sells N requests` |
| Byte cap reached | `429` | `traffic limit reached: X of Y used` |
| Request body bigger than 32 MB | `413` | `request body too large` |
| Flood: too many requests per second from one IP | `429` | `rate limit exceeded, try again soon` |
| Flood: too many open requests on this tunnel | `429` | `too many concurrent requests: this tunnel allows N at once` |
| One-way diode, request allowed | `202` | JSON `{"status":"accepted","stream_id":N}` |
| Tunnel write failed or local app unreachable | `502` | `tunnel offline` / `tunnel error: ...` |

With ask-first, the budget and cap checks run before the owner is asked, so the
owner is not bothered by a request that cannot be paid or served today.
The flood limits run before the offer: every visitor request counts, refused or not.

### Control host auth and flood limits

The control host (`--control-host`, default `control.<base-domain>`; direct IP
hits count too) serves `/ws`, `/`, `/requests.json` and `/_ask`.

- `/ws` is the tunnel WebSocket; it checks the register token itself.
- `/`, `/requests.json` and `/_ask` need the **admin token**: either
  `Authorization: Bearer <admin token>` or HTTP Basic with the admin token as
  the password (any user name, for example `curl -u admin:<admin token>`).
  Without it the answer is `401` with `WWW-Authenticate: Basic`.
- The inspector page works with Basic auth: the browser asks once and the page
  keeps sending the login with its `/requests.json` fetch.
- The admin token is `--admin-token` (or `IMOK_ADMIN_TOKEN`), with fallback to
  `--token`. If both are empty (local dev), the control host is open and the
  server logs a warning.

Server flood flags:

- `--rate-limit N` (default 5, 0 = off) and `--rate-burst N` (default 10):
  token bucket per visitor IP and per tunnel. The visitor IP comes from
  `CF-Connecting-IP` (Cloudflare sets the real visitor when the host is
  proxied), else the first `X-Forwarded-For` entry (Caddy), else `RemoteAddr`.
  If a host reaches the origin without Cloudflare, a client can spoof
  `CF-Connecting-IP`; keep the orange cloud on or set Caddy `trusted_proxies`.
- `--max-concurrent N` (default 32, 0 = off): open visitor requests per tunnel.
- Sandbox tunnels ignore these values and use 2/s burst 4 and 8 open requests.

Response headers added by the server:
- `X-Imok-Cost: N`: credits charged for this request (only when N > 0).
- `X-Forwarded-Host`, `X-Forwarded-Proto`, `X-Forwarded-For`: the original
  host, scheme and visitor IP, same as before.

### Token store and shop admin API (`--tokens-file`)

For self-serve B2B/Pro sales, the server can hold sold tokens in one JSON file
(`--tokens-file PATH`, env `IMOK_TOKENS_FILE`). Empty = the old single-token
mode (`--token` / `IMOK_TOKEN`) stays in place for local dev. When a store is
set, the legacy `--token` is still accepted as an operator token.

Each record (JSON array in the file, mode 0600):

```json
{
  "token": "imok_live_<48 hex>",
  "label": "acme-prod",
  "allowed_names": ["acme-bot"],
  "allowed_domains": ["https://acme.com"],
  "max_lifetime": "30m",
  "max_requests": 10,
  "max_bytes": 0,
  "force_one_way": true,
  "force_approve": false,
  "stripe_key": "rk_live_...",
  "stripe_currency": "eur",
  "unit_amount_cents": 50,
  "created_at": "2026-12-29T00:00:00Z"
}
```

- The file is written atomically (temp file + fsync + rename + folder fsync)
  and guarded in memory by a read/write lock. A corrupt file stops the server
  at start (fail shut).
- Register lookup uses constant-time comparison. Token lookup wins over the
  legacy token.
- `allowed_names` non-empty: `--name` must be one of them (a `name.base-domain`
  form is accepted; an empty `--name` auto-claims the only allowed name; with
  several names the client must pick one). Wrong name → `E token not authorized
  for this subdomain`.
- `allowed_domains` non-empty (scheme and path are stripped, `https://Acme.com/`
  → `acme.com`): `--domain` must be listed. A token with only domains needs
  one of them; a restricted token cannot claim an unlisted domain →
  `token not authorized for this domain`.
- Ceilings: `max_lifetime` (Go duration, `"0s"` = none) is the most the tunnel
  may live; `max_requests` and `max_bytes` are upper bounds (0 = none). The
  client may ask for less; the server clamps to the lower of the two.
- Enterprise policy locks: `force_one_way: true` turns `--one-way` on, and
  `force_approve: true` turns ask-first on, whatever the client asks for.
- Stripe fields: `stripe_key` (restricted key, `rk_live_...` or `rk_test_...`;
  masked in `GET /api/tokens` unless `?reveal=1`), `stripe_currency` (default
  `eur`) and `unit_amount_cents` (price of one credit in cents; `50` = 0.50 per
  credit). A record's `stripe_key` takes precedence over the client's
  `--stripe-key`.

Admin REST API on the control host (same admin token as the inspector: Bearer
or Basic):

| Call | What it does |
|---|---|
| `POST /api/tokens` | Create a token from a JSON record (all fields optional; `label` and locks are yours to set). If `token` is empty the server generates `imok_live_<24 random bytes as hex>`. `201` with the full record. Duplicate token → `409`. Bad field → `400`. |
| `GET /api/tokens` | JSON array of all records. Token and `stripe_key` values are masked (`imok_live_…abcd`, `…wxyz`); add `?reveal=1` for full values. |
| `DELETE /api/tokens/{token}` | Revoke: removes the token from disk and memory and disconnects every live tunnel using it (`E token revoked`). `200 {"revoked":true,"disconnected":N}`; unknown token → `404`. |

Without `--tokens-file`, the three calls answer `404 token store not configured
(use --tokens-file)`.

```sh
# create a package for a customer
curl -s -X POST https://hub.example.com/api/tokens \
  -H "Authorization: Bearer $IMOK_ADMIN_TOKEN" \
  -d '{"label":"acme-prod","allowed_names":["acme-bot"],"force_one_way":true,"max_requests":100}'

# list (masked) and revoke
curl -s https://hub.example.com/api/tokens -H "Authorization: Bearer $IMOK_ADMIN_TOKEN"
curl -s -X DELETE https://hub.example.com/api/tokens/imok_live_... -H "Authorization: Bearer $IMOK_ADMIN_TOKEN"
```

A shop backend calls these endpoints server-to-server after payment. The admin
token never goes to the browser.

### Anonymous sandbox creation limit (`--sandbox-per-hour`)

Each client IP may create at most `--sandbox-per-hour` anonymous sandbox
tunnels per clock hour (default 5, `0` = off). Counted at register, keyed by
the WebSocket client IP (`CF-Connecting-IP`, else first `X-Forwarded-For`, else
`RemoteAddr`). Over the
limit the server sends `E sandbox rate limit exceeded: set IMOK_TOKEN for
unlimited tunnels` and closes the socket. The counter is in memory with a
fixed one-hour window.

### Compliance audit log (`--audit-log`)

`--audit-log PATH` (env `IMOK_AUDIT_LOG`) appends one JSON line per tunnel
lifecycle event and per completed or refused visitor request. The file is
opened append-only (mode 0600); old lines are never changed.

| Field | Value |
|---|---|
| `ts` | UTC time, `RFC3339Nano` |
| `event` | `tunnel_open`, `tunnel_close`, `request_allowed`, `request_denied`, `request_metered` |
| `tunnel_host` | primary tunnel host |
| `token_label` | token record label, `"shared"` for the legacy `--token`, `"sandbox"` for anonymous |
| `visitor_ip` | client IP (`CF-Connecting-IP`, else first `X-Forwarded-For`, else `RemoteAddr`) |
| `method`, `path` | HTTP method and path with query (for requests) |
| `status` | HTTP status the visitor got, or `0` for tunnel events |
| `one_way` | true when the tunnel is a one-way diode |
| `decision` | `open`, `approved`, `denied`, `timeout`, `rate_limited`, `budget` |
| `cost` | credits charged (same number as `X-Imok-Cost`) |
| `bytes_in` | request body bytes |
| `bytes_out` | response body bytes (one-way: the 202 JSON length) |

Every allowed request writes `request_allowed`; when `cost > 0` it also writes
`request_metered`. Every refusal (ask deny/timeout, budget, caps, flood limits,
413, tunnel errors) writes `request_denied` with the decision. Request bodies
and headers (`Authorization`, `Cookie`, ...) are never logged.

### Wire protocol (one WebSocket per tunnel)

Frames are binary: `[1 byte type][4 bytes stream id][payload]`. Stream id 0 is
the control channel. `imok http` connects to `<server>/ws`, sends `register`
and waits for `accepted` or `error`. Then the server sends `new` for each
visitor request, `data` chunks both ways, and `close`.

| Type | Dir | Payload (stream 0 unless noted) |
|---|---|---|
| `R` frameRegister | client → server | JSON `{name, domain, token, policy{access, price, budget, maxRequests, maxBytes, oneWay}}` |
| `A` frameAccepted | server → client | JSON `{host, url, hosts, sandbox, expiresIn}` |
| `E` frameError | server → client | text, e.g. `invalid token`, `session limit reached: ...` |
| `N` frameNew | server → client | none; open a stream to the local port |
| `D` frameData | both | raw bytes (chunks up to 32 KB) |
| `C` frameClose | both | none; close a stream |
| `S` frameStatsReq | client → server | none; ask for stats once per second |
| `T` frameStats | server → client | JSON `statsMsg`: counters, recent log, expiresIn, access, price, budget, spent, allowed, maxRequests, maxBytes, oneWay, sandbox |
| `Q` frameAsk | server → client | JSON `askMsg{id, method, path, ip, price}`; a visitor waits for the owner |
| `K` frameDecision | client → server | JSON `decisionMsg{id, allow, always}`; owner's answer (`always` opens the tunnel for the session) |
| `q` frameAskDone | server → client | JSON `askDoneMsg{id, result}`; result is `approved`, `denied`, `timeout` or `allowed-all` |

The server keeps only counters and the last 20 requests per tunnel (last 200
for the inspector). It does not store request or response bodies.

### Embed in Go (`pkg/imok`)

The client tunnel, stream forwarding, policy and ask callbacks live in the
importable package `imok/pkg/imok`. It has no terminal or CLI dependencies
(only `coder/websocket` and the standard library). The CLI itself uses it.

```go
import "imok/pkg/imok"

t, err := imok.Listen(ctx, imok.Config{
	LocalAddr:   "127.0.0.1:3000",
	OneWay:      true,
	MaxRequests: 20,
	OnAsk:       func(req imok.AskEvent) bool { return true },
})
if err != nil { return err }
defer t.Close()
fmt.Println("public URL:", t.URL)
```

`Listen` returns after the server accepts the tunnel, so `t.URL` is live.
Config fields: `LocalAddr`, `ServerURL`, `Token`, `Name`, `Domain`, `Access`,
`OneWay`, `Price`, `Budget`, `MaxRequests`, `MaxBytes`, `OnAsk`,
`OnAskAlways` (also returns `always`, for allow-all), `OnAskDone`, `OnStats`,
`Logger`. Tunnel fields and methods: `URL`, `Host`, `Hosts`, `Sandbox`,
`OneWay`, `Close()`, `Done()`, `Err()`, `Requests()` (recent request
metadata). Errors: `imok.ErrSessionLimit` (time ran out; do not reconnect) and
`imok.ErrRefused` (bad token, name taken or reserved, custom name without a
token; do not retry).

### MCP server for AI agents (`imok mcp`)

`imok mcp` speaks MCP (Model Context Protocol) JSON-RPC 2.0 over stdio, one
message per line. No extra binary or library is needed. Point Claude Code,
Cursor or another agent at the `imok mcp` command; the connection settings come
from `IMOK_SERVER` (default `wss://hub.botarena.fun/ws`) and `IMOK_TOKEN`.

Tools:

| Tool | Arguments | What it does |
|---|---|---|
| `open_tunnel` | `port` (required), `ttl` (default `10m`), `one_way` (default `true`), `name`, `token` | Starts an ephemeral tunnel to `127.0.0.1:<port>`; the tunnel closes by itself when the TTL ends. Returns the public URL. One tunnel at a time. |
| `list_requests` | none | Recent request metadata as JSON: `time`, `method`, `path`, `status`. No headers, bodies or IPs. |
| `close_tunnel` | none | Stops the open tunnel now. |

Only `open_tunnel` needs the `port`. Without a token the tunnel uses the
anonymous sandbox. `initialize`, `ping`, `tools/list`, `tools/call` and
notifications are handled.

What is not built yet: x402 payments. The `402` refusal is plain text and carries
no x402 `PAYMENT-REQUIRED` header; the server does not accept `PAYMENT-SIGNATURE`
and does not call a facilitator. Adding x402 v2 means: send the base64
`PAYMENT-REQUIRED` JSON (scheme `exact`, CAIP-2 network, `amount`, `asset`,
`payTo`, `resource`) with the `402`; on a request with `PAYMENT-SIGNATURE`, call
the facilitator `/verify`, serve, then `/settle` and return `PAYMENT-RESPONSE`.
The tunnel server is the right place for this, because it already sits in front
of every request and already knows the price.

## Local test (no DNS, no TLS)

```
# terminal 1: any local app
python3 -m http.server 9111

# terminal 2
./imok server --listen 127.0.0.1:8088 --public-scheme http --token testtoken --admin-token admin123

# terminal 3: a named tunnel (token)
./imok http 9111 --name demo1 --server ws://127.0.0.1:8088/ws --token testtoken

# terminal 4 (Host header stands in for DNS)
curl -H 'Host: demo1.botarena.fun' http://127.0.0.1:8088/

# inspector: admin token required (Bearer or Basic)
curl -H 'Host: control.botarena.fun' -H 'Authorization: Bearer admin123' http://127.0.0.1:8088/requests.json
curl -u admin:admin123 -H 'Host: control.botarena.fun' http://127.0.0.1:8088/

# anonymous sandbox: no token, random name, 15m / 50 req / 5 MB
IMOK_SERVER=ws://127.0.0.1:8088/ws ./imok http 9111

# one-way diode with the token
./imok http 9111 --name diode1 --one-way --server ws://127.0.0.1:8088/ws --token testtoken

# tests
go test ./...
```

## Install your own copy (self-host)

You get your own tunnel service with your own domain, free subdomains, and wildcard HTTPS. This is a copy of our server, with our names and secrets left out.

**You need:**
- A Linux server with a public IP (1 vCPU, 1 GB RAM is enough for tests).
- One domain where you can edit DNS records. Cloudflare is the easy path (free plan is fine).
- Ports 80 and 443 open on the server.
- Go 1.26+ to build, and Docker (optional, for Caddy).

In the steps below, replace `example.com` with your domain and `203.0.113.10` with your server IP.

### 1. Point DNS at your server

Add three `A` records in your DNS panel:

| Type | Name | Value |
|---|---|---|
| A | `example.com` | `203.0.113.10` |
| A | `hub.example.com` | `203.0.113.10` |
| A | `*` | `203.0.113.10` |

`*` covers every tunnel name. `hub` is the control and inspector host. Orange cloud (proxy) is fine. The wildcard certificate is issued with DNS-01, so no HTTP challenge is needed.

### 2. Make a Cloudflare API token

Cloudflare dashboard → My Profile → API Tokens → Create Token → Edit zone DNS template. Give it:
- `Zone` → `Zone` → `Read`
- `Zone` → `DNS` → `Edit`

Limit it to your one zone. Copy the token value.

### 3. Build the server and client

```sh
# on your machine or on the server (needs Go 1.26+)
git clone https://github.com/isgudtek/imok.git
cd imok
# Linux server build
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o imok-server .
# client build for the machine you work on
GOOS=darwin GOARCH=arm64 go build -o imok .   # or just: go build -o imok .
```

Copy the server binary to the server:

```sh
scp imok-server root@203.0.113.10:/opt/imok/imok-server
```

### 4. Install and start the server service

On the server:

```sh
mkdir -p /opt/imok
# edit the unit: set your domain, your gateway IP (see step 5) and your own token
nano /opt/imok/imok-tunnel.service   # copy from deploy/imok-tunnel.service
cp /opt/imok/imok-tunnel.service /etc/systemd/system/imok-tunnel.service
systemctl daemon-reload
systemctl enable --now imok-tunnel.service
systemctl status imok-tunnel.service --no-pager
```

The unit listens on the Docker bridge gateway (for example `172.18.0.1:8088`), not on the public interface. Caddy reaches it there. Set `Environment=IMOK_TOKEN=...` to the shared token you choose. Clients must use the same token. Leave `--max-lifetime 1h` for free-plan sessions, or set `0` for no limit.

### 5. Start Caddy for wildcard HTTPS

Caddy terminates TLS for `*.example.com` and forwards to the server. The image below already includes the Cloudflare DNS module.

```sh
# pick the gateway IP first (use it in the unit and in Caddyfile instead of 172.18.0.1)
docker network create imok >/dev/null 2>&1 || true
docker network inspect imok --format '{{(index .IPAM.Config 0).Gateway}}'

# edit deploy/Caddyfile: replace example.com and 172.18.0.1 if your gateway differs
docker run -d --name caddy --network imok --restart unless-stopped \
  -p 80:80 -p 443:443 -p 443:443/udp \
  -e CF_API_TOKEN=<your-cloudflare-api-token> \
  -v "$PWD/deploy/Caddyfile:/etc/caddy/Caddyfile:ro" \
  -v caddy_data:/data -v caddy_config:/config \
  slothcroissant/caddy-cloudflaredns

docker logs caddy --tail 20   # wait for "certificate obtained successfully"
```

If you run Caddy directly on the host instead (built with `xcaddy build --with github.com/caddy-dns/cloudflare`), set the unit to `--listen 127.0.0.1:8088` and `reverse_proxy 127.0.0.1:8088` in the Caddyfile.

Do not add a separate site block for single tunnel names next to the wildcard: Caddy then fails TLS for those names.

### 6. Test your copy

On the machine where the client binary is:

```sh
# terminal 1: any local app
python3 -m http.server 3000

# terminal 2: open your tunnel
./imok http 3000 --name hello --server wss://hub.example.com/ws --token <your-shared-token>

# terminal 3
curl https://hello.example.com/
```

The client prints the URL, a QR code, the live request log and the time left. The inspector at `https://hub.example.com/` lists open tunnels and their last requests.

### Upgrade later

Build the new server binary, copy it to `/opt/imok/imok-server.new`, then `mv /opt/imok/imok-server.new /opt/imok/imok-server && systemctl restart imok-tunnel`. Do not copy over a running binary.

### Certificates at scale

The deployment uses one wildcard certificate for `*.botarena.fun`, issued via Cloudflare DNS-01 and renewed by Caddy without action. New tunnel names do not use Let's Encrypt rate limit. Custom domains outside `botarena.fun` are not covered by this certificate; they need their own certificate (for example an on-demand fallback block with `/_ask`).

## Repository layout

| Path | What |
|---|---|
| `main.go` | CLI flags, quick setup, `imok server`, `imok mcp` entry, usage |
| `client.go` | CLI glue: reconnect loop and the SDK callbacks |
| `server.go` | tunnel registry, HTTP proxy, offer policy (ask, credits, caps, diode), sandbox, flood limits, inspector |
| `tokens.go` | token records, atomic JSON store, constant-time lookup, masks |
| `tokens_api.go` | `/api/tokens` create/list/revoke and live-session kick |
| `audit.go` | append-only JSONL compliance log |
| `stripe.go` | Stripe Checkout client (stdlib only): create and verify sessions |
| `passes.go` | server-wide pass store, atomic JSON file, deduction/refund, session redemption |
| `stripe_test.go` | mock Stripe server: 402 HTML/JSON, pay redirect, unlock, replay, pass use, record precedence, reconnect/reload persistence, refunds |
| `limiter.go` | per-IP token bucket, hourly sandbox counter, visitor IP lookup |
| `protocol.go` | frame types and JSON messages (server side) |
| `stream.go` | queued reader for one stream |
| `cli.go` | terminal layout: QR, log, stats, meter, diode line, sandbox banner, ask prompt |
| `approve.go` | owner answers from stdin (y / a / n) |
| `mcp.go` | `imok mcp`: MCP JSON-RPC 2.0 over stdio (3 tools) |
| `pkg/imok/` | embeddable Go SDK (`Listen`, `Config`, `Tunnel`); no terminal deps |
| `server_test.go`, `sdk_mcp_test.go`, `stripe_test.go` | tests: auth, rate limit, concurrency, diode, sandbox, tokens, audit, Stripe paywall, SDK, MCP |
| `deploy/` | systemd unit and Caddyfile templates (placeholders only) |
| `skills/imok-tunnel/SKILL.md` | agent skill: download, configure, recipes |
| `README.md` | this file |
| `AUDIT.md` | current state, workflows, tests, gaps for audit |

## Security notes / roadmap

- The shared token (`--token` / `IMOK_TOKEN`) gives full tunnels. Clients without a token get the anonymous sandbox: random name, 15m, 50 requests, 5 MB, tighter flood limits, and at most `--sandbox-per-hour` creations per IP per hour (default 5). A wrong token is refused.
- Sold packages use the token store (`--tokens-file`): one record per token with label, allowed names/domains, ceilings and policy locks (`force_one_way`, `force_approve`). Admin REST API on the control host creates, lists and revokes them; a revoked token disconnects live tunnels at once. Statuses (active/revoked) are not stored: a revoked token is deleted from the file.
- The compliance audit log (`--audit-log`) is append-only JSONL with no bodies or headers. It is not a hash chain; ship or seal the file to an external store for tamper-evidence.
- The control host (`/`, `/requests.json`, `/_ask`) needs the admin token (`--admin-token` / `IMOK_ADMIN_TOKEN`, fallback `--token`). Empty token leaves it open (local dev only).
- Flood limits: per visitor IP per tunnel (`--rate-limit`, `--rate-burst`, default 5/s burst 10) and open requests per tunnel (`--max-concurrent`, default 32). Refused requests count toward the rate limit.
- Each tunnel session is closed after `--max-lifetime` (free plan: 1 hour; sandbox: 15 minutes). A new tunnel gets a new session.
- Offer flags are enforced on the server, so a visitor cannot skip them. `--approve` uses the client's terminal as the answer channel; the visitor sees only `403` until the owner answers. The approval answer channel is the tunnel owner's client, not a browser page; add SSO and an approval page later.
- Credits (`--price`, `--budget`) without `--stripe-key` are a counter only. With `--stripe-key` the `402` is a real Stripe Checkout paywall: visitor passes (`imok_pass_...`, keyed by tunnel host + pass) and single-use Stripe session ids (global). Passes survive tunnel reconnects on the same host; with `--passes-file` (`IMOK_PASSES_FILE`) they and the redeemed session ids also survive server restarts, in an atomic 0600 JSON file. Without that flag they live in memory only and are lost on restart. Failed two-way requests refund pass credits when the local app is offline, times out or returns `5xx`; one-way diode requests keep the charge. There is no Stripe refund, ledger or webhook check. Stripe calls use a restricted key and never appear in logs or audit lines; the pass file holds pass tokens like the token store, so treat it as a secret.
- Names are first-come while no tunnel with that name is online. The shared token can claim any free name; add per-user tokens tied to vanity domains (a token store and admin API are planned).
- Custom domains are accepted when DNS already points at the VPS and the client registered the host; add TXT verification for stricter ownership.
- Caps are totals per tunnel session (`--max-requests`, `--max-bytes`). Flood limits are in memory per server process and reset on restart.
- One-way diode (`--one-way`): the server drops all local app responses; the visitor gets `202` at once. The client also stops reading responses back, but a modified client cannot make the server forward them.
- HTTP/1.1 per request stream (one local connection per request); add WebSocket upgrade passthrough, keep-alive multiplexing, and raw TCP/UDP listeners.
- Single VPS is a single point of failure; add a health-checked second edge and anycast/GeoDNS later.

## License

imok is licensed under the Apache License, Version 2.0. See [LICENSE](LICENSE). You can use, change and share it, including in closed-source products. Keep the copyright and license notices, and state any changes you make.
