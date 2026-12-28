# imok tunnel — audit report

Date: 2026-12-28
Repo: https://github.com/isgudtek/imok (public, branch `main`)
Commit: `da2d499`
Release: `v0.1.0` (`imok-linux-amd64`, `imok-darwin-arm64`)
Live service: `*.botarena.fun` (operator VPS; details not in this repo)

This file describes the software as it is now. No secrets, IP addresses or
tokens are in this file. Keep it that way if you edit it.

## 1. What it is

imok is a self-hosted HTTP tunnel in one Go binary. The client (`imok http`)
opens one outbound WebSocket to the server and forwards visitor HTTP requests
to a local port. The server gives each tunnel a name, a free subdomain and
HTTPS through a wildcard certificate.

On top of a plain tunnel, the owner can put an **offer** on the tunnel:

- **Ask-first access** (`--approve`): the owner must allow a visitor request
  in the owner's terminal before the local app sees it.
- **Credits** (`--price`, `--budget`): every allowed request costs N credits;
  over budget the visitor gets `402`. Credits are a counter, not money.
- **Caps** (`--max-requests`, `--max-bytes`): hard limits for one tunnel
  session; over a cap the visitor gets `429`.

The server enforces the offer, so a visitor cannot skip it. The server also
serves an inspector page on its control host: live list of tunnels and the
last 200 requests.

## 2. Features

### Client (`imok`, `imok http`)

- Tunnel one local HTTP port: `imok http 3000 --name myapp` →
  `https://myapp.botarena.fun`. Random name when `--name` is missing.
- Interactive quick setup: `./imok` or `./imok http` with no port in a
  terminal asks for token (when `IMOK_TOKEN` is unset), port, name, access,
  price, budget, request cap, byte cap. Enter keeps the default. Ctrl+D
  cancels. Pipes keep the old usage/error behaviour.
- Offer flags: `--approve` (= `--access ask`), `--access open|ask`,
  `--price N`, `--budget N`, `--max-requests N`, `--max-bytes SIZE`.
- Live terminal dashboard: URL, QR code, last requests, status counters
  (2xx/3xx/4xx/5xx, bytes down/up), `mode open` or `mode ask-first`,
  `meter spent/budget cr @price`, `caps`, and the free-plan countdown.
- Ask prompt in the owner's terminal: `ASK GET /book from <ip> — y+Enter
  allow · a always · n deny`. 60 s timeout = deny. `a` switches the tunnel to
  `open` for the rest of the session.
- Auto reconnect with backoff 1 s → 15 s, except on session expiry
  (`session limit` error → stop).
- Custom host claim with `--domain custom.host` (server checks `/_ask`).
- `imok version`, `imok server`, `imok http --help`.

### Server (`imok server`)

- WebSocket endpoint `/ws` on the control host. One binary, two roles.
- Registry of tunnels by host; unknown host → `404` HTML page with
  instructions.
- HTTP proxy: request body limit 32 MB (`413`), response streamed in chunks
  up to 32 KB, headers copied, `X-Forwarded-Host`, `X-Forwarded-Proto`,
  `X-Forwarded-For` added. `X-Imok-Cost: N` added when N > 0.
- Offer policy per tunnel, validated and clamped on the server (negative →
  0). Refusals: `403` (ask denied/timeout), `402` (budget), `429` (request
  or byte cap). Budget and cap checks run **before** asking the owner.
- Session lifetime with `--max-lifetime DURATION` (public service: `1h`);
  expired tunnel gets `error` frame `session limit ...`, client stops.
- Shared token `--token` (or `IMOK_TOKEN`). Missing or wrong → `error` frame
  `invalid token`.
- Inspector: HTML page on the control host `/`, JSON `/requests.json`
  (tunnels + last 200 requests), `/_ask?domain=...` used for custom domain
  claims. Refresh every 2 s by the page.
- HTTP/1.1 and HTTP/2 to the server (via Caddy); WebSocket ping every 25 s
  to keep the client link alive (Caddy idle timeout).
- In-memory state only. Last 20 requests per tunnel in stats, last 200
  globally in the inspector. No bodies stored.

## 3. Stack

| Part | What |
|---|---|
| Language | Go 1.26, module `imok` |
| WebSocket | `github.com/coder/websocket` v1.8.17 |
| Terminal | `golang.org/x/term` v0.13.0 (TTY check, raw input not used) |
| QR code | `rsc.io/qr` v0.2.0 |
| Indirect | `golang.org/x/sys` v0.29.0 |
| Reverse proxy | Caddy with the Cloudflare DNS module (`deploy/Caddyfile`) |
| TLS | Wildcard certificate for `*.botarena.fun` issued via Cloudflare DNS-01 |
| Process manager | systemd unit (`deploy/imok-tunnel.service`) on the VPS |
| Network on VPS | Docker bridge; server listens only on `172.18.0.1:8088` |
| Inspector page | one inline HTML+JS string in `server.go`, no framework |
| Storage | none (RAM only) |

No database, no message queue, no third-party runtime service. Build needs
only Go. Cross-compile: `GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build
-trimpath -ldflags="-s -w" -o imok-server .`

## 4. Architecture

```
visitor (HTTPS)
   │  https://myapp.botarena.fun
   ▼
Caddy (VPS)  ── wildcard TLS, reverse_proxy ──►  imok server 172.18.0.1:8088
                                                     │  one WebSocket per tunnel (/ws)
                                                     ▼
                                             imok http (owner machine)
                                                     │  HTTP to 127.0.0.1:<port>
                                                     ▼
                                             owner's local app
```

Control host (e.g. `hub.botarena.fun`, and any direct IP hit) never proxies
to tunnels. It serves only `/ws`, `/_ask`, `/requests.json` and the
inspector.

## 5. Workflows

### 5.1 Start a tunnel (owner)

1. Owner runs `imok` (terminal wizard) or `imok http <port> [flags]`.
2. Client dials `<server>/ws`, sends `register` with name/domain/token and
   `policy` (access, price, budget, maxRequests, maxBytes).
3. Server checks the token, claims the host (or makes a random one), applies
   `max-lifetime`, answers `accepted {host, url, hosts}` or `error`.
4. Client shows the dashboard and polls stats once per second (`S` → `T`).
5. Ctrl+C closes the tunnel. After `max-lifetime`, the server sends
   `session limit` and the client stops.

### 5.2 Visitor request, open tunnel

1. Visitor hits `https://<host><path>`.
2. Server finds the tunnel by host; none → `404` offline page.
3. Server checks policy: caps → `429`, budget → `402` (none in open mode
   unless priced).
4. Server opens stream id N, sends `N` frame to client, forwards request
   head and body chunks as `D` frames.
5. Client opens a TCP connection to `localHost:port`, writes the request with
   `X-Forwarded-*`, reads the response, sends `D` chunks back, then `C` to
   close the stream.
6. Server writes status and headers to the visitor. If price > 0 and the
   request was allowed, adds `X-Imok-Cost` and counts `spent += price`,
   `allowed++`. Response bytes add to the byte counter.

### 5.3 Ask-first request

1. Same as 5.2, but budget and cap checks run first, so a blocked request
   is refused at once and the owner is not asked.
2. Server sends `Q` (ask) `{id, method, path, ip, price}`. The visitor's
   connection waits.
3. Client shows the ASK line in the terminal. Owner types `y`+Enter (allow
   once), `a`+Enter (allow all; tunnel becomes open) or `n`+Enter (deny); no
   answer in 60 s = deny.
4. Client sends `K` (decision) `{id, allow, always}`. Server resolves the
   wait, sends `q` (ask done) `{id, result}` for the UI.
5. Deny → visitor `403 access denied by the owner`. Timeout → `403 access
   request timed out: the owner did not answer`. Allow → continue as 5.2;
   the owner's answer is not remembered for later requests unless `always`.

### 5.4 Budget and caps

- `spent + price > budget` → `402` (`payment required: N credits left, this
  request costs M credits`), `spent` unchanged.
- `allowed >= maxRequests` → `429` (`request limit reached: this tunnel sells
  N requests`).
- `bytesDown >= maxBytes` → `429` (`traffic limit reached: X of Y used`).
- With ask-first, both checks run before and again after the ask (state can
  change while the owner decides).
- Session state resets on reconnect: new tunnel, new meter and budget.

### 5.5 Self-host workflow (from README)

1. VPS with a domain and a wildcard DNS record for the server IP (proxied
   off) plus Caddy with Cloudflare DNS module.
2. Build the Linux binary; copy it to `/opt/imok/imok-server`.
3. Edit `deploy/imok-tunnel.service` (token, base domain, control host,
   listen address) and `deploy/Caddyfile` (`*.example.com` → proxy).
4. `systemctl enable --now imok-tunnel`, reload Caddy.
5. Clients run `imok http 3000 --server wss://hub.example.com/ws --token
   <token> --name demo`.
6. Optional: CNAME `*.example.com` → server; custom host works because the
   server answers the `/_ask` domain check for any host it already has a
   tunnel for.

### 5.6 Local dev workflow (no VPS)

```sh
./imok server --listen 127.0.0.1:8188 --public-scheme http --token testtoken
./imok http 9112 --name rent1 --approve --price 2 --budget 5 \
  --server ws://127.0.0.1:8188/ws --token testtoken
curl -H 'Host: rent1.botarena.fun' http://127.0.0.1:8188/
```

## 6. Configuration

Client env: `IMOK_TOKEN` (shared token), `IMOK_SERVER` (default
`wss://hub.botarena.fun/ws`).
Client flags: `--server`, `--name`, `--domain`, `--token`, `--local-host`
(default `127.0.0.1`), `--access open|ask`, `--approve`, `--price`,
`--budget`, `--max-requests`, `--max-bytes` (for example `500KB`, `10MB`,
`1GB`).

Server flags: `--listen` (default `127.0.0.1:8088`), `--base-domain` (default
`botarena.fun`), `--control-host` (default `control.<base-domain>`),
`--token` (default env `IMOK_TOKEN`), `--public-scheme` (default `https`),
`--max-lifetime` (default 0 = none; public service 1h).

## 7. Wire protocol (summary)

Binary frames `[1 byte type][4 bytes stream id][payload]`, stream 0 =
control.

| Type | Dir | Meaning |
|---|---|---|
| `R` | c→s | register: name, domain, token, policy |
| `A` | s→c | accepted: host, url, hosts |
| `E` | s→c | error text (`invalid token`, `session limit ...`) |
| `N` | s→c | new request stream |
| `D` | both | data chunk |
| `C` | both | close stream |
| `S` / `T` | c→s / s→c | stats request / stats JSON |
| `Q` / `q` | s→c | ask owner / ask done (result) |
| `K` | c→s | owner decision |

WebSocket read limit 1 MB on both sides. Full field lists are in
`protocol.go` and README.

## 8. Repository layout

| Path | Lines | Role |
|---|---|---|
| `main.go` | 690 | CLI entry, flags, server main, client loop, reconnect, quick setup |
| `server.go` | 957 | server, proxy, policy (`admit`, `checkLocked`, `askOwner`, `resolveAsk`), stats, inspector |
| `cli.go` | 575 | terminal layout: QR, log, stats, offer lines, ask prompt |
| `approve.go` | 137 | ask queue, stdin line reader, decisions |
| `protocol.go` | 117 | frame types, JSON messages, limits |
| `stream.go` | 55 | queued reader per stream |
| `skills/imok-tunnel/SKILL.md` | 111 | agent skill: download, configure, recipes, limits |
| `README.md` | 348 | user and operator docs |
| `deploy/` | 27 | sanitized systemd + Caddy templates |
| `AUDIT.md` | this file | state for audit |

## 9. What was tested (with results)

- `gofmt`, `go vet ./...`, `go build` — clean.
- Local server (`127.0.0.1:8188`): open tunnel `200`; ask `y` → `200` with
  `X-Imok-Cost: 2`; `n` → `403`; `a` → tunnel becomes `open`, next request
  `200`; budget over → `402`; `--max-requests 2` → third request `429`;
  `--max-bytes 30` → `429` with byte message.
- Ask-first + budget: after budget is used, the next request gets `402`
  immediately, with no ask prompt in the terminal.
- Quick setup in tmux: `./imok` with no args asks questions and starts;
  without `IMOK_TOKEN` it asks for the token first and works (`wiz3` → `200`);
  `imok http` with no port behaves the same; Ctrl+D would cancel (not
  exercised). `imok http` with a piped stdin gives the old errors.
- Live service: open and metered/ask tunnels through `*.botarena.fun` worked
  earlier; a 5-request run gave `200 / 403 / 200 (a) / 200 / 402`.
- Release: both assets download (`200`), `imok version` → `imok 0.1.0`.

Not tested or not present: 60 s ask timeout path (code read only), per-second
rate limits, reconnecting through a server restart with an active ask
prompt, large bodies near 32 MB, high concurrency, Windows build, browser
visual check of the inspector beyond the earlier local run, payment of any
kind.

## 10. Security posture and gaps (for the audit)

What exists by design:

- The tunnel server is the only public entry; the local app makes no inbound
  port. One outbound WebSocket per tunnel.
- Offer policy is enforced server-side; the client only reports and answers.
- Approval answers come only from the owner's stdin on the owner's machine;
  the visitor never sees the ask prompt.
- The inspector page renders with `textContent`, not HTML injection.
- Public VPS listens only on the Docker bridge (`172.18.0.1:8088`), not on
  the public interface; Caddy terminates TLS.
- Shared token is compared by the server; empty token is refused.
- Deploy templates and repo contain no real domain, IP, token or path.
- Request bodies over 32 MB are refused; WS frames limited to 1 MB.

Gaps and risks:

- **One shared token** for all clients on the public service. No per-user or
  per-agent tokens, no revocation list. Token sits in the service env file
  and in `/tmp/imok_token.txt` on the operator machine.
- **Inspector and `/requests.json` on the control host have no login.**
  Anyone who reaches `control.botarena.fun` sees live tunnel names and recent
  request headers/paths/IPs. `/_ask` lets anyone test whether a host is
  alive. The earlier plan to add a login is not built.
- **Approval channel is the terminal only.** No browser page, no mobile
  approval, no SSO. If the owner is away, ask-first requests time out.
- **Credits are not money.** No payment provider, no persistent balance, no
  x402. The `402` refusal carries no `PAYMENT-REQUIRED` header; the server
  does not accept `PAYMENT-SIGNATURE` or call a facilitator. Adding x402 v2
  is the next step if the tunnel should really sell requests.
- **State is per WebSocket session.** A reconnect or a client-side kill
  resets meter, budget and caps. A determined visitor can wait out a
  reconnect, or a network blip resets a paid budget.
- **No per-IP, per-second or connection caps.** One visitor can open many
  parallel requests. The `1h` lifetime is the only global time bound.
- **No WebSocket upgrade passthrough, no TCP/UDP, no HTTP/2 to the local
  app.** Only plain HTTP request/response over one stream per request.
- **Body/status details:** `413` uses plain text; slow-loris protection
  depends on Caddy timeouts; there is no per-request server timeout on ask
  beyond 60 s.
- **Cloudflare API token** for wildcard DNS lives in `/root/frp-tunnel/.env`
  on the VPS (outside this repo) and was shared in chat earlier — rotate it.
- **VPS access** uses root password login on a non-standard port; the
  password was shared in chat earlier — rotate it and move to keys.
- **Logs** are in memory only; a server restart loses the request history.
  No audit log on disk.
- **Single process, single VPS** — no high availability. A server restart
  drops all tunnels; clients reconnect with backoff and get new random hosts
  unless `--name` is fixed.
- **Public service names:** shared namespace on one wildcard zone; anyone
  with the token can claim a name that is free at that moment.
- **No formal threat model or code review yet.** Go code is about 2.5k
  lines; `go vet` is clean but there is no security test suite, no fuzzing,
  no rate-limit tests.

## 11. Roadmap options (not built)

1. x402 v2 on the `402` path: `PAYMENT-REQUIRED` header + facilitator
   verify/settle + `PAYMENT-RESPONSE`.
2. Browser approval page (owner login) instead of or beside the terminal.
3. Per-agent tokens with separate budgets and revocation.
4. Persistent meter keyed by tunnel name or token, not by session.
5. Per-IP limits, per-second rate limits, connection caps.
6. WebSocket upgrade passthrough and raw TCP/UDP tunnels if the offer needs
   it.
7. `/.well-known/imok` metadata for agents (price, access mode, contact).
8. Custom domains with on-demand TLS in Caddy.
9. Inspector login and on-disk audit log.
10. Rotate VPS password, Cloudflare token, and move SSH to keys.
