package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/term"
)

const version = "0.1.0"

// errSessionLimit means the server closed the tunnel because the free plan
// time ran out. The client must not reconnect in that case.
var errSessionLimit = errors.New("session limit reached")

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
	price       int64
	budget      int64
	maxRequests uint64
	maxBytes    int64
}

func (cfg clientConfig) policy() policyMsg {
	return policyMsg{
		Access:      cfg.access,
		Price:       cfg.price,
		Budget:      cfg.budget,
		MaxRequests: cfg.maxRequests,
		MaxBytes:    cfg.maxBytes,
	}
}

type clientState struct {
	ws      *websocket.Conn
	writeMu sync.Mutex
	mu      sync.Mutex
	streams map[uint32]*clientStream
}

type clientStream struct {
	id     uint32
	conn   net.Conn
	ch     chan []byte
	done   chan struct{}
	once   sync.Once
	parent *clientState
}

func (c *clientState) send(typ byte, id uint32, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return c.ws.Write(ctx, websocket.MessageBinary, encodeFrame(typ, id, payload))
}

func (cs *clientStream) enqueue(data []byte) {
	select {
	case cs.ch <- data:
	case <-cs.done:
	}
}

func (cs *clientStream) close() {
	cs.once.Do(func() {
		close(cs.done)
		if cs.conn != nil {
			cs.conn.Close()
		}
		cs.parent.mu.Lock()
		delete(cs.parent.streams, cs.id)
		cs.parent.mu.Unlock()
	})
}

func (c *clientState) closeAll() {
	c.mu.Lock()
	list := make([]*clientStream, 0, len(c.streams))
	for _, cs := range c.streams {
		list = append(list, cs)
	}
	c.mu.Unlock()
	for _, cs := range list {
		cs.close()
	}
}

func (c *clientState) closeStream(id uint32) {
	c.mu.Lock()
	cs := c.streams[id]
	c.mu.Unlock()
	if cs != nil {
		cs.close()
	}
}

func (c *clientState) deliver(id uint32, data []byte) {
	c.mu.Lock()
	cs := c.streams[id]
	c.mu.Unlock()
	if cs != nil {
		cs.enqueue(append([]byte(nil), data...))
	}
}

// newStream registers the stream at once, so data frames that arrive while we
// dial the local port are queued instead of dropped.
func (c *clientState) newStream(id uint32) *clientStream {
	cs := &clientStream{
		id:     id,
		ch:     make(chan []byte, streamQueue),
		done:   make(chan struct{}),
		parent: c,
	}
	c.mu.Lock()
	c.streams[id] = cs
	c.mu.Unlock()
	return cs
}

func (c *clientState) openStream(ctx context.Context, cfg clientConfig, cs *clientStream) {
	id := cs.id
	dialer := net.Dialer{Timeout: 5 * time.Second}
	local, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(cfg.localHost, strconv.Itoa(cfg.localPort)))
	if err != nil {
		dbg("client: dial local failed: %v", err)
		c.send(frameClose, id, nil)
		cs.close()
		return
	}
	dbg("client: local dial ok for stream %d", id)
	cs.conn = local
	select {
	case <-cs.done:
		local.Close()
		return
	default:
	}

	// Server -> local app
	go func() {
		for {
			select {
			case b := <-cs.ch:
				if _, err := local.Write(b); err != nil {
					cs.close()
					return
				}
			case <-cs.done:
				return
			}
		}
	}()

	// Local app -> server
	go func() {
		buf := make([]byte, maxChunkSize)
		for {
			n, err := local.Read(buf)
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, buf[:n])
				if werr := c.send(frameData, id, chunk); werr != nil {
					cs.close()
					return
				}
			}
			if err != nil {
				dbg("client: local read end: %v", err)
				c.send(frameClose, id, nil)
				cs.close()
				return
			}
		}
	}()
}

func runClient(cfg clientConfig, logger *log.Logger, rep *reporter, input <-chan string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	backoff := time.Second
	for {
		started := time.Now()
		err := clientOnce(ctx, cfg, logger, rep, input)
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, errSessionLimit) {
			rep.Stop()
			logger.Printf("free plan: %s. Start a new tunnel to get a new session.", err)
			return nil
		}
		if time.Since(started) > 10*time.Second {
			backoff = time.Second
		}
		if err != nil {
			logger.Printf("disconnected: %v (reconnecting in %s)", err, backoff)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		if backoff < 15*time.Second {
			backoff *= 2
			if backoff > 15*time.Second {
				backoff = 15 * time.Second
			}
		}
	}
}

func clientOnce(ctx context.Context, cfg clientConfig, logger *log.Logger, rep *reporter, input <-chan string) error {
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	// Prefer IPv4: many hosts have no working IPv6 route, and Cloudflare
	// returns AAAA records for the tunnel hostname.
	httpClient := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			d := net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
			if c, err := d.DialContext(ctx, "tcp4", addr); err == nil {
				return c, nil
			}
			return d.DialContext(ctx, "tcp6", addr)
		},
	}}
	conn, _, err := websocket.Dial(dialCtx, cfg.serverURL, &websocket.DialOptions{HTTPClient: httpClient})
	cancel()
	if err != nil {
		return fmt.Errorf("connect %s: %w", cfg.serverURL, err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)

	st := &clientState{ws: conn, streams: map[uint32]*clientStream{}}
	defer st.closeAll()

	ap := newApprover(st, rep, input)
	askCtx, askCancel := context.WithCancel(ctx)
	defer askCancel()
	go ap.run(askCtx)

	reg, _ := json.Marshal(registerMsg{Name: cfg.name, Domain: cfg.domain, Token: cfg.token, Policy: cfg.policy()})
	if err := st.send(frameRegister, 0, reg); err != nil {
		return err
	}

	// Wait for accept or error.
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		if typ != websocket.MessageBinary || len(data) < 5 {
			continue
		}
		switch data[0] {
		case frameAccepted:
			var acc acceptedMsg
			if err := json.Unmarshal(data[5:], &acc); err != nil {
				return errors.New("bad accepted message")
			}
			localURL := fmt.Sprintf("http://%s:%d", cfg.localHost, cfg.localPort)
			rep.Ready(acc.URL, localURL)
			statsCtx, statsCancel := context.WithCancel(ctx)
			defer statsCancel()
			go func() {
				ticker := time.NewTicker(time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-statsCtx.Done():
						return
					case <-ticker.C:
						if err := st.send(frameStatsReq, 0, nil); err != nil {
							return
						}
					}
				}
			}()
			goto connected
		case frameError:
			return fmt.Errorf("server refused tunnel: %s", string(data[5:]))
		}
	}

connected:
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		if typ != websocket.MessageBinary || len(data) < 5 {
			continue
		}
		ftype := data[0]
		id := binary.BigEndian.Uint32(data[1:5])
		payload := data[5:]
		switch ftype {
		case frameNew:
			dbg("client: new stream %d", id)
			cs := st.newStream(id)
			go st.openStream(ctx, cfg, cs)
		case frameData:
			dbg("client: data stream %d (%d bytes)", id, len(payload))
			st.deliver(id, payload)
		case frameClose:
			dbg("client: close stream %d", id)
			st.closeStream(id)
		case frameStats:
			var sm statsMsg
			if err := json.Unmarshal(payload, &sm); err == nil {
				rep.Stats(sm)
			}
		case frameAsk:
			var q askMsg
			if err := json.Unmarshal(payload, &q); err == nil {
				ap.add(q)
			}
		case frameAskDone:
			var d askDoneMsg
			if err := json.Unmarshal(payload, &d); err == nil {
				ap.gotResult(d)
			}
		case frameError:
			msg := string(payload)
			if strings.HasPrefix(msg, "session limit") {
				return errSessionLimit
			}
			logger.Printf("server error: %s", msg)
		}
	}
}

func parseHTTPArgs(args []string) (clientConfig, error) {
	cfg := clientConfig{
		serverURL: "wss://hub.botarena.fun/ws",
		localHost: "127.0.0.1",
		token:     os.Getenv("IMOK_TOKEN"),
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
	fmt.Fprintln(out, "  server "+srv+", token from IMOK_TOKEN, Ctrl+D cancels")
	if os.Getenv("IMOK_TOKEN") == "" {
		v, ok := ask("token (blank = none)", "")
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
	if v, ok := ask("name (blank = random)", ""); !ok {
		return nil, false
	} else if v != "" {
		args = append(args, "--name", v)
	}
	if v, ok := ask("access: open or ask", "open"); !ok {
		return nil, false
	} else if strings.EqualFold(v, "ask") || strings.EqualFold(v, "approve") {
		args = append(args, "--approve")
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
			fmt.Println("       [--approve | --access open|ask] [--price credits] [--budget credits] [--max-requests n] [--max-bytes size]")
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
	token := fs.String("token", os.Getenv("IMOK_TOKEN"), "optional shared token clients must supply")
	publicScheme := fs.String("public-scheme", "https", "URL scheme printed for tunnel URLs")
	maxLifetime := fs.Duration("max-lifetime", 0, "close each tunnel after this duration (0 = no limit)")
	fs.Parse(args)

	logger := log.New(os.Stderr, "imok: ", log.LstdFlags)
	srv := NewServer(*baseDomain, *controlHost, *publicScheme, *token, logger)
	srv.maxLifetime = *maxLifetime
	httpSrv := &http.Server{
		Addr:              *listen,
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
	}
	logger.Printf("listening on %s · base domain %s · control host %s · token %v", *listen, srv.baseDomain, srv.controlHost, srv.token != "")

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
  imok server [--listen 127.0.0.1:8088] [--base-domain botarena.fun] [--control-host hub.botarena.fun] [--max-lifetime 1h]
  imok version

Offer flags for imok http (enforced by the server for every visitor):
  --approve            ask-first access: type y, a (allow all) or n, then Enter
  --price N            credits one allowed request costs
  --budget N           most credits visitors may spend through the tunnel
  --max-requests N     most allowed requests for this tunnel
  --max-bytes SIZE     most response bytes for this tunnel (e.g. 10MB)

Token: pass --token, or set IMOK_TOKEN in the environment for client and server.`)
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
	case "version", "--version", "-v":
		fmt.Println("imok " + version)
	case "help", "--help", "-h":
		usage()
	default:
		usage()
		os.Exit(2)
	}
}
