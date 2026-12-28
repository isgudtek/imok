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
- `--public-scheme` scheme printed in URLs (default `https`)

## Run the client

No arguments in a terminal starts a quick setup. Type the port, then enter or
change the offer flags; Enter keeps the value in brackets:

```
imok quick setup — Enter keeps the value in brackets
  server wss://hub.botarena.fun/ws, token from IMOK_TOKEN, Ctrl+D cancels
  local port [3000]: 9112
  name (blank = random): myapp
  access: open or ask [open]: ask
  price per request in credits (0 = free) [0]: 5
  budget in credits (0 = no limit) [0]: 100
  max requests (0 = no limit) [0]:
  max bytes, e.g. 10MB (0 = no limit) [0]:
```

If `IMOK_TOKEN` is not set, the setup asks for the token first
(`token (blank = none):`); the value goes to `--token`. With the env set, that
line is skipped.

`./imok` with no arguments and `./imok http` with no port both start this setup when
stdin is a terminal. Ctrl+D cancels. With stdin as a pipe, both keep the old
behaviour (usage or error), so scripts are not affected.

```
imok http 3000                          # random name, e.g. https://k7f2xq9a.botarena.fun
imok http 3000 --name myapp             # https://myapp.botarena.fun
imok http 3000 --domain app.example.com # custom domain (CNAME to the tunnel server first)
```

Flags: `--server` (default `wss://hub.botarena.fun/ws`, or `IMOK_SERVER`), `--name`, `--domain`, `--token` (or `IMOK_TOKEN`), `--local-host` (default `127.0.0.1`).

### Permissioned and metered tunnels (the offer)

The client can offer a tunnel that is not open to all. The server enforces the offer for every visitor request:

```sh
imok http 3000 --approve                          # ask-first access
imok http 3000 --price 5 --budget 100              # priced requests, 100-credit budget
imok http 3000 --max-requests 50 --max-bytes 100MB # caps for the session
imok http 3000 --approve --price 2 --budget 10     # all of it together
```

- `--approve` (same as `--access ask`): every new visitor request stops and shows up in the owner's terminal as `ASK GET /book from <ip> — y+Enter allow · a always · n deny`. Type `y` and Enter to allow this one request, `a` and Enter to allow all requests for the rest of the session, or `n` and Enter to deny. No answer in 60 s means deny. The visitor gets `403` with the reason. When the owner allows all, the access mode changes to `open`.
- `--price N` and `--budget N`: each allowed request costs `N` credits (the meter counts them, the server adds an `X-Imok-Cost` response header). When the next request would pass the budget, the visitor gets `402` with the credits left and the price. Credits are a plain counter in this version, no payment provider.
- `--max-requests N`: after `N` allowed requests the visitor gets `429`.
- `--max-bytes SIZE` (for example `30KB`, `100MB`): after that many response bytes the visitor gets `429`.
- Default (no flags) is `open` and unmetered, same as before.

The terminal shows the offer in the right column: `mode ask-first` or `mode open`, `meter 4/5 cr @2`, and the caps `req 2/4 · 42 B/1.0 MB`. The left log keeps refused requests too, with their status codes (`403`, `402`, `429`).

The deploy needs the shared token: `imok http 3000 --token <token>` or `export IMOK_TOKEN=<token>`.

In a terminal, the client uses two columns. The right column holds a small QR code (half-height blocks) and the stats summary: request count, active requests, status classes (2xx/3xx/4xx/5xx), bytes down/up. The left column shows the tunnel URL, the local URL, the time left on the free plan, and the request log, which flows upward with the newest request at the bottom. On small terminals (below about 83 columns or too few rows) it falls back to one column. The client asks the server for stats once per second over the same WebSocket (`frameStatsReq` / `frameStats`). The server keeps only small counters and the last 20 requests per tunnel. When output is not a terminal, the QR is skipped and stats print as one plain line when they change.

The client reconnects by itself with backoff. Ctrl+C stops cleanly.

### What a visitor sees

| Situation | Status | Body |
|---|---|---|
| Request allowed (open, or owner allowed) | app's status | app's response |
| Tunnel name is not online | `404` | small HTML page: "No tunnel is online at <host>" |
| Ask-first, owner denied | `403` | `access denied by the owner` |
| Ask-first, no owner answer in 60 s | `403` | `access request timed out: the owner did not answer` |
| Ask-first, tunnel closed while waiting | `502` | `tunnel closed` |
| Priced tunnel, budget would be passed | `402` | `payment required: N credits left, this request costs M credits` |
| Request cap reached | `429` | `request limit reached: this tunnel sells N requests` |
| Byte cap reached | `429` | `traffic limit reached: X of Y used` |
| Request body bigger than 32 MB | `413` | `request body too large` |
| Tunnel write failed or local app unreachable | `502` | `tunnel offline` / `tunnel error: ...` |

With ask-first, the budget and cap checks run before the owner is asked, so the
owner is not bothered by a request that cannot be paid or served today.

Response headers added by the server:
- `X-Imok-Cost: N`: credits charged for this request (only when N > 0).
- `X-Forwarded-Host`, `X-Forwarded-Proto`, `X-Forwarded-For`: the original
  host, scheme and visitor IP, same as before.

### Wire protocol (one WebSocket per tunnel)

Frames are binary: `[1 byte type][4 bytes stream id][payload]`. Stream id 0 is
the control channel. `imok http` connects to `<server>/ws`, sends `register`
and waits for `accepted` or `error`. Then the server sends `new` for each
visitor request, `data` chunks both ways, and `close`.

| Type | Dir | Payload (stream 0 unless noted) |
|---|---|---|
| `R` frameRegister | client → server | JSON `{name, domain, token, policy{access, price, budget, maxRequests, maxBytes}}` |
| `A` frameAccepted | server → client | JSON `{host, url, hosts}` |
| `E` frameError | server → client | text, e.g. `invalid token`, `session limit reached: ...` |
| `N` frameNew | server → client | none; open a stream to the local port |
| `D` frameData | both | raw bytes (chunks up to 32 KB) |
| `C` frameClose | both | none; close a stream |
| `S` frameStatsReq | client → server | none; ask for stats once per second |
| `T` frameStats | server → client | JSON `statsMsg`: counters, recent log, expiresIn, access, price, budget, spent, allowed, maxRequests, maxBytes |
| `Q` frameAsk | server → client | JSON `askMsg{id, method, path, ip, price}`; a visitor waits for the owner |
| `K` frameDecision | client → server | JSON `decisionMsg{id, allow, always}`; owner's answer (`always` opens the tunnel for the session) |
| `q` frameAskDone | server → client | JSON `askDoneMsg{id, result}`; result is `approved`, `denied`, `timeout` or `allowed-all` |

The server keeps only counters and the last 20 requests per tunnel (last 200
for the inspector). It does not store request or response bodies.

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
./imok server --listen 127.0.0.1:8088 --public-scheme http

# terminal 3
./imok http 9111 --name demo1 --server ws://127.0.0.1:8088/ws

# terminal 4 (Host header stands in for DNS)
curl -H 'Host: demo1.botarena.fun' http://127.0.0.1:8088/

# inspector
curl -H 'Host: hub.botarena.fun' http://127.0.0.1:8088/requests.json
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
| `main.go` | flags, client loop, server main, interactive quick setup |
| `server.go` | tunnel registry, HTTP proxy, offer policy (ask, credits, caps), inspector |
| `protocol.go` | frame types and JSON messages |
| `stream.go` | queued reader for one stream |
| `cli.go` | terminal layout: QR, log, stats, meter, ask prompt |
| `approve.go` | owner answers from stdin, ask queue |
| `deploy/` | systemd unit and Caddyfile templates (placeholders only) |
| `skills/imok-tunnel/SKILL.md` | agent skill: download, configure, recipes |
| `README.md` | this file |

## Security notes / roadmap

- A shared token now protects the WebSocket: clients must send `--token` (or `IMOK_TOKEN`). It is one token for all users; replace it with per-user tokens later.
- Each tunnel session is closed after `--max-lifetime` (free plan: 1 hour). A new tunnel gets a new session.
- Offer flags are enforced on the server, so a visitor cannot skip them. `--approve` uses the client's terminal as the answer channel; the visitor sees only `403` until the owner answers. The approval answer channel is the tunnel owner's client, not a browser page; add SSO and an approval page later.
- Credits (`--price`, `--budget`) are a counter only. No payment provider, no persistent balance yet.
- The inspector (`hub.botarena.fun`) and `/requests.json` are still public. Add a login before real use.
- Names are first-come while no tunnel with that name is online. Add scoped API tokens (hashed at rest) and TXT ownership checks for reserved names and custom domains.
- Custom domains are accepted when DNS already points at the VPS and the client registered the host; add TXT verification for stricter ownership.
- Caps are totals per tunnel session (`--max-requests`, `--max-bytes`). Add per-second rate limits, per-IP limits and connection caps.
- HTTP/1.1 per request stream (one local connection per request); add WebSocket upgrade passthrough, keep-alive multiplexing, and raw TCP/UDP listeners.
- Single VPS is a single point of failure; add a health-checked second edge and anycast/GeoDNS later.
