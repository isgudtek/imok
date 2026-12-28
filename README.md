# imok tunnel

Instant public URLs for localhost. One Go binary. No account. Any subdomain gets HTTPS on first request.

```
  imok http 3000
  → https://myapp.botarena.fun -> http://127.0.0.1:3000
```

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

```
imok http 3000                          # random name, e.g. https://k7f2xq9a.botarena.fun
imok http 3000 --name myapp             # https://myapp.botarena.fun
imok http 3000 --domain app.example.com # custom domain (CNAME to the tunnel server first)
```

Flags: `--server` (default `wss://hub.botarena.fun/ws`, or `IMOK_SERVER`), `--name`, `--domain`, `--token` (or `IMOK_TOKEN`), `--local-host` (default `127.0.0.1`).

The deploy needs the shared token: `imok http 3000 --token <token>` or `export IMOK_TOKEN=<token>`.

In a terminal, the client uses two columns. The right column holds a small QR code (half-height blocks) and the stats summary: request count, active requests, status classes (2xx/3xx/4xx/5xx), bytes down/up. The left column shows the tunnel URL, the local URL, the time left on the free plan, and the request log, which flows upward with the newest request at the bottom. On small terminals (below about 83 columns or too few rows) it falls back to one column. The client asks the server for stats once per second over the same WebSocket (`frameStatsReq` / `frameStats`). The server keeps only small counters and the last 20 requests per tunnel. When output is not a terminal, the QR is skipped and stats print as one plain line when they change.

The client reconnects by itself with backoff. Ctrl+C stops cleanly.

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

## Deploy on the VPS (Caddy in front)

1. Build for Linux: `GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o imok-server .`
2. Copy the binary to `/root/imok-tunnel/imok-server`.
3. Run it as `imok-tunnel.service` on `172.18.0.1:8088` (Docker bridge gateway, reachable by Caddy, not public).
4. Caddyfile:

```
*.botarena.fun {
	tls {
		dns cloudflare {env.CF_API_TOKEN}
	}
	@legacy host demo.botarena.fun teddy.botarena.fun bratsche.botarena.fun
	handle @legacy {
		reverse_proxy sish:8080 {
			header_up Host {host}
			header_up X-Real-IP {remote_host}
			header_up X-Forwarded-For {remote_host}
		}
	}
	handle {
		reverse_proxy 172.18.0.1:8088
	}
}
```

Keep the `@legacy` block only while the old sish tunnels are still in use. Do not keep a separate `demo.botarena.fun, teddy...` site block next to the wildcard: Caddy then fails TLS for those names.

5. DNS: one record `*` type `A` to the VPS IP. It may be Proxied (orange cloud); the wildcard certificate also covers the origin hop. Explicit records for `demo`, `teddy`, `bratsche` stay in front and keep using sish.
6. Cloudflare API token in `/root/frp-tunnel/.env` as `CF_API_TOKEN`: permissions `Zone:Zone:Read` and `Zone:DNS:Edit` for `botarena.fun`. Use the `slothcroissant/caddy-cloudflaredns` image. After changing `.env`, run `docker compose up -d --force-recreate caddy`.
7. Test:
   - `./imok http 3000 --name hello --server wss://hub.botarena.fun/ws --token <token>`
   - `curl https://hello.botarena.fun/`
   - `https://hub.botarena.fun/` shows the inspector.

### Certificates at scale

The deployment uses one wildcard certificate for `*.botarena.fun`, issued via Cloudflare DNS-01 and renewed by Caddy without action. New tunnel names do not use Let's Encrypt rate limit. Custom domains outside `botarena.fun` are not covered by this certificate; they need their own certificate (for example an on-demand fallback block with `/_ask`).

## Security notes / roadmap

- A shared token now protects the WebSocket: clients must send `--token` (or `IMOK_TOKEN`). It is one token for all users; replace it with per-user tokens later.
- Each tunnel session is closed after `--max-lifetime` (free plan: 1 hour). A new tunnel gets a new session.
- The inspector (`hub.botarena.fun`) and `/requests.json` are still public. Add a login before real use.
- Names are first-come while no tunnel with that name is online. Add scoped API tokens (hashed at rest) and TXT ownership checks for reserved names and custom domains.
- Custom domains are accepted when DNS already points at the VPS and the client registered the host; add TXT verification for stricter ownership.
- No rate/bandwidth limits yet. Add per-token limits and connection caps.
- HTTP/1.1 per request stream (one local connection per request); add WebSocket upgrade passthrough, keep-alive multiplexing, and raw TCP/UDP listeners.
- Single VPS is a single point of failure; add a health-checked second edge and anycast/GeoDNS later.
