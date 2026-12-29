// Package imok is the embeddable Go client for the imok tunnel. It has no
// terminal or CLI dependencies. Call Listen with a Config to expose a local
// HTTP server on a public HTTPS URL.
//
//	t, err := imok.Listen(ctx, imok.Config{LocalAddr: "127.0.0.1:3000"})
//	if err != nil { return err }
//	defer t.Close()
//	fmt.Println("public URL:", t.URL)
package imok

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// DefaultServerURL is the public imok server WebSocket endpoint.
const DefaultServerURL = "wss://hub.botarena.fun/ws"

// ErrSessionLimit means the server closed the tunnel because its time ran out
// (sandbox or free plan). Do not reconnect automatically.
var ErrSessionLimit = errors.New("session limit reached")

// ErrRefused means the server refused the register message (invalid token,
// reserved or taken name, custom name without a token). Retrying will not help.
var ErrRefused = errors.New("server refused tunnel")

// Frame types over the tunnel WebSocket: [1 byte type][4 bytes stream id][payload].
const (
	frameRegister = 'R'
	frameAccepted = 'A'
	frameError    = 'E'
	frameNew      = 'N'
	frameData     = 'D'
	frameClose    = 'C'
	frameStatsReq = 'S'
	frameStats    = 'T'
	frameAsk      = 'Q'
	frameAskDone  = 'q'
	frameDecision = 'K'
)

const (
	maxChunkSize = 32 * 1024
	streamQueue  = 64
)

type registerMsg struct {
	Name   string    `json:"name,omitempty"`
	Domain string    `json:"domain,omitempty"`
	Token  string    `json:"token,omitempty"`
	Policy policyMsg `json:"policy,omitempty"`
}

type policyMsg struct {
	Access      string `json:"access,omitempty"`
	Price       int64  `json:"price,omitempty"`
	Budget      int64  `json:"budget,omitempty"`
	MaxRequests uint64 `json:"maxRequests,omitempty"`
	MaxBytes    int64  `json:"maxBytes,omitempty"`
	OneWay      bool   `json:"oneWay,omitempty"`
	StripeKey   string `json:"stripeKey,omitempty"`
	Currency    string `json:"currency,omitempty"`
	UnitCents   int    `json:"unitCents,omitempty"`
}

type acceptedMsg struct {
	Host      string   `json:"host"`
	URL       string   `json:"url"`
	Hosts     []string `json:"hosts,omitempty"`
	Sandbox   bool     `json:"sandbox,omitempty"`
	ExpiresIn int64    `json:"expiresIn,omitempty"`
}

type askMsg struct {
	ID     uint64 `json:"id"`
	Method string `json:"method"`
	Path   string `json:"path"`
	IP     string `json:"ip,omitempty"`
	Price  int64  `json:"price,omitempty"`
}

type askDoneMsg struct {
	ID     uint64 `json:"id"`
	Result string `json:"result"`
}

type decisionMsg struct {
	ID     uint64 `json:"id"`
	Allow  bool   `json:"allow"`
	Always bool   `json:"always,omitempty"`
}

// RequestLog is one served request, as shown in stats.
type RequestLog struct {
	Time   time.Time `json:"time"`
	Host   string    `json:"host"`
	Method string    `json:"method"`
	Path   string    `json:"path"`
	Status int       `json:"status"`
	Bytes  int64     `json:"bytes"`
	Ms     int64     `json:"ms"`
	Cost   int64     `json:"cost,omitempty"`
}

type statsMsg struct {
	Total       uint64       `json:"total"`
	Active      int64        `json:"active"`
	Up          int64        `json:"up"`
	Down        int64        `json:"down"`
	S2xx        uint64       `json:"s2xx"`
	S3xx        uint64       `json:"s3xx"`
	S4xx        uint64       `json:"s4xx"`
	S5xx        uint64       `json:"s5xx"`
	Recent      []RequestLog `json:"recent"`
	ExpiresIn   int64        `json:"expiresIn,omitempty"`
	Access      string       `json:"access,omitempty"`
	Price       int64        `json:"price,omitempty"`
	Budget      int64        `json:"budget,omitempty"`
	Spent       int64        `json:"spent,omitempty"`
	Allowed     uint64       `json:"allowed,omitempty"`
	MaxRequests uint64       `json:"maxRequests,omitempty"`
	MaxBytes    int64        `json:"maxBytes,omitempty"`
	OneWay      bool         `json:"oneWay,omitempty"`
	Sandbox     bool         `json:"sandbox,omitempty"`
}

// AskEvent is one visitor request that waits for the owner's answer when
// Access is "ask".
type AskEvent struct {
	ID     uint64
	Method string
	Path   string
	IP     string
	Price  int64
}

// Stats is the live view of a tunnel, sent about once per second.
type Stats struct {
	Total       uint64
	Active      int64
	Up          int64
	Down        int64
	S2xx        uint64
	S3xx        uint64
	S4xx        uint64
	S5xx        uint64
	Recent      []RequestLog
	ExpiresIn   int64
	Access      string
	Price       int64
	Budget      int64
	Spent       int64
	Allowed     uint64
	MaxRequests uint64
	MaxBytes    int64
	OneWay      bool
	Sandbox     bool
}

// Config tells Listen what to expose and how.
type Config struct {
	// LocalAddr is the local host:port to forward requests to, for example
	// "127.0.0.1:3000". The port is required; an empty host means 127.0.0.1.
	LocalAddr string
	// ServerURL is the imok server WebSocket URL. Empty means DefaultServerURL.
	ServerURL string
	// Token is the tunnel token. Empty with a token-protected server puts the
	// tunnel in anonymous sandbox mode (random name, 15m, 50 requests, 5 MB).
	Token string
	// Name asks for a fixed subdomain. Needs a token.
	Name string
	// Domain asks for a custom host name. Needs a token.
	Domain string

	// Offer: Access is "open" (default) or "ask". OnAsk answers asks.
	Access      string
	OneWay      bool // one-way diode: the local app's response is never sent back
	Price       int64
	Budget      int64
	MaxRequests uint64
	MaxBytes    int64

	// Stripe paywall for priced tunnels: a restricted key (rk_live_ or
	// rk_test_), the currency (default "eur") and the price of one credit in
	// cents (default 100). A token record's stripe_key takes precedence.
	StripeKey string
	Currency  string
	UnitCents int

	// OnAsk answers an ask-first request. Returning true lets the request
	// through. Nil means deny.
	OnAsk func(AskEvent) bool
	// OnAskAlways, when set, replaces OnAsk and can also allow all further
	// requests for the session (always=true). ctx ends when the tunnel ends.
	OnAskAlways func(ctx context.Context, ev AskEvent) (allow, always bool)
	// OnAskDone is called when the server resolves an ask (approved, denied,
	// timeout, allowed-all), for example to clear a pending prompt.
	OnAskDone func(id uint64, result string)
	// OnStats receives the live stats snapshot about once per second.
	OnStats func(Stats)
	// Logger receives connection messages. Nil means no logging.
	Logger *log.Logger
}

// Tunnel is a live tunnel returned by Listen.
type Tunnel struct {
	URL     string
	Host    string
	Hosts   []string
	Sandbox bool
	OneWay  bool

	cfg    Config
	conn   *websocket.Conn
	cancel context.CancelFunc

	writeMu sync.Mutex
	mu      sync.Mutex
	streams map[uint32]*stream
	recent  []RequestLog
	closed  bool

	done chan struct{}
	err  error
}

// Listen starts a tunnel and returns when the server has accepted it, so URL
// is already live. The tunnel runs until Close, the context ends, or the
// server closes it (ErrSessionLimit or another error; see Done and Err).
func Listen(ctx context.Context, cfg Config) (*Tunnel, error) {
	host, port, err := splitLocalAddr(cfg.LocalAddr)
	if err != nil {
		return nil, err
	}
	cfg.LocalAddr = net.JoinHostPort(host, port)
	if cfg.ServerURL == "" {
		cfg.ServerURL = DefaultServerURL
	}
	if !strings.Contains(cfg.ServerURL, "://") {
		cfg.ServerURL = "wss://" + cfg.ServerURL
	}
	if cfg.Access != "ask" {
		cfg.Access = "open"
	}

	tunnelCtx, cancel := context.WithCancel(ctx)
	dialCtx, dialCancel := context.WithTimeout(tunnelCtx, 15*time.Second)
	// Prefer IPv4: many hosts have no working IPv6 route, and the tunnel
	// hostname often has AAAA records.
	httpClient := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			d := net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
			if c, err := d.DialContext(ctx, "tcp4", addr); err == nil {
				return c, nil
			}
			return d.DialContext(ctx, "tcp6", addr)
		},
	}}
	conn, _, err := websocket.Dial(dialCtx, cfg.ServerURL, &websocket.DialOptions{HTTPClient: httpClient})
	dialCancel()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("connect %s: %w", cfg.ServerURL, err)
	}
	conn.SetReadLimit(1 << 20)

	t := &Tunnel{
		cfg:     cfg,
		conn:    conn,
		cancel:  cancel,
		streams: map[uint32]*stream{},
		done:    make(chan struct{}),
	}
	reg, _ := json.Marshal(registerMsg{
		Name:   cfg.Name,
		Domain: cfg.Domain,
		Token:  cfg.Token,
		Policy: policyMsg{
			Access:      cfg.Access,
			Price:       cfg.Price,
			Budget:      cfg.Budget,
			MaxRequests: cfg.MaxRequests,
			MaxBytes:    cfg.MaxBytes,
			OneWay:      cfg.OneWay,
			StripeKey:   cfg.StripeKey,
			Currency:    cfg.Currency,
			UnitCents:   cfg.UnitCents,
		},
	})
	if err := t.send(frameRegister, 0, reg); err != nil {
		conn.CloseNow()
		cancel()
		return nil, err
	}

	// Wait for accepted or error.
	for {
		typ, data, err := conn.Read(tunnelCtx)
		if err != nil {
			conn.CloseNow()
			cancel()
			return nil, err
		}
		if typ != websocket.MessageBinary || len(data) < 5 {
			continue
		}
		switch data[0] {
		case frameAccepted:
			var acc acceptedMsg
			if err := json.Unmarshal(data[5:], &acc); err != nil {
				conn.CloseNow()
				cancel()
				return nil, errors.New("bad accepted message")
			}
			t.URL, t.Host, t.Hosts, t.Sandbox = acc.URL, acc.Host, acc.Hosts, acc.Sandbox
			t.OneWay = cfg.OneWay
			go t.readLoop(tunnelCtx)
			go t.statsLoop(tunnelCtx)
			return t, nil
		case frameError:
			msg := string(data[5:])
			conn.CloseNow()
			cancel()
			if strings.HasPrefix(msg, "session limit") {
				return nil, fmt.Errorf("%w: %s", ErrSessionLimit, msg)
			}
			return nil, fmt.Errorf("%w: %s", ErrRefused, msg)
		}
	}
}

func splitLocalAddr(addr string) (host, port string, err error) {
	if addr == "" {
		return "", "", errors.New("LocalAddr is empty (want host:port)")
	}
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		// Allow ":3000" or "3000".
		if n, perr := net.LookupPort("tcp", addr); perr == nil {
			return "127.0.0.1", fmt.Sprint(n), nil
		}
		return "", "", fmt.Errorf("bad LocalAddr %q (want host:port): %w", addr, err)
	}
	if h == "" {
		h = "127.0.0.1"
	}
	if p == "" {
		return "", "", fmt.Errorf("bad LocalAddr %q (missing port)", addr)
	}
	return h, p, nil
}

// Close stops the tunnel now. It is safe to call more than once.
func (t *Tunnel) Close() error {
	t.cancel()
	t.conn.Close(websocket.StatusNormalClosure, "closed by owner")
	t.closeAllStreams()
	return nil
}

// Done is closed when the tunnel ends (Close, context end, or server close).
func (t *Tunnel) Done() <-chan struct{} { return t.done }

// Err returns why the tunnel ended, after Done is closed.
func (t *Tunnel) Err() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}

// Requests returns a copy of the recent requests (newest last, up to 20).
func (t *Tunnel) Requests() []RequestLog {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]RequestLog, len(t.recent))
	copy(out, t.recent)
	return out
}

func (t *Tunnel) finish(err error) {
	t.cancel()
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.closed = true
	t.err = err
	t.mu.Unlock()
	t.closeAllStreams()
	close(t.done)
}

func (t *Tunnel) send(typ byte, id uint32, payload []byte) error {
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	b := make([]byte, 5+len(payload))
	b[0] = typ
	binary.BigEndian.PutUint32(b[1:5], id)
	copy(b[5:], payload)
	return t.conn.Write(ctx, websocket.MessageBinary, b)
}

func (t *Tunnel) statsLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := t.send(frameStatsReq, 0, nil); err != nil {
				return
			}
		}
	}
}

func (t *Tunnel) readLoop(ctx context.Context) {
	defer func() {
		t.conn.CloseNow()
		t.finish(tunnelErr(ctx))
	}()
	for {
		typ, data, err := t.conn.Read(ctx)
		if err != nil {
			return
		}
		if typ != websocket.MessageBinary || len(data) < 5 {
			continue
		}
		ftype := data[0]
		id := binary.BigEndian.Uint32(data[1:5])
		payload := data[5:]
		switch ftype {
		case frameNew:
			cs := t.newStream(id)
			go t.openStream(ctx, cs)
		case frameData:
			t.deliver(id, payload)
		case frameClose:
			t.closeStream(id)
		case frameStats:
			var sm statsMsg
			if err := json.Unmarshal(payload, &sm); err != nil {
				continue
			}
			t.mu.Lock()
			t.recent = sm.Recent
			t.mu.Unlock()
			if t.cfg.OnStats != nil {
				t.cfg.OnStats(toStats(sm))
			}
		case frameAsk:
			var q askMsg
			if err := json.Unmarshal(payload, &q); err != nil {
				continue
			}
			go t.handleAsk(ctx, q)
		case frameAskDone:
			var d askDoneMsg
			if err := json.Unmarshal(payload, &d); err != nil {
				continue
			}
			if t.cfg.OnAskDone != nil {
				t.cfg.OnAskDone(d.ID, d.Result)
			}
		case frameError:
			msg := string(payload)
			if strings.HasPrefix(msg, "session limit") {
				t.finish(fmt.Errorf("%w: %s", ErrSessionLimit, msg))
				return
			}
			if t.cfg.Logger != nil {
				t.cfg.Logger.Printf("server error: %s", msg)
			}
		}
	}
}

// tunnelErr converts the read error into a useful reason once ctx is done.
func tunnelErr(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil
	}
	return ctx.Err()
}

func (t *Tunnel) handleAsk(ctx context.Context, q askMsg) {
	ev := AskEvent{ID: q.ID, Method: q.Method, Path: q.Path, IP: q.IP, Price: q.Price}
	var allow, always bool
	switch {
	case t.cfg.OnAskAlways != nil:
		allow, always = t.cfg.OnAskAlways(ctx, ev)
	case t.cfg.OnAsk != nil:
		allow = t.cfg.OnAsk(ev)
	}
	if ctx.Err() != nil {
		return
	}
	payload, _ := json.Marshal(decisionMsg{ID: q.ID, Allow: allow, Always: always})
	_ = t.send(frameDecision, 0, payload)
}

func toStats(sm statsMsg) Stats {
	return Stats{
		Total: sm.Total, Active: sm.Active, Up: sm.Up, Down: sm.Down,
		S2xx: sm.S2xx, S3xx: sm.S3xx, S4xx: sm.S4xx, S5xx: sm.S5xx,
		Recent: sm.Recent, ExpiresIn: sm.ExpiresIn,
		Access: sm.Access, Price: sm.Price, Budget: sm.Budget, Spent: sm.Spent,
		Allowed: sm.Allowed, MaxRequests: sm.MaxRequests, MaxBytes: sm.MaxBytes,
		OneWay: sm.OneWay, Sandbox: sm.Sandbox,
	}
}

// ---- streams ----

type stream struct {
	id     uint32
	conn   net.Conn
	ch     chan []byte
	done   chan struct{}
	once   sync.Once
	parent *Tunnel
}

func (t *Tunnel) newStream(id uint32) *stream {
	cs := &stream{id: id, ch: make(chan []byte, streamQueue), done: make(chan struct{}), parent: t}
	t.mu.Lock()
	t.streams[id] = cs
	t.mu.Unlock()
	return cs
}

func (t *Tunnel) closeStream(id uint32) {
	t.mu.Lock()
	cs := t.streams[id]
	t.mu.Unlock()
	if cs != nil {
		cs.close()
	}
}

func (t *Tunnel) deliver(id uint32, data []byte) {
	t.mu.Lock()
	cs := t.streams[id]
	t.mu.Unlock()
	if cs != nil {
		select {
		case cs.ch <- append([]byte(nil), data...):
		case <-cs.done:
		}
	}
}

func (t *Tunnel) closeAllStreams() {
	t.mu.Lock()
	list := make([]*stream, 0, len(t.streams))
	for _, cs := range t.streams {
		list = append(list, cs)
	}
	t.mu.Unlock()
	for _, cs := range list {
		cs.close()
	}
}

func (cs *stream) close() {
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

func (t *Tunnel) openStream(ctx context.Context, cs *stream) {
	id := cs.id
	dialer := net.Dialer{Timeout: 5 * time.Second}
	local, err := dialer.DialContext(ctx, "tcp", t.cfg.LocalAddr)
	if err != nil {
		_ = t.send(frameClose, id, nil)
		cs.close()
		return
	}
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

	if t.cfg.OneWay {
		// Diode mode: drain and discard what the local app answers. Nothing it
		// returns is sent back; the server drops it anyway.
		go func() {
			_, _ = io.Copy(io.Discard, local)
			_ = t.send(frameClose, id, nil)
			cs.close()
		}()
		return
	}

	// Local app -> server
	go func() {
		buf := make([]byte, maxChunkSize)
		for {
			n, err := local.Read(buf)
			if n > 0 {
				if werr := t.send(frameData, id, buf[:n]); werr != nil {
					cs.close()
					return
				}
			}
			if err != nil {
				_ = t.send(frameClose, id, nil)
				cs.close()
				return
			}
		}
	}()
}
