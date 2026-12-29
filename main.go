package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"
)

const version = "0.4.1"

var debugOn = os.Getenv("IMOK_DEBUG") != ""

func dbg(format string, args ...any) {
	if debugOn {
		fmt.Fprintf(os.Stderr, "[debug] "+format+"\n", args...)
	}
}

type clientConfig struct {
	serverURL string
	name      string
	domain    string
	token     string
	localHost string
	localPort int

	// Offer sent to the server (safer: "ask" access, price, budget, caps).
	access      string
	oneWay      bool
	price       int64
	budget      int64
	maxRequests uint64
	maxBytes    int64

	// Stripe paywall key, currency and price of one credit in cents.
	stripeKey string
	currency  string
	unitCents int
}

func parseHTTPArgs(args []string) (clientConfig, error) {
	cfg := clientConfig{
		serverURL: "wss://hub.botarena.fun/ws",
		localHost: "127.0.0.1",
		token:     os.Getenv("IMOK_TOKEN"),
		stripeKey: os.Getenv("IMOK_STRIPE_KEY"),
		currency:  "eur",
		unitCents: 100,
	}
	if v := os.Getenv("IMOK_SERVER"); v != "" {
		cfg.serverURL = v
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-h" || a == "--help" {
			return cfg, flag.ErrHelp
		}
		if a == "--approve" {
			cfg.access = "ask"
			continue
		}
		if a == "--one-way" {
			cfg.oneWay = true
			continue
		}
		if strings.HasPrefix(a, "--") {
			key, val, hasVal := strings.Cut(a[2:], "=")
			if !hasVal {
				if i+1 >= len(args) {
					return cfg, fmt.Errorf("missing value for --%s", key)
				}
				i++
				val = args[i]
			}
			switch key {
			case "server":
				cfg.serverURL = val
			case "name":
				cfg.name = val
			case "domain":
				cfg.domain = val
			case "token":
				cfg.token = val
			case "local-host":
				cfg.localHost = val
			case "access":
				v := strings.ToLower(val)
				if v != "ask" && v != "open" {
					return cfg, fmt.Errorf("invalid --access %q (use ask or open)", val)
				}
				cfg.access = v
			case "price":
				n, err := strconv.ParseInt(val, 10, 64)
				if err != nil || n < 0 {
					return cfg, fmt.Errorf("invalid --price: %s", val)
				}
				cfg.price = n
			case "budget":
				n, err := strconv.ParseInt(val, 10, 64)
				if err != nil || n < 0 {
					return cfg, fmt.Errorf("invalid --budget: %s", val)
				}
				cfg.budget = n
			case "max-requests":
				n, err := strconv.ParseUint(val, 10, 64)
				if err != nil {
					return cfg, fmt.Errorf("invalid --max-requests: %s", val)
				}
				cfg.maxRequests = n
			case "max-bytes":
				n, err := parseByteSize(val)
				if err != nil {
					return cfg, fmt.Errorf("invalid --max-bytes: %s", val)
				}
				cfg.maxBytes = n
			case "stripe-key":
				if val != "" && !strings.HasPrefix(val, "rk_live_") && !strings.HasPrefix(val, "rk_test_") {
					return cfg, fmt.Errorf("invalid --stripe-key: use a restricted key (rk_live_... or rk_test_...)")
				}
				cfg.stripeKey = val
			case "currency":
				c := strings.ToLower(strings.TrimSpace(val))
				if len(c) != 3 {
					return cfg, fmt.Errorf("invalid --currency %q (use a 3-letter code such as eur or usd)", val)
				}
				for _, r := range c {
					if r < 'a' || r > 'z' {
						return cfg, fmt.Errorf("invalid --currency %q (use a 3-letter code such as eur or usd)", val)
					}
				}
				cfg.currency = c
			case "unit-cents":
				n, err := strconv.Atoi(val)
				if err != nil || n < 1 {
					return cfg, fmt.Errorf("invalid --unit-cents: %s (use a whole number of cents, 1 or more)", val)
				}
				cfg.unitCents = n
			default:
				return cfg, fmt.Errorf("unknown flag --%s", key)
			}
			continue
		}
		if strings.HasPrefix(a, "-") {
			return cfg, fmt.Errorf("unknown flag %s", a)
		}
		if cfg.localPort != 0 {
			return cfg, fmt.Errorf("unexpected argument: %s", a)
		}
		p, err := strconv.Atoi(a)
		if err != nil || p < 1 || p > 65535 {
			return cfg, fmt.Errorf("invalid port: %s", a)
		}
		cfg.localPort = p
	}
	if cfg.localPort == 0 {
		return cfg, errors.New("missing local port")
	}
	if !strings.Contains(cfg.serverURL, "://") {
		cfg.serverURL = "wss://" + cfg.serverURL
	}
	return cfg, nil
}

// askArgs is the quick setup for `imok` or `imok http` with no arguments in a
// terminal. It asks for the port and the offer flags, then returns the same
// arguments the user could have typed. ok is false on Ctrl+D / Ctrl+C.
func askArgs(in io.Reader, out io.Writer) (args []string, ok bool) {
	rd := bufio.NewReader(in)
	ask := func(label, def string) (string, bool) {
		if def != "" {
			fmt.Fprintf(out, "  %s [%s]: ", label, def)
		} else {
			fmt.Fprintf(out, "  %s: ", label)
		}
		line, err := rd.ReadString('\n')
		if err != nil && strings.TrimSpace(line) == "" {
			fmt.Fprintln(out)
			return "", false
		}
		line = strings.TrimSpace(line)
		if line == "" {
			return def, true
		}
		return line, true
	}
	askNum := func(label, def string) (string, bool) {
		for {
			v, ok := ask(label, def)
			if !ok {
				return "", false
			}
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
				return v, true
			}
			fmt.Fprintln(out, "  enter a whole number, 0 or more")
		}
	}

	fmt.Fprintln(out, "\nimok quick setup — Enter keeps the value in brackets")
	srv := os.Getenv("IMOK_SERVER")
	if srv == "" {
		srv = "wss://hub.botarena.fun/ws"
	}
	fmt.Fprintln(out, "  server "+srv+", Ctrl+D cancels")
	if os.Getenv("IMOK_TOKEN") == "" {
		v, ok := ask("token (blank = anonymous sandbox)", "")
		if !ok {
			return nil, false
		}
		if v != "" {
			args = append(args, "--token", v)
		}
	}

	for {
		v, ok := ask("local port", "3000")
		if !ok {
			return nil, false
		}
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 65535 {
			args = append(args, v)
			break
		}
		fmt.Fprintln(out, "  enter a port number from 1 to 65535")
	}
	if v, ok := ask("name (blank = random; needs a token)", ""); !ok {
		return nil, false
	} else if v != "" {
		args = append(args, "--name", v)
	}
	if v, ok := ask("access: open or ask", "open"); !ok {
		return nil, false
	} else if strings.EqualFold(v, "ask") || strings.EqualFold(v, "approve") {
		args = append(args, "--approve")
	}
	if v, ok := ask("one-way diode: discard app responses? yes or no", "no"); !ok {
		return nil, false
	} else if strings.EqualFold(v, "yes") || strings.EqualFold(v, "y") {
		args = append(args, "--one-way")
	}
	if v, ok := askNum("price per request in credits (0 = free)", "0"); !ok {
		return nil, false
	} else if v != "0" {
		args = append(args, "--price", v)
	}
	if v, ok := askNum("budget in credits (0 = no limit)", "0"); !ok {
		return nil, false
	} else if v != "0" {
		args = append(args, "--budget", v)
	}
	if v, ok := askNum("max requests (0 = no limit)", "0"); !ok {
		return nil, false
	} else if v != "0" {
		args = append(args, "--max-requests", v)
	}
	for {
		v, ok := ask("max bytes, e.g. 10MB (0 = no limit)", "0")
		if !ok {
			return nil, false
		}
		if n, err := parseByteSize(v); err == nil {
			if n > 0 {
				args = append(args, "--max-bytes", v)
			}
			break
		}
		fmt.Fprintln(out, "  enter a size such as 500KB or 10MB, or 0")
	}
	fmt.Fprintln(out)
	return args, true
}

func runHTTP(args []string) {
	if len(args) == 0 && term.IsTerminal(int(os.Stdin.Fd())) {
		var ok bool
		args, ok = askArgs(os.Stdin, os.Stdout)
		if !ok {
			fmt.Fprintln(os.Stderr, "cancelled")
			return
		}
	}
	cfg, err := parseHTTPArgs(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Println("Usage: imok http <local-port> [--name name] [--domain custom.host] [--server wss://hub.botarena.fun/ws] [--token token] [--local-host 127.0.0.1]")
			fmt.Println("       [--approve | --access open|ask] [--one-way] [--price credits] [--budget credits] [--max-requests n] [--max-bytes size]")
			fmt.Println("       [--stripe-key rk_live_...] [--currency eur] [--unit-cents 100]   (Stripe paywall for priced tunnels)")
			return
		}
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(2)
	}
	logger := log.New(os.Stderr, "imok: ", 0)
	rep := newReporter(os.Stdout)
	defer rep.Stop()
	input := startStdin(os.Stdin)
	if err := runClient(cfg, logger, rep, input); err != nil {
		logger.Fatal(err)
	}
}

// parseByteSize reads a size such as 4096, 64KB, 10MB or 0.5GB.
func parseByteSize(s string) (int64, error) {
	t := strings.ToUpper(strings.TrimSpace(s))
	mul := int64(1)
	for _, suffix := range []struct {
		s   string
		mul int64
	}{{"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10}, {"K", 1 << 10}, {"M", 1 << 20}, {"G", 1 << 30}, {"B", 1}} {
		if strings.HasSuffix(t, suffix.s) {
			mul = suffix.mul
			t = strings.TrimSpace(strings.TrimSuffix(t, suffix.s))
			break
		}
	}
	v, err := strconv.ParseFloat(t, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("bad size")
	}
	return int64(v * float64(mul)), nil
}

func runServer(args []string) {
	fs := flag.NewFlagSet("imok server", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:8088", "address to listen on")
	baseDomain := fs.String("base-domain", "botarena.fun", "domain used for tunnel subdomains")
	controlHost := fs.String("control-host", "", "hostname for control/inspector endpoints (default control.<base-domain>)")
	token := fs.String("token", os.Getenv("IMOK_TOKEN"), "shared token for full tunnels; clients without it get the anonymous sandbox")
	adminToken := fs.String("admin-token", os.Getenv("IMOK_ADMIN_TOKEN"), "token for the inspector and control endpoints (default: the shared token)")
	publicScheme := fs.String("public-scheme", "https", "URL scheme printed for tunnel URLs")
	maxLifetime := fs.Duration("max-lifetime", 0, "close each tunnel after this duration (0 = no limit)")
	rateLimit := fs.Float64("rate-limit", 5, "visitor requests per second per IP per tunnel (0 = off)")
	rateBurst := fs.Int("rate-burst", 10, "burst size for --rate-limit")
	maxConcurrent := fs.Int("max-concurrent", 32, "open visitor requests per tunnel (0 = off)")
	tokensFile := fs.String("tokens-file", os.Getenv("IMOK_TOKENS_FILE"), "JSON file with sold token records (empty = legacy single-token mode)")
	passesFile := fs.String("passes-file", os.Getenv("IMOK_PASSES_FILE"), "JSON file with visitor passes and redeemed Stripe sessions (empty = memory only)")
	sandboxPerHour := fs.Int("sandbox-per-hour", 5, "anonymous sandbox tunnel creations per client IP per hour (0 = off)")
	auditLog := fs.String("audit-log", os.Getenv("IMOK_AUDIT_LOG"), "append-only JSONL compliance log path (empty = off)")
	fs.Parse(args)

	logger := log.New(os.Stderr, "imok: ", log.LstdFlags)
	srv := NewServer(*baseDomain, *controlHost, *publicScheme, *token, logger)
	srv.adminToken = *adminToken
	if srv.adminToken == "" {
		srv.adminToken = *token
	}
	srv.maxLifetime = *maxLifetime
	srv.rateLimit = *rateLimit
	srv.rateBurst = *rateBurst
	srv.maxConcurrent = *maxConcurrent
	srv.sandboxPerHour = *sandboxPerHour
	if *tokensFile != "" {
		store, err := openTokenStore(*tokensFile)
		if err != nil {
			logger.Fatalf("token store: %v", err)
		}
		srv.tokens = store
	}
	if *passesFile != "" {
		ps, err := openPassStore(*passesFile)
		if err != nil {
			logger.Fatalf("pass store: %v", err)
		}
		srv.passes = ps
	}
	if *auditLog != "" {
		al, err := openAuditLog(*auditLog)
		if err != nil {
			logger.Fatalf("audit log: %v", err)
		}
		srv.audit = al
		defer al.Close()
	}
	httpSrv := &http.Server{
		Addr:              *listen,
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
	}
	logger.Printf("listening on %s · base domain %s · control host %s · token %v · tokens file %v · admin auth %v · rate %.1f/s burst %d · max concurrent %d · sandbox %d/h per IP · audit log %v",
		*listen, srv.baseDomain, srv.controlHost, srv.token != "", srv.tokens != nil, srv.adminToken != "", srv.rateLimit, srv.rateBurst, srv.maxConcurrent, srv.sandboxPerHour, srv.audit != nil)
	if srv.adminToken == "" {
		logger.Printf("WARNING: no admin token; the control host (inspector, /requests.json, /_ask) is open. Use --admin-token or --token.")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		httpSrv.Shutdown(shutdownCtx)
	}()
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Fatal(err)
	}
}

func usage() {
	fmt.Println(`imok ` + version + ` — instant tunnels with zero-config TLS

Usage:
  imok                                   quick setup in a terminal, then start a tunnel
  imok http [<local-port> ...flags]      start a tunnel (no args in a terminal = quick setup)
  imok mcp                               MCP server on stdio for AI agents
  imok server [--listen 127.0.0.1:8088] [--base-domain botarena.fun] [--control-host hub.botarena.fun]
              [--token T] [--admin-token A] [--max-lifetime 1h] [--rate-limit 5] [--rate-burst 10] [--max-concurrent 32]
              [--tokens-file tokens.json] [--sandbox-per-hour 5] [--audit-log audit.jsonl]
  imok version

Offer flags for imok http (enforced by the server for every visitor):
  --approve            ask-first access: type y, a (allow all) or n, then Enter
  --one-way            one-way diode: visitor gets 202 at once, app responses are discarded
  --price N            credits one allowed request costs
  --budget N           most credits visitors may spend through the tunnel
  --max-requests N     most allowed requests for this tunnel
  --max-bytes SIZE     most traffic for this tunnel (e.g. 10MB)
  --stripe-key KEY     Stripe restricted key (rk_live_... / rk_test_...) for the 402 paywall
  --currency CODE      currency for Stripe checkout (default eur)
  --unit-cents N       price of one credit in cents (default 100)

Token: pass --token, or set IMOK_TOKEN in the environment for client and server.
Stripe: --stripe-key also reads IMOK_STRIPE_KEY. A token record with stripe_key wins.
Without a token (when the server has one), a tunnel runs in the anonymous sandbox:
random name only, 15 minutes, 50 requests, 5 MB.`)
}

func main() {
	if len(os.Args) < 2 {
		if term.IsTerminal(int(os.Stdin.Fd())) {
			runHTTP(nil)
			return
		}
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "server":
		runServer(os.Args[2:])
	case "http":
		runHTTP(os.Args[2:])
	case "mcp":
		runMCP(os.Args[2:])
	case "version", "--version", "-v":
		fmt.Println("imok " + version)
	case "help", "--help", "-h":
		usage()
	default:
		usage()
		os.Exit(2)
	}
}
