---
name: imok-tunnel
description: Expose a local HTTP app or API on a public HTTPS URL with the imok tunnel. Use when the user wants to share localhost, give an AI agent or partner a gated or metered link, receive webhooks locally, or demo from a laptop. Covers download, setup, the offer flags (ask-first, credits, caps) and creative recipes.
---

# imok tunnel

imok is one Go binary that runs both roles: `imok server` on a VPS with a wildcard
certificate, and `imok http <port>` on the machine with your app. The client
opens one outbound WebSocket, so no router change or port forward is needed.
Every tunnel URL gets HTTPS on first request. No account.

## 1. Get the binary

Prebuilt binaries are on the GitHub releases page:
https://github.com/isgudtek/imok/releases/latest

| Asset | For |
|---|---|
| `imok-linux-amd64` | Linux servers (same binary runs `imok server`) |
| `imok-darwin-arm64` | macOS on Apple silicon |

```sh
# example: macOS
curl -L -o imok https://github.com/isgudtek/imok/releases/latest/download/imok-darwin-arm64
chmod +x imok && ./imok version

# example: Linux
curl -L -o imok https://github.com/isgudtek/imok/releases/latest/download/imok-linux-amd64
chmod +x imok && ./imok version
```

No release for your CPU? Build from source (Go 1.26+):

```sh
git clone https://github.com/isgudtek/imok.git && cd imok
go build -o imok .
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o imok-server .
```

## 2. Configure

Connection:
- Server: `--server wss://hub.botarena.fun/ws` (default) or env `IMOK_SERVER`.
- Token: `--token <token>` or env `IMOK_TOKEN`. The public server needs the
  shared token. Ask the operator, or run your own server: see
  `deploy/imok-tunnel.service` and `deploy/Caddyfile` and the README section
  "Install your own copy".
- Name: `--name myapp` gives `https://myapp.botarena.fun`. Without it you get
  a random name. `--domain app.example.com` claims a custom host.
- Local app: `--local-host` (default `127.0.0.1`) and the port argument.

Offer flags (enforced by the server for every visitor):

| Flag | Meaning | Refusal |
|---|---|---|
| `--approve` (or `--access ask`) | Owner must allow each new request in the terminal: `y` + Enter allow once, `a` + Enter allow all for the session, `n` + Enter deny. No answer in 60 s = deny. | `403` |
| `--one-way` | One-way data diode: the visitor gets `202 Accepted` with `{"status":"accepted","stream_id":N}` at once; whatever the local app answers is discarded and never leaves the host. | — |
| `--price N` | Each allowed request costs N credits. Response carries `X-Imok-Cost: N`. | — |
| `--budget N` | Most credits visitors may spend. | `402` |
| `--max-requests N` | Most allowed requests for this tunnel. | `429` |
| `--max-bytes SIZE` | Most response bytes (for example `10MB`). | `429` |
| `--stripe-key KEY` | Stripe restricted key (`rk_live_...` / `rk_test_...`). Turns the `402` into a real paywall: visitors pay at `/_imok/pay`, unlock a pass at `/_imok/unlock`, then send `Authorization: Bearer imok_pass_...` or the `imok_pass` cookie. | `402` |
| `--currency CODE` / `--unit-cents N` | Stripe currency (default `eur`) and price of one credit in cents (default `100`). | — |

With no flags the tunnel is open and unmetered. Interactive setup: run `./imok`
with no arguments in a terminal (or `./imok http` with no port) and answer the
questions. If `IMOK_TOKEN` is not set, setup asks for the token first; leave it
blank for the anonymous sandbox.

No token = anonymous sandbox on a token-protected server: random subdomain
only (a `--name` or `--domain` is refused), 15 minutes, 50 requests, 5 MB,
tighter rate limits. Credits are ignored. The terminal shows `sandbox mode
(15m / 50 req)`.

Other ways to use imok:
- **Go SDK** (`imok/pkg/imok`): `imok.Listen(ctx, imok.Config{LocalAddr:
  "127.0.0.1:3000", OneWay: true, OnAsk: func(imok.AskEvent) bool { return true }})`
  returns a `Tunnel` with `URL` and `Close()`. No terminal dependencies.
- **MCP** for agents (`imok mcp`): JSON-RPC 2.0 over stdio with tools
  `open_tunnel` (port, ttl default `10m`, one-way by default), `list_requests`
  (time, method, path, status only) and `close_tunnel`. Uses `IMOK_SERVER` and
  `IMOK_TOKEN`.

## 3. Run and check

```sh
# terminal 1: any local app
python3 -m http.server 3000

# terminal 2
IMOK_TOKEN=<token> ./imok http 3000 --name myapp

# terminal 3
curl -i https://myapp.botarena.fun/
```

The client shows the URL, a QR code, the request log, the free-plan clock
(1 hour on the public server, 15 minutes in the sandbox, then the tunnel closes
and the client stops), `mode open` or `mode ask-first`, `diode one-way` when
set, the meter (`meter 4/15 cr @5`) and the caps. Refused requests (`403`,
`402`, `429`, including flood `429`s) stay in the log.

## 4. Get creative

- **Gated admin panel**: `./imok http 8080 --approve`. The visitor sees only
  `403` until the owner taps `a` once in the terminal.
- **Metered API for AI agents**: `./imok http 9000 --price 5 --budget 100`.
  One allowed call costs 5 credits; when the budget is gone the agent gets
  `402` with the reason. A paid tool demo in one command.
- **Demo link with a hard stop**: rely on the 1-hour session, or add
  `--max-requests 20 --max-bytes 50MB`. Links die; nobody has to remember to
  shut them down.
- **Webhook receiver**: point Stripe, GitHub or a form at
  `https://<name>.botarena.fun/hook` and read posts in your local app and log.
- **Phone testing**: scan the QR code in the client with a phone on any network.
- **Partner / vendor link**: `./imok http 8080 --approve --price 2 --budget 20`.
  You see who asked, from which IP, and what you allowed.
- **Own brand**: `--domain app.example.com` with a CNAME to the server, or
  self-host the whole thing with `deploy/` and your own domain.

## Limits

- HTTP only over one connection per request; WebSocket upgrade passthrough,
  raw TCP/UDP and HTTP/2 to the local app are not supported yet.
- Credits are a counter without `--stripe-key`; with a key the `402` is a
  Stripe Checkout paywall. Passes and meters live in the tunnel session: a
  reconnect or server restart resets them. No x402 yet.
- The approval answer is the owner's terminal only. No browser approval page.
- The public service uses one shared token and a 1-hour session limit.
- Flood limits: default 5 requests/s per visitor IP per tunnel (burst 10) and
  32 open requests per tunnel; sandbox 2/s (burst 4) and 8 open requests.
  Over a limit the visitor gets `429`.
- In one-way mode request bytes count toward `--max-bytes`.
- A wrong token or a refused name stops the client (`server refused tunnel:
  ...`); the server control host (inspector) needs the admin token.
