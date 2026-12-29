package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	maxLogEntries   = 200
	maxRecentPerTun = 20

	// Sandbox limits for anonymous clients (no token).
	sandboxLifetime      = 15 * time.Minute
	sandboxMaxRequests   = 50
	sandboxMaxBytes      = 5 << 20
	sandboxRateLimit     = 2.0
	sandboxRateBurst     = 4
	sandboxMaxConcurrent = 8

	// One-way streams are forgotten after this long if the client never closes.
	oneWayStreamTTL = 60 * time.Second
)

var reservedNames = map[string]bool{
	"control": true, "hub": true, "www": true, "api": true, "admin": true,
	"mail": true, "ftp": true, "ns": true, "ns1": true, "ns2": true,
	"localhost": true, "demo": true, "teddy": true, "bratsche": true,
}

type reqLog struct {
	Time   time.Time `json:"time"`
	Host   string    `json:"host"`
	Method string    `json:"method"`
	Path   string    `json:"path"`
	Status int       `json:"status"`
	Bytes  int64     `json:"bytes"`
	Ms     int64     `json:"ms"`
	Cost   int64     `json:"cost,omitempty"`
}

// askTimeout is how long a visitor waits for the owner's answer before the
// server refuses the request.
const askTimeout = 60 * time.Second

type tunnel struct {
	server    *Server
	conn      *websocket.Conn
	name      string
	hosts     []string
	createdAt time.Time
	expiresAt time.Time
	requests  atomic.Uint64
	active    atomic.Int64
	up        atomic.Int64
	down      atomic.Int64
	s2xx      atomic.Uint64
	s3xx      atomic.Uint64
	s4xx      atomic.Uint64
	s5xx      atomic.Uint64

	recentMu sync.Mutex
	recent   []reqLog

	// policyMu guards the offer set by the owner: access mode, price, budget,
	// caps, the meter, and the waiters that wait for an answer.
	policyMu sync.Mutex
	access   string // "open" or "ask"; may flip to "open" on allow-all
	price    int64
	budget   int64
	maxReqs  uint64
	maxBytes int64
	spent    int64
	allowed  uint64
	oneWay   bool
	tasks    map[uint64]chan decisionMsg
	askSeq   atomic.Uint64

	// Stripe paywall state (guarded by policyMu): restricted key, currency
	// and price of one credit in cents. Visitor passes and redeemed Stripe
	// session ids live in the Server-wide passStore.
	stripeKey string
	currency  string
	unitCents int

	// Policy locks and audit data for this session.
	token           string
	tokenLabel      string
	lifetimeCeiling time.Duration

	// Limits that depend on the tier (anonymous sandbox or token).
	sandbox       bool
	rateLimit     float64
	rateBurst     int
	maxConcurrent int

	writeMu sync.Mutex
	closed  atomic.Bool
	done    chan struct{}

	streamsMu  sync.Mutex
	streams    map[uint32]*streamReader
	nextStream atomic.Uint32
}

type Server struct {
	baseDomain   string
	controlHost  string
	publicScheme string
	token        string
	adminToken   string
	maxLifetime  time.Duration
	logger       *log.Logger

	// Flood limits: per visitor IP per tunnel, and open streams per tunnel.
	rateLimit     float64
	rateBurst     int
	maxConcurrent int
	limiter       *ipLimiter

	// Shop token store (nil = legacy single-token mode), anonymous sandbox
	// creations per hour, and the optional compliance audit log.
	tokens         *tokenStore
	passes         *passStore
	sandboxPerHour int
	sandboxLimiter *countLimiter
	audit          *auditLogger

	mu       sync.Mutex
	tunnels  map[string]*tunnel
	sessions map[*tunnel]struct{}

	logMu    sync.Mutex
	requests []reqLog
}

func NewServer(baseDomain, controlHost, publicScheme, token string, logger *log.Logger) *Server {
	if logger == nil {
		logger = log.Default()
	}
	if controlHost == "" {
		controlHost = "control." + baseDomain
	}
	if publicScheme == "" {
		publicScheme = "https"
	}
	passes, _ := openPassStore("")
	return &Server{
		baseDomain:     strings.ToLower(baseDomain),
		controlHost:    strings.ToLower(controlHost),
		publicScheme:   publicScheme,
		token:          token,
		adminToken:     token,
		logger:         logger,
		rateLimit:      5,
		rateBurst:      10,
		maxConcurrent:  32,
		limiter:        newIPLimiter(),
		passes:         passes,
		sandboxPerHour: 5,
		sandboxLimiter: newCountLimiter(),
		tunnels:        map[string]*tunnel{},
		sessions:       map[*tunnel]struct{}{},
	}
}

func normalizeHost(h string) string {
	h = strings.TrimSpace(strings.ToLower(h))
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.TrimSuffix(h, ".")
}

func (s *Server) isControlHost(host string) bool {
	if host == s.controlHost || host == "localhost" || host == "control."+s.baseDomain {
		return true
	}
	// Direct IP access (local tests, VPS loopback and Docker gateway) is control-only.
	return net.ParseIP(host) != nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host := normalizeHost(r.Host)
	if s.isControlHost(host) {
		if r.URL.Path != "/ws" && !s.checkAdmin(r) {
			w.Header().Set("WWW-Authenticate", `Basic realm="imok control"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/ws":
			s.handleWS(w, r)
		case "/_ask":
			s.handleAsk(w, r)
		case "/requests.json":
			s.handleRequestsJSON(w, r)
		case "/api/tokens":
			s.handleTokens(w, r)
		case "/":
			s.handleInspector(w, r)
		default:
			if strings.HasPrefix(r.URL.Path, "/api/tokens/") {
				s.handleTokenByValue(w, r)
				return
			}
			http.NotFound(w, r)
		}
		return
	}

	s.mu.Lock()
	t := s.tunnels[host]
	s.mu.Unlock()
	if t == nil {
		writeOfflinePage(w, host)
		return
	}
	t.handleRequest(w, r, host)
}

// checkAdmin protects the inspector, /requests.json and /_ask. It accepts
// `Authorization: Bearer <admin token>` or HTTP Basic with the admin token as
// the password (any user name). An empty admin token leaves the control host
// open; that is only for local development.
func (s *Server) checkAdmin(r *http.Request) bool {
	want := s.adminToken
	if want == "" {
		return true
	}
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		got := strings.TrimPrefix(auth, "Bearer ")
		return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
	}
	if _, pass, ok := r.BasicAuth(); ok {
		return subtle.ConstantTimeCompare([]byte(pass), []byte(want)) == 1
	}
	return false
}

func writeOfflinePage(w http.ResponseWriter, host string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNotFound)
	fmt.Fprintf(w, `<!DOCTYPE html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>%s — no tunnel</title><style>body{background:#0a0a0f;color:#e4e4ef;font-family:system-ui,sans-serif;display:grid;place-items:center;min-height:100vh;margin:0}div{max-width:34rem;padding:2rem;text-align:center}h1{font-size:1.5rem}p{color:#9a9ab0;line-height:1.5}code{background:#1a1a26;padding:.15rem .4rem;border-radius:4px}</style></head><body><div><h1>No tunnel is online at <code>%s</code></h1><p>Start one with:</p><p><code>imok http 3000 --name yourname</code></p></div></body></html>`, host, host)
}

func (s *Server) handleAsk(w http.ResponseWriter, r *http.Request) {
	domain := normalizeHost(r.URL.Query().Get("domain"))
	if domain == "" {
		http.Error(w, "missing domain", http.StatusBadRequest)
		return
	}
	if strings.HasSuffix(domain, "."+s.baseDomain) {
		w.WriteHeader(http.StatusOK)
		return
	}
	s.mu.Lock()
	_, ok := s.tunnels[domain]
	s.mu.Unlock()
	if ok {
		w.WriteHeader(http.StatusOK)
		return
	}
	http.Error(w, "domain not allowed", http.StatusForbidden)
}

func (s *Server) handleInspector(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	io.WriteString(w, inspectorHTML)
}

type tunnelInfo struct {
	Hosts    []string  `json:"hosts"`
	Name     string    `json:"name"`
	Since    time.Time `json:"since"`
	Requests uint64    `json:"requests"`
}

func (s *Server) handleRequestsJSON(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	tunnels := make([]tunnelInfo, 0, len(s.sessions))
	for t := range s.sessions {
		tunnels = append(tunnels, tunnelInfo{Hosts: t.hosts, Name: t.name, Since: t.createdAt, Requests: t.requests.Load()})
	}
	s.mu.Unlock()
	sort.Slice(tunnels, func(i, j int) bool { return tunnels[i].Since.Before(tunnels[j].Since) })

	s.logMu.Lock()
	reqs := make([]reqLog, len(s.requests))
	copy(reqs, s.requests)
	s.logMu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]any{"tunnels": tunnels, "requests": reqs})
}

func (s *Server) addLog(e reqLog) {
	s.logMu.Lock()
	defer s.logMu.Unlock()
	s.requests = append(s.requests, e)
	if len(s.requests) > maxLogEntries {
		s.requests = s.requests[len(s.requests)-maxLogEntries:]
	}
}

func limitText(d time.Duration) string {
	if d%time.Hour == 0 {
		if n := int64(d / time.Hour); n == 1 {
			return "1 hour"
		} else {
			return fmt.Sprintf("%d hours", n)
		}
	}
	if d%time.Minute == 0 {
		if n := int64(d / time.Minute); n == 1 {
			return "1 minute"
		} else {
			return fmt.Sprintf("%d minutes", n)
		}
	}
	return d.String()
}

func validLabel(label string) bool {
	if len(label) == 0 || len(label) > 40 {
		return false
	}
	if label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for _, c := range label {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

func validDomain(d string) bool {
	if len(d) < 4 || len(d) > 253 || !strings.Contains(d, ".") {
		return false
	}
	for _, label := range strings.Split(d, ".") {
		if !validLabel(label) {
			return false
		}
	}
	return true
}

func randomName() string {
	const alphabet = "abcdefghjkmnpqrstuvwxyz23456789"
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("t%d", time.Now().UnixNano())
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

// registerGrant is the result of register authentication: who claims the
// tunnel and which limits apply.
type registerGrant struct {
	anonymous bool // sandbox: no token
	rec       *tokenRecord
	label     string // audit label: sandbox, token label, or shared
	token     string // raw token for revocation (empty for sandbox)
}

func (s *Server) authConfigured() bool { return s.tokens != nil || s.token != "" }

// authRegister checks the register token. A missing token on a protected
// server means anonymous sandbox; a bad token is always refused. A token from
// the store wins over the legacy shared --token.
func (s *Server) authRegister(rm *registerMsg) (registerGrant, error) {
	if !s.authConfigured() {
		// Nothing configured: local dev, all tunnels behave as before.
		return registerGrant{label: auditLabelShared}, nil
	}
	if rm.Token == "" {
		return registerGrant{anonymous: true, label: auditLabelSandbox}, nil
	}
	if s.tokens != nil {
		if rec := s.tokens.lookup(rm.Token); rec != nil {
			label := rec.Label
			if label == "" {
				label = "token"
			}
			return registerGrant{rec: rec, label: label, token: rm.Token}, nil
		}
	}
	if s.token != "" && subtle.ConstantTimeCompare([]byte(rm.Token), []byte(s.token)) == 1 {
		return registerGrant{label: auditLabelShared, token: rm.Token}, nil
	}
	return registerGrant{}, errors.New("invalid token")
}

func (s *Server) registerTunnel(t *tunnel, rm *registerMsg, g registerGrant) (hosts []string, primary string, err error) {
	if g.anonymous {
		if rm.Name != "" || rm.Domain != "" {
			return nil, "", errors.New("custom names need a token (set IMOK_TOKEN)")
		}
	}

	// Vanity locks for sold tokens: allowed_names / allowed_domains.
	if g.rec != nil {
		allowedNames := map[string]bool{}
		for _, n := range g.rec.AllowedNames {
			allowedNames[strings.ToLower(n)] = true
		}
		allowedDomains := map[string]bool{}
		for _, d := range g.rec.AllowedDomains {
			allowedDomains[normalizeDomain(d)] = true
		}
		restricted := len(allowedNames) > 0 || len(allowedDomains) > 0

		if len(allowedNames) > 0 {
			if rm.Name == "" {
				if len(allowedNames) != 1 {
					return nil, "", errors.New("name required for this token")
				}
				for n := range allowedNames {
					rm.Name = n
				}
			} else {
				n := normalizeHost(rm.Name)
				n = strings.TrimSuffix(n, "."+s.baseDomain)
				if !allowedNames[n] {
					return nil, "", errors.New("token not authorized for this subdomain")
				}
				rm.Name = n
			}
		}
		if len(allowedDomains) > 0 {
			if rm.Domain == "" {
				if len(allowedNames) == 0 && len(allowedDomains) == 1 {
					for d := range allowedDomains {
						rm.Domain = d
					}
				} else if len(allowedNames) == 0 {
					return nil, "", errors.New("domain required for this token")
				}
			} else {
				d := normalizeDomain(rm.Domain)
				if !allowedDomains[d] {
					return nil, "", errors.New("token not authorized for this domain")
				}
				rm.Domain = d
			}
		} else if restricted && rm.Domain != "" {
			return nil, "", errors.New("token not authorized for this domain")
		}
	}

	var wanted []string
	if !g.anonymous && rm.Domain != "" {
		d := normalizeHost(rm.Domain)
		if !validDomain(d) || d == s.baseDomain || s.isControlHost(d) {
			return nil, "", fmt.Errorf("invalid domain: %s", rm.Domain)
		}
		wanted = append(wanted, d)
	}
	if !g.anonymous && rm.Name != "" {
		n := normalizeHost(rm.Name)
		n = strings.TrimSuffix(n, "."+s.baseDomain)
		if !validLabel(n) {
			return nil, "", fmt.Errorf("invalid name: %s (use a-z, 0-9, -)", rm.Name)
		}
		if reservedNames[n] || n+"."+s.baseDomain == s.controlHost {
			return nil, "", fmt.Errorf("name is reserved: %s", n)
		}
		wanted = append(wanted, n+"."+s.baseDomain)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if len(wanted) == 0 {
		for i := 0; i < 30; i++ {
			h := randomName() + "." + s.baseDomain
			if _, taken := s.tunnels[h]; !taken {
				wanted = append(wanted, h)
				break
			}
		}
		if len(wanted) == 0 {
			return nil, "", errors.New("could not allocate a name")
		}
	}

	seen := map[string]bool{}
	for _, h := range wanted {
		if seen[h] {
			continue
		}
		seen[h] = true
		if owner, taken := s.tunnels[h]; taken && owner != t {
			return nil, "", fmt.Errorf("name in use: %s", h)
		}
	}

	for _, h := range wanted {
		s.tunnels[h] = t
		hosts = append(hosts, h)
	}
	t.sandbox = g.anonymous
	t.token = g.token
	t.tokenLabel = g.label
	s.sessions[t] = struct{}{}
	return hosts, hosts[0], nil
}

func (s *Server) unregisterTunnel(t *tunnel) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, h := range t.hosts {
		if s.tunnels[h] == t {
			delete(s.tunnels, h)
		}
	}
	delete(s.sessions, t)
}

func (t *tunnel) stats() statsMsg {
	t.recentMu.Lock()
	recent := make([]reqLog, len(t.recent))
	copy(recent, t.recent)
	t.recentMu.Unlock()
	var expiresIn int64
	if !t.expiresAt.IsZero() {
		if rem := time.Until(t.expiresAt); rem > 0 {
			expiresIn = int64((rem + time.Second - 1) / time.Second)
		}
	}
	t.policyMu.Lock()
	access, price, budget, spent, allowed, maxReqs, maxBytes, oneWay := t.access, t.price, t.budget, t.spent, t.allowed, t.maxReqs, t.maxBytes, t.oneWay
	t.policyMu.Unlock()
	if access == "" {
		access = "open"
	}
	return statsMsg{
		OneWay:      oneWay,
		Sandbox:     t.sandbox,
		Total:       t.requests.Load(),
		Active:      t.active.Load(),
		Up:          t.up.Load(),
		Down:        t.down.Load(),
		S2xx:        t.s2xx.Load(),
		S3xx:        t.s3xx.Load(),
		S4xx:        t.s4xx.Load(),
		S5xx:        t.s5xx.Load(),
		Recent:      recent,
		ExpiresIn:   expiresIn,
		Access:      access,
		Price:       price,
		Budget:      budget,
		Spent:       spent,
		Allowed:     allowed,
		MaxRequests: maxReqs,
		MaxBytes:    maxBytes,
	}
}

// setPolicy stores the owner's offer and starts the ask table. Sandbox
// tunnels get server-clamped limits instead of the client's values.
func (t *tunnel) setPolicy(p policyMsg) {
	if p.Access != "ask" {
		p.Access = "open"
	}
	if p.Price < 0 {
		p.Price = 0
	}
	if p.Budget < 0 {
		p.Budget = 0
	}
	if p.MaxBytes < 0 {
		p.MaxBytes = 0
	}
	stripeKey := strings.TrimSpace(p.StripeKey)
	currency := normalizeCurrency(p.Currency)
	if currency == "" {
		currency = "eur"
	}
	unitCents := p.UnitCents
	if unitCents <= 0 {
		unitCents = 100
	}
	s := t.server
	t.rateLimit, t.rateBurst, t.maxConcurrent = s.rateLimit, s.rateBurst, s.maxConcurrent
	if t.sandbox {
		// Anonymous tunnels are free sandboxes: no credits, hard caps.
		p.Price, p.Budget = 0, 0
		stripeKey = ""
		if p.MaxRequests == 0 || p.MaxRequests > sandboxMaxRequests {
			p.MaxRequests = sandboxMaxRequests
		}
		if p.MaxBytes == 0 || p.MaxBytes > sandboxMaxBytes {
			p.MaxBytes = sandboxMaxBytes
		}
		t.rateLimit, t.rateBurst, t.maxConcurrent = sandboxRateLimit, sandboxRateBurst, sandboxMaxConcurrent
	}
	t.policyMu.Lock()
	t.access = p.Access
	t.price = p.Price
	t.budget = p.Budget
	t.maxReqs = p.MaxRequests
	t.maxBytes = p.MaxBytes
	t.oneWay = p.OneWay
	t.stripeKey = stripeKey
	t.currency = currency
	t.unitCents = unitCents
	t.policyMu.Unlock()
}

// sessionLimit is how long this tunnel may live: the server limit for token
// tunnels, at most the token record's ceiling, and at most 15 minutes for
// anonymous sandbox tunnels.
func (s *Server) sessionLimit(t *tunnel) time.Duration {
	limit := s.maxLifetime
	if t.sandbox && (limit == 0 || limit > sandboxLifetime) {
		limit = sandboxLifetime
	}
	if t.lifetimeCeiling > 0 && (limit == 0 || t.lifetimeCeiling < limit) {
		limit = t.lifetimeCeiling
	}
	return limit
}

// applyGrant enforces a token record's policy locks and ceilings on the
// tunnel: force_one_way / force_approve cannot be overridden by the client,
// and max_requests / max_bytes may only lower what the client asked for.
func (t *tunnel) applyGrant(rec *tokenRecord) {
	if rec == nil {
		return
	}
	t.policyMu.Lock()
	defer t.policyMu.Unlock()
	if rec.ForceOneWay {
		t.oneWay = true
	}
	if rec.ForceApprove {
		t.access = "ask"
	}
	if rec.MaxRequests > 0 && (t.maxReqs == 0 || t.maxReqs > rec.MaxRequests) {
		t.maxReqs = rec.MaxRequests
	}
	if rec.MaxBytes > 0 && (t.maxBytes == 0 || t.maxBytes > rec.MaxBytes) {
		t.maxBytes = rec.MaxBytes
	}
	// A token record's Stripe settings take precedence over the client's.
	if rec.StripeKey != "" {
		t.stripeKey = rec.StripeKey
		if c := normalizeCurrency(rec.StripeCurrency); c != "" {
			t.currency = c
		}
		if rec.UnitAmountCents > 0 {
			t.unitCents = rec.UnitAmountCents
		}
	}
}

// oneWay reports whether the tunnel discards everything the local app sends
// back (one-way data diode mode).
func (t *tunnel) isOneWay() bool {
	t.policyMu.Lock()
	defer t.policyMu.Unlock()
	return t.oneWay
}

// askOwner sends one pending request to the client and waits for the owner's
// answer. It returns (0, "", "") when the request may go on, or an HTTP status,
// a message for the visitor and the audit decision. An empty decision with
// status 0 means the tunnel was already open (allow-all), no ask was made.
func (t *tunnel) askOwner(ctx context.Context, r *http.Request) (int, string, string) {
	id := t.askSeq.Add(1)
	ip := clientIP(r)
	t.policyMu.Lock()
	if t.access != "ask" {
		// The owner pressed allow-all: this request goes through.
		t.policyMu.Unlock()
		return 0, "", ""
	}
	ch := make(chan decisionMsg, 1)
	if t.tasks == nil {
		t.tasks = map[uint64]chan decisionMsg{}
	}
	t.tasks[id] = ch
	price := t.price
	t.policyMu.Unlock()

	payload, _ := json.Marshal(askMsg{ID: id, Method: r.Method, Path: r.URL.RequestURI(), IP: ip, Price: price})
	if err := t.send(ctx, frameAsk, 0, payload); err != nil {
		t.dropAsk(id)
		return http.StatusBadGateway, "tunnel offline", auditDecisionDeny
	}
	timer := time.NewTimer(askTimeout)
	defer timer.Stop()
	select {
	case dec := <-ch:
		if !dec.Allow {
			return http.StatusForbidden, "access denied by the owner", auditDecisionDeny
		}
		return 0, "", auditDecisionAllow
	case <-timer.C:
		t.dropAsk(id)
		t.notifyAskDone(id, "timeout")
		return http.StatusForbidden, "access request timed out: the owner did not answer", auditDecisionTime
	case <-r.Context().Done():
		t.dropAsk(id)
		return http.StatusRequestTimeout, "client went away", auditDecisionDeny
	case <-t.done:
		t.dropAsk(id)
		return http.StatusBadGateway, "tunnel closed", auditDecisionDeny
	}
}

func (t *tunnel) dropAsk(id uint64) {
	t.policyMu.Lock()
	delete(t.tasks, id)
	t.policyMu.Unlock()
}

func (t *tunnel) notifyAskDone(id uint64, result string) {
	payload, _ := json.Marshal(askDoneMsg{ID: id, Result: result})
	t.send(context.Background(), frameAskDone, 0, payload)
}

// resolveAsk applies the owner's answer. Allow-all opens the tunnel for the
// rest of the session and wakes every waiter.
func (t *tunnel) resolveAsk(dm decisionMsg) {
	t.policyMu.Lock()
	ch := t.tasks[dm.ID]
	if ch == nil {
		t.policyMu.Unlock()
		return
	}
	delete(t.tasks, dm.ID)
	result := "denied"
	if dm.Allow {
		result = "approved"
	}
	var others []uint64
	if dm.Allow && dm.Always {
		result = "allowed-all"
		t.access = "open"
		for id, c := range t.tasks {
			c <- decisionMsg{ID: id, Allow: true}
			delete(t.tasks, id)
			others = append(others, id)
		}
	}
	t.policyMu.Unlock()
	select {
	case ch <- dm:
	default:
	}
	t.notifyAskDone(dm.ID, result)
	for _, id := range others {
		t.notifyAskDone(id, "allowed-all")
	}
}

// admit applies the tunnel offer to one visitor request. It returns
// (0, "", decision) when the request may go on; then it has charged the price
// and counted the request. Otherwise it returns the HTTP status, the message
// for the visitor and the audit decision.
func (t *tunnel) admit(ctx context.Context, r *http.Request, entry *reqLog) (int, string, string) {
	pass := passFromRequest(r)
	host := entry.Host
	t.policyMu.Lock()
	askMode := t.access == "ask"
	status, msg, decision := t.checkLocked()
	if status == 0 && t.stripeKey != "" && t.price > 0 {
		if !t.server.passes.hasCredits(host, pass, t.price) {
			status, msg, decision = http.StatusPaymentRequired, paywallMsg, auditDecisionFunds
		}
	}
	t.policyMu.Unlock()
	if status != 0 {
		// Do not bother the owner with a request that cannot be paid or served.
		return status, msg, decision
	}
	decision = auditDecisionOpen
	if askMode {
		status, msg, d := t.askOwner(ctx, r)
		if status != 0 {
			return status, msg, d
		}
		if d != "" {
			decision = d
		}
	}
	t.policyMu.Lock()
	defer t.policyMu.Unlock()
	if status, msg, d := t.checkLocked(); status != 0 {
		return status, msg, d
	}
	paywalled := t.stripeKey != "" && t.price > 0
	if paywalled {
		ok, err := t.server.passes.deduct(host, pass, t.price)
		if err != nil {
			t.server.logger.Printf("pass deduction failed for %s: %v", host, err)
			return http.StatusInternalServerError, "could not save pass", auditDecisionDeny
		}
		if !ok {
			return http.StatusPaymentRequired, paywallMsg, auditDecisionFunds
		}
	}
	t.allowed++
	t.spent += t.price
	entry.Cost = t.price
	return 0, "", decision
}

// refundFailedRequest returns the charged credits to the visitor's pass when
// a two-way request on a Stripe-paywalled tunnel fails before the local app
// delivers an answer (offline, timeout, tunnel error or a 5xx response).
// One-way diode requests keep the charge: the 202 was accepted at the edge.
func (t *tunnel) refundFailedRequest(host string, pass string, entry *reqLog) {
	if entry.Cost <= 0 || pass == "" || t.isOneWay() {
		return
	}
	info := t.payInfo()
	if info.key == "" || info.price <= 0 {
		return
	}
	amount := entry.Cost
	if err := t.server.passes.refund(host, pass, amount); err != nil {
		t.server.logger.Printf("pass refund failed for %s: %v", host, err)
		return
	}
	t.policyMu.Lock()
	if t.spent >= amount {
		t.spent -= amount
	} else {
		t.spent = 0
	}
	t.policyMu.Unlock()
	entry.Cost = 0
}

// ---- Stripe paywall: visitor passes, 402 page and /_imok routes ----

const (
	passPrefix = "imok_pass_"
	// paywallMsg is the sentinel message admit returns for a missing or
	// empty visitor pass, so handleRequest can render the 402 paywall.
	paywallMsg = "payment_required"
)

// passFromRequest reads a visitor pass from `Authorization: Bearer
// imok_pass_...` or the imok_pass cookie. It returns "" when none is present.
func passFromRequest(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		if p := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer ")); strings.HasPrefix(p, passPrefix) {
			return p
		}
	}
	if c, err := r.Cookie("imok_pass"); err == nil && strings.HasPrefix(c.Value, passPrefix) {
		return c.Value
	}
	return ""
}

// newPass mints imok_pass_<24 random bytes as hex>.
func newPass() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return passPrefix + hex.EncodeToString(b), nil
}

// wantsJSON reports whether the visitor asked for the JSON form of the
// paywall (API callers and agents) instead of the HTML page.
type payInfo struct {
	key      string
	currency string
	unit     int
	price    int64
	budget   int64
}

func (t *tunnel) payInfo() payInfo {
	t.policyMu.Lock()
	defer t.policyMu.Unlock()
	return payInfo{key: t.stripeKey, currency: t.currency, unit: t.unitCents, price: t.price, budget: t.budget}
}

func (t *tunnel) paywallConfigured() bool {
	t.policyMu.Lock()
	defer t.policyMu.Unlock()
	return t.stripeKey != ""
}

func wantsJSON(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "application/json") || strings.EqualFold(r.Header.Get("X-Imok-Format"), "json")
}

// servePaywall writes the 402 edge paywall: JSON for API callers, a dark HTML
// page with a Pay with Stripe button for browsers.
func (t *tunnel) servePaywall(w http.ResponseWriter, r *http.Request, host string, entry *reqLog, start time.Time, decision string) {
	info := t.payInfo()
	payURL := t.server.publicScheme + "://" + host + "/_imok/pay"
	var body []byte
	if wantsJSON(r) {
		w.Header().Set("Content-Type", "application/json")
		body = []byte(fmt.Sprintf("{\"error\":\"payment_required\",\"price\":%d,\"pay_url\":%q}\n", info.price, payURL))
	} else {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		e := html.EscapeString
		body = []byte(paywallHTML(e(host), e(payURL), info.price, formatPrice(info.price, info.unit, info.currency)))
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("WWW-Authenticate", `Bearer realm="imok pass"`)
	w.WriteHeader(http.StatusPaymentRequired)
	_, _ = w.Write(body)
	t.finishLog(*entry, start, http.StatusPaymentRequired, int64(len(body)))
	t.auditRequest(r, host, auditRequestDeny, http.StatusPaymentRequired, decision, 0, 0, int64(len(body)))
}

// formatPrice renders "2 credits = EUR 1.00" from credits, unit cents and code.
func formatPrice(credits int64, unitCents int, currency string) string {
	cur := strings.ToUpper(currency)
	if cur == "" {
		cur = "EUR"
	}
	cents := credits * int64(unitCents)
	return fmt.Sprintf("%s %d.%02d", cur, cents/100, cents%100)
}

func paywallHTML(host, payURL string, price int64, money string) string {
	return `<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>402 Payment Required — ` + host + `</title><style>body{background:#0a0a0f;color:#e4e4ef;font-family:system-ui,sans-serif;display:grid;place-items:center;min-height:100vh;margin:0}main{max-width:34rem;padding:2rem;text-align:center}h1{font-size:1.5rem;margin:0 0 .5rem}.host{color:#9a9ab0;font-family:ui-monospace,Menlo,monospace}.price{background:#161622;border:1px solid #262636;border-radius:10px;padding:1rem;margin:1.25rem 0}.price b{font-size:1.25rem}a.btn{display:inline-block;background:#635bff;color:#fff;text-decoration:none;font-weight:600;padding:.8rem 1.4rem;border-radius:8px}a.btn:hover{background:#7a73ff}p{color:#9a9ab0;line-height:1.5;font-size:.9rem}code{background:#1a1a26;padding:.15rem .4rem;border-radius:4px}</style></head><body><main><h1>402 Payment Required</h1><p class="host">` + host + `</p><div class="price">One request costs <b>` + itoa(price) + ` credits</b><br><span>~ ` + money + `</span></div><a class="btn" href="` + payURL + `">Pay with Stripe</a><p>After payment you get a visitor pass. API callers get JSON with <code>Accept: application/json</code>.</p></main></body></html>`
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// handlePayRoute dispatches GET /_imok/pay and GET /_imok/unlock on a tunnel
// host that has a Stripe key configured.
func (t *tunnel) handlePayRoute(w http.ResponseWriter, r *http.Request, host string, entry *reqLog, start time.Time) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		t.deny(w, r, host, entry, start, http.StatusMethodNotAllowed, "method not allowed", auditDecisionDeny)
		return
	}
	switch r.URL.Path {
	case "/_imok/pay":
		t.handlePay(w, r, host, entry, start)
	case "/_imok/unlock":
		t.handleUnlock(w, r, host, entry, start)
	}
}

// handlePay creates a Stripe Checkout Session for a credit pack and redirects
// the visitor to Stripe (303 See Other).
func (t *tunnel) handlePay(w http.ResponseWriter, r *http.Request, host string, entry *reqLog, start time.Time) {
	info := t.payInfo()
	if info.key == "" || info.price <= 0 {
		t.deny(w, r, host, entry, start, http.StatusBadRequest, "this tunnel has no paywall", auditDecisionDeny)
		return
	}
	pack := info.price * 10
	if info.budget > pack {
		pack = info.budget
	}
	base := t.server.publicScheme + "://" + host
	success := base + "/_imok/unlock?session_id={CHECKOUT_SESSION_ID}"
	cancel := base + "/"
	checkoutURL, _, err := createCheckoutSession(info.key, success, cancel, host, info.currency, int(pack), info.unit)
	if err != nil {
		t.server.logger.Printf("stripe checkout failed for %s: %v", host, err)
		t.deny(w, r, host, entry, start, http.StatusBadGateway, "payment provider error, try again soon", auditDecisionDeny)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", checkoutURL)
	w.WriteHeader(http.StatusSeeOther)
	t.finishLog(*entry, start, http.StatusSeeOther, 0)
	t.auditRequest(r, host, auditRequestAllow, http.StatusSeeOther, auditDecisionOpen, 0, 0, 0)
}

// handleUnlock verifies a paid Stripe Checkout Session, mints a visitor pass,
// sets the imok_pass cookie and returns the pass token. A session id can be
// redeemed only once.
func (t *tunnel) handleUnlock(w http.ResponseWriter, r *http.Request, host string, entry *reqLog, start time.Time) {
	sid := strings.TrimSpace(r.URL.Query().Get("session_id"))
	if sid == "" {
		t.deny(w, r, host, entry, start, http.StatusBadRequest, "missing session_id", auditDecisionDeny)
		return
	}
	info := t.payInfo()
	if info.key == "" {
		t.deny(w, r, host, entry, start, http.StatusBadRequest, "this tunnel has no paywall", auditDecisionDeny)
		return
	}
	if t.server.passes.sessionRedeemed(sid) {
		t.deny(w, r, host, entry, start, http.StatusConflict, "this checkout session was already redeemed", auditDecisionDeny)
		return
	}
	paid, credits, err := verifyCheckoutSession(info.key, sid)
	if err != nil {
		t.server.logger.Printf("stripe verify failed for %s: %v", host, err)
		t.deny(w, r, host, entry, start, http.StatusBadGateway, "payment provider error, try again soon", auditDecisionDeny)
		return
	}
	if !paid {
		t.deny(w, r, host, entry, start, http.StatusPaymentRequired, "payment not completed yet, pay first: /_imok/pay", auditDecisionFunds)
		return
	}
	pass, err := newPass()
	if err != nil {
		t.deny(w, r, host, entry, start, http.StatusInternalServerError, "could not create pass", auditDecisionDeny)
		return
	}
	ok, err := t.server.passes.redeem(host, sid, pass, int64(credits))
	if err != nil {
		t.server.logger.Printf("pass save failed for %s: %v", host, err)
		t.deny(w, r, host, entry, start, http.StatusInternalServerError, "could not save pass", auditDecisionDeny)
		return
	}
	if !ok {
		t.deny(w, r, host, entry, start, http.StatusConflict, "this checkout session was already redeemed", auditDecisionDeny)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     "imok_pass",
		Value:    pass,
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   86400,
	})
	w.Header().Set("Cache-Control", "no-store")
	var body []byte
	if wantsJSON(r) {
		w.Header().Set("Content-Type", "application/json")
		body = []byte(fmt.Sprintf("{\"pass\":%q,\"credits\":%d,\"price\":%d}\n", pass, credits, info.price))
	} else {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		e := html.EscapeString
		body = []byte(unlockHTML(e(host), e(pass), credits, info.price))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	t.finishLog(*entry, start, http.StatusOK, int64(len(body)))
	t.auditRequest(r, host, auditRequestAllow, http.StatusOK, auditDecisionOpen, 0, 0, int64(len(body)))
}

func unlockHTML(host, pass string, credits int, price int64) string {
	return `<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Pass unlocked — ` + host + `</title><style>body{background:#0a0a0f;color:#e4e4ef;font-family:system-ui,sans-serif;display:grid;place-items:center;min-height:100vh;margin:0}main{max-width:38rem;padding:2rem;text-align:center}h1{font-size:1.5rem;margin:0 0 .5rem}.host{color:#9a9ab0;font-family:ui-monospace,Menlo,monospace}.box{background:#161622;border:1px solid #262636;border-radius:10px;padding:1rem;margin:1.25rem 0;text-align:left;word-break:break-all}code{background:#1a1a26;padding:.15rem .4rem;border-radius:4px;font-family:ui-monospace,Menlo,monospace}p{color:#9a9ab0;line-height:1.5;font-size:.9rem}</style></head><body><main><h1>Payment received</h1><p class="host">` + host + `</p><div class="box"><b>Your pass (` + itoa(int64(credits)) + ` credits, ` + itoa(price) + ` per request)</b><br><br><code>` + pass + `</code></div><p>Your browser is now unlocked with the <code>imok_pass</code> cookie.</p><p>API callers: send <code>Authorization: Bearer ` + pass + `</code> or the cookie <code>imok_pass=` + pass + `</code>.</p></main></body></html>`
}

// checkLocked returns a refusal when the budget or a cap is used up. Caller
// holds policyMu.
func (t *tunnel) checkLocked() (int, string, string) {
	if t.maxReqs > 0 && t.allowed >= t.maxReqs {
		return http.StatusTooManyRequests, fmt.Sprintf("request limit reached: this tunnel sells %d requests", t.maxReqs), auditDecisionRate
	}
	if t.maxBytes > 0 && t.down.Load() >= t.maxBytes {
		return http.StatusTooManyRequests, fmt.Sprintf("traffic limit reached: %s of %s used", fmtBytes(t.down.Load()), fmtBytes(t.maxBytes)), auditDecisionRate
	}
	// With a Stripe paywall each visitor pass carries its own credits, so the
	// tunnel budget only sizes the credit pack; it does not cap total sales.
	if t.budget > 0 && !(t.stripeKey != "" && t.price > 0) && t.spent+t.price > t.budget {
		return http.StatusPaymentRequired, fmt.Sprintf("payment required: %d credits left, this request costs %d credits", t.budget-t.spent, t.price), auditDecisionFunds
	}
	return 0, "", ""
}

// auditRequest appends one compliance event for a visitor request.
func (t *tunnel) auditRequest(r *http.Request, host, event string, status int, decision string, cost, bytesIn, bytesOut int64) {
	a := t.server.audit
	if a == nil {
		return
	}
	a.log(auditEvent{
		Event:      event,
		TunnelHost: host,
		TokenLabel: t.tokenLabel,
		VisitorIP:  clientIP(r),
		Method:     r.Method,
		Path:       r.URL.RequestURI(),
		Status:     status,
		OneWay:     t.isOneWay(),
		Decision:   decision,
		Cost:       cost,
		BytesIn:    bytesIn,
		BytesOut:   bytesOut,
	})
}

// deny logs, refuses and audits one visitor request.
func (t *tunnel) deny(w http.ResponseWriter, r *http.Request, host string, entry *reqLog, start time.Time, status int, msg, decision string) {
	t.finishLog(*entry, start, status, 0)
	writeRefusal(w, status, msg)
	t.auditRequest(r, host, auditRequestDeny, status, decision, 0, 0, 0)
}

// sandboxAllow takes one anonymous sandbox creation slot for ip. It reports
// false when the hourly per-IP limit (--sandbox-per-hour) is used up.
func (s *Server) sandboxAllow(ip string) bool {
	_, ok := s.sandboxLimiter.allow(ip, s.sandboxPerHour, time.Hour)
	return ok
}

// writeRefusal answers a visitor whose request the policy did not admit.
func writeRefusal(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	io.WriteString(w, msg+"\n")
}

func (t *tunnel) send(ctx context.Context, typ byte, stream uint32, payload []byte) error {
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	if t.closed.Load() {
		return errors.New("tunnel closed")
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return t.conn.Write(cctx, websocket.MessageBinary, encodeFrame(typ, stream, payload))
}

func (t *tunnel) sendData(stream uint32, data []byte) error {
	for len(data) > 0 {
		n := len(data)
		if n > maxChunkSize {
			n = maxChunkSize
		}
		if err := t.send(context.Background(), frameData, stream, data[:n]); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

func (t *tunnel) closeAll() {
	if !t.closed.CompareAndSwap(false, true) {
		return
	}
	close(t.done)
	t.streamsMu.Lock()
	for _, sr := range t.streams {
		sr.close()
	}
	t.streams = map[uint32]*streamReader{}
	t.streamsMu.Unlock()
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		s.logger.Printf("ws accept: %v", err)
		return
	}
	conn.SetReadLimit(1 << 20)

	t := &tunnel{
		server:    s,
		conn:      conn,
		createdAt: time.Now(),
		done:      make(chan struct{}),
		streams:   map[uint32]*streamReader{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	registered := false
	defer func() {
		conn.CloseNow()
		t.closeAll()
		if registered {
			host := ""
			if len(t.hosts) > 0 {
				host = t.hosts[0]
			}
			s.audit.log(auditEvent{Event: auditTunnelClose, TunnelHost: host, TokenLabel: t.tokenLabel, OneWay: t.isOneWay(), Decision: auditDecisionOpen})
			s.unregisterTunnel(t)
			s.logger.Printf("tunnel closed: %s", strings.Join(t.hosts, ", "))
		}
	}()

	go func() {
		ticker := time.NewTicker(25 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				pctx, pcancel := context.WithTimeout(ctx, 10*time.Second)
				err := conn.Ping(pctx)
				pcancel()
				if err != nil {
					cancel()
					conn.CloseNow()
					return
				}
			}
		}
	}()

	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if typ != websocket.MessageBinary || len(data) < 5 {
			continue
		}
		ftype := data[0]
		sid := binary.BigEndian.Uint32(data[1:5])
		payload := data[5:]

		switch ftype {
		case frameRegister:
			if registered {
				continue
			}
			var rm registerMsg
			if err := json.Unmarshal(payload, &rm); err != nil {
				t.send(context.Background(), frameError, 0, []byte("bad register message"))
				continue
			}
			g, err := s.authRegister(&rm)
			if err != nil {
				t.send(context.Background(), frameError, 0, []byte(err.Error()))
				conn.Close(websocket.StatusPolicyViolation, "register failed")
				return
			}
			if g.anonymous && !s.sandboxAllow(clientIP(r)) {
				t.send(context.Background(), frameError, 0, []byte("sandbox rate limit exceeded: set IMOK_TOKEN for unlimited tunnels"))
				conn.Close(websocket.StatusPolicyViolation, "sandbox rate limit exceeded")
				return
			}
			hosts, primary, err := s.registerTunnel(t, &rm, g)
			if err != nil {
				t.send(context.Background(), frameError, 0, []byte(err.Error()))
				conn.Close(websocket.StatusPolicyViolation, "register failed")
				return
			}
			t.hosts = hosts
			if rm.Name != "" {
				t.name = rm.Name
			} else {
				t.name = strings.SplitN(primary, ".", 2)[0]
			}
			t.setPolicy(rm.Policy)
			t.applyGrant(g.rec)
			t.lifetimeCeiling = g.rec.tokenLifetime()
			registered = true
			limit := s.sessionLimit(t)
			var expiresIn int64
			if limit > 0 {
				t.expiresAt = time.Now().Add(limit)
				expiresIn = int64((limit + time.Second - 1) / time.Second)
			}
			acc, _ := json.Marshal(acceptedMsg{Host: primary, URL: s.publicScheme + "://" + primary, Hosts: hosts, Sandbox: t.sandbox, ExpiresIn: expiresIn})
			if err := t.send(context.Background(), frameAccepted, 0, acc); err != nil {
				return
			}
			s.logger.Printf("tunnel open: %s (sandbox=%v, label=%q)", strings.Join(hosts, ", "), t.sandbox, g.label)
			s.audit.log(auditEvent{Event: auditTunnelOpen, TunnelHost: primary, TokenLabel: g.label, OneWay: t.isOneWay(), Decision: auditDecisionOpen})
			if limit > 0 {
				go func() {
					timer := time.NewTimer(limit)
					defer timer.Stop()
					select {
					case <-ctx.Done():
						return
					case <-t.done:
						return
					case <-timer.C:
					}
					msg := "session limit reached: free plan is limited to " + limitText(limit)
					if t.sandbox {
						msg = "session limit reached: sandbox is limited to " + limitText(limit) + " (set IMOK_TOKEN for longer tunnels)"
					}
					t.send(context.Background(), frameError, 0, []byte(msg))
					conn.Close(websocket.StatusPolicyViolation, "session limit reached")
				}()
			}

		case frameData:
			dbg("server: data stream %d (%d bytes)", sid, len(payload))
			t.streamsMu.Lock()
			sr := t.streams[sid]
			t.streamsMu.Unlock()
			if sr != nil {
				sr.push(append([]byte(nil), payload...))
			} else {
				dbg("server: data for unknown stream %d", sid)
			}

		case frameClose:
			t.streamsMu.Lock()
			sr := t.streams[sid]
			t.streamsMu.Unlock()
			if sr != nil {
				sr.close()
			}

		case frameStatsReq:
			if !registered {
				continue
			}
			if payload, err := json.Marshal(t.stats()); err == nil {
				t.send(context.Background(), frameStats, 0, payload)
			}

		case frameDecision:
			if !registered {
				continue
			}
			var dm decisionMsg
			if err := json.Unmarshal(payload, &dm); err == nil {
				t.resolveAsk(dm)
			}
		}
	}
}

func removeHopHeaders(h http.Header) {
	if c := h.Get("Connection"); c != "" {
		for _, f := range strings.Split(c, ",") {
			if f = strings.TrimSpace(f); f != "" {
				h.Del(f)
			}
		}
		h.Del("Connection")
	}
	for _, k := range []string{"Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"} {
		h.Del(k)
	}
}

type flushWriter struct {
	w  io.Writer
	fl http.Flusher
}

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if f.fl != nil {
		f.fl.Flush()
	}
	return n, err
}

func (t *tunnel) handleRequest(w http.ResponseWriter, r *http.Request, host string) {
	start := time.Now()
	method, path := r.Method, r.URL.RequestURI()
	t.active.Add(1)
	defer t.active.Add(-1)

	entry := reqLog{Time: start, Host: host, Method: method, Path: path}

	// Flood guards: concurrent streams per tunnel, then rate per visitor IP.
	// They run before the reserved Stripe edge routes too, so /_imok/pay and
	// /_imok/unlock cannot be used to hammer Stripe without limit.
	if t.maxConcurrent > 0 && int(t.active.Load()) > t.maxConcurrent {
		t.deny(w, r, host, &entry, start, http.StatusTooManyRequests, fmt.Sprintf("too many concurrent requests: this tunnel allows %d at once", t.maxConcurrent), auditDecisionRate)
		return
	}
	if !t.server.limiter.allow(host+"|"+clientIP(r), t.rateLimit, t.rateBurst) {
		t.deny(w, r, host, &entry, start, http.StatusTooManyRequests, "rate limit exceeded, try again soon", auditDecisionRate)
		return
	}

	// Reserved Stripe edge routes: these never reach the local app and do not
	// count against caps, budget or visitor passes.
	if (r.URL.Path == "/_imok/pay" || r.URL.Path == "/_imok/unlock") && t.paywallConfigured() {
		t.handlePayRoute(w, r, host, &entry, start)
		return
	}

	status, msg, decision := t.admit(r.Context(), r, &entry)
	if status != 0 {
		if status == http.StatusPaymentRequired && msg == paywallMsg {
			t.servePaywall(w, r, host, &entry, start, decision)
			return
		}
		t.deny(w, r, host, &entry, start, status, msg, decision)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		t.deny(w, r, host, &entry, start, http.StatusBadRequest, "failed to read request body", auditDecisionDeny)
		return
	}
	if len(body) > maxBodyBytes {
		t.deny(w, r, host, &entry, start, http.StatusRequestEntityTooLarge, "request body too large", auditDecisionRate)
		return
	}
	bytesIn := int64(len(body))
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = bytesIn

	origHost := r.Host
	proto := r.Header.Get("X-Forwarded-Proto")
	if proto == "" {
		proto = t.server.publicScheme
	}
	removeHopHeaders(r.Header)
	r.Header.Set("X-Forwarded-Host", origHost)
	r.Header.Set("X-Forwarded-Proto", proto)
	if ip, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		if prev := r.Header.Get("X-Forwarded-For"); prev != "" {
			r.Header.Set("X-Forwarded-For", prev+", "+ip)
		} else {
			r.Header.Set("X-Forwarded-For", ip)
		}
	}
	r.Header.Set("Connection", "close")
	r.Close = true
	r.RequestURI = ""

	var reqBuf bytes.Buffer
	if err := r.Write(&reqBuf); err != nil {
		t.deny(w, r, host, &entry, start, http.StatusBadRequest, "bad request", auditDecisionDeny)
		return
	}

	id := t.nextStream.Add(1)
	sr := newStreamReader()
	t.streamsMu.Lock()
	t.streams[id] = sr
	t.streamsMu.Unlock()

	oneWay := t.isOneWay()
	diode := false // one-way path did its own cleanup
	cleanup := func(sendClose bool) {
		t.streamsMu.Lock()
		delete(t.streams, id)
		t.streamsMu.Unlock()
		sr.close()
		if sendClose {
			t.send(context.Background(), frameClose, id, nil)
		}
	}
	defer func() {
		if !diode {
			cleanup(true)
		}
	}()

	t.up.Add(int64(reqBuf.Len()))
	dbg("server: request %s %s host=%s stream=%d reqbytes=%d", method, path, host, id, reqBuf.Len())
	if err := t.send(r.Context(), frameNew, id, nil); err != nil {
		t.refundFailedRequest(host, passFromRequest(r), &entry)
		t.deny(w, r, host, &entry, start, http.StatusBadGateway, "tunnel offline", auditDecisionDeny)
		return
	}
	if err := t.sendData(id, reqBuf.Bytes()); err != nil {
		t.refundFailedRequest(host, passFromRequest(r), &entry)
		t.deny(w, r, host, &entry, start, http.StatusBadGateway, "tunnel write failed", auditDecisionDeny)
		return
	}
	dbg("server: sent request for stream %d, reading response", id)

	if oneWay {
		// One-way data diode: the visitor gets 202 at once, and nothing the
		// local app sends back can leave the host. The stream entry is removed
		// first, so incoming data frames for it are dropped (see handleWS).
		diode = true
		t.streamsMu.Lock()
		delete(t.streams, id)
		t.streamsMu.Unlock()
		// Request bytes crossed the tunnel; count them toward the byte cap
		// because no response bytes will ever be counted.
		t.down.Add(int64(reqBuf.Len()))
		respBody := fmt.Sprintf("{\"status\":\"accepted\",\"stream_id\":%d}\n", id)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if entry.Cost > 0 {
			w.Header().Set("X-Imok-Cost", strconv.FormatInt(entry.Cost, 10))
		}
		w.WriteHeader(http.StatusAccepted)
		io.WriteString(w, respBody)
		t.finishLog(entry, start, http.StatusAccepted, int64(len(respBody)))
		t.auditRequest(r, host, auditRequestAllow, http.StatusAccepted, decision, entry.Cost, bytesIn, int64(len(respBody)))
		if entry.Cost > 0 {
			t.auditRequest(r, host, auditRequestMeter, http.StatusAccepted, decision, entry.Cost, bytesIn, int64(len(respBody)))
		}
		go func() {
			timer := time.NewTimer(oneWayStreamTTL)
			defer timer.Stop()
			select {
			case <-sr.done: // the client closed the stream
			case <-timer.C:
			case <-t.done:
			}
			cleanup(true)
		}()
		return
	}

	resp, err := http.ReadResponse(bufio.NewReader(sr), r)
	if err != nil {
		dbg("server: read response failed for stream %d: %v", id, err)
		t.refundFailedRequest(host, passFromRequest(r), &entry)
		t.finishLog(entry, start, http.StatusBadGateway, 0)
		http.Error(w, "tunnel error: "+err.Error(), http.StatusBadGateway)
		t.auditRequest(r, host, auditRequestDeny, http.StatusBadGateway, auditDecisionDeny, entry.Cost, bytesIn, 0)
		return
	}
	defer resp.Body.Close()

	// A 5xx answer from the local app means the visitor did not get service:
	// refund the pass credits (two-way Stripe paywall only).
	if resp.StatusCode >= 500 {
		t.refundFailedRequest(host, passFromRequest(r), &entry)
	}

	removeHopHeaders(resp.Header)
	for k, vv := range resp.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	if entry.Cost > 0 {
		w.Header().Set("X-Imok-Cost", strconv.FormatInt(entry.Cost, 10))
	}
	w.WriteHeader(resp.StatusCode)
	fl, _ := w.(http.Flusher)
	n, _ := io.Copy(flushWriter{w: w, fl: fl}, resp.Body)
	t.down.Add(n)
	t.finishLog(entry, start, resp.StatusCode, n)
	t.auditRequest(r, host, auditRequestAllow, resp.StatusCode, decision, entry.Cost, bytesIn, n)
	if entry.Cost > 0 {
		t.auditRequest(r, host, auditRequestMeter, resp.StatusCode, decision, entry.Cost, bytesIn, n)
	}
}

func (t *tunnel) finishLog(e reqLog, start time.Time, status int, n int64) {
	e.Status = status
	e.Bytes = n
	e.Ms = time.Since(start).Milliseconds()
	switch {
	case status >= 500:
		t.s5xx.Add(1)
	case status >= 400:
		t.s4xx.Add(1)
	case status >= 300:
		t.s3xx.Add(1)
	case status >= 200:
		t.s2xx.Add(1)
	}
	t.recentMu.Lock()
	t.recent = append(t.recent, e)
	if len(t.recent) > maxRecentPerTun {
		t.recent = t.recent[len(t.recent)-maxRecentPerTun:]
	}
	t.recentMu.Unlock()
	t.requests.Add(1)
	t.server.addLog(e)
}

const inspectorHTML = `<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>imok tunnel inspector</title>
<style>
body{background:#0a0a0f;color:#e4e4ef;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;margin:0;padding:24px}
h1{font-size:18px;margin:0 0 4px}h2{font-size:13px;color:#9a9ab0;margin:24px 0 8px;text-transform:uppercase;letter-spacing:.08em}
.sub{color:#6b6b80;font-size:12px;margin-bottom:16px}
table{border-collapse:collapse;width:100%;font-size:12px}
th,td{text-align:left;padding:6px 10px;border-bottom:1px solid #1e1e2a;white-space:nowrap}
th{color:#8f8fa8;font-weight:500}td.path{white-space:normal;word-break:break-all;color:#c9c9dc}
.ok{color:#22c55e}.err{color:#ef4444}.muted{color:#6b6b80}.badge{background:#1a1a26;border:1px solid #2a2a3a;border-radius:999px;padding:2px 8px;font-size:11px;color:#9a9ab0}
</style></head><body>
<h1>imok tunnel</h1><div class="sub">live tunnels and recent requests · refreshes every 2s</div>
<h2>Tunnels</h2>
<table><thead><tr><th>Hostname</th><th>Name</th><th>Since</th><th>Requests</th></tr></thead><tbody id="tunnels"></tbody></table>
<h2>Requests</h2>
<table><thead><tr><th>Time</th><th>Host</th><th>Method</th><th>Path</th><th>Status</th><th>Bytes</th><th>ms</th></tr></thead><tbody id="requests"></tbody></table>
<script>
const esc = s => String(s);
function row(cells, cls) {
  const tr = document.createElement('tr');
  for (const [text, c] of cells) {
    const td = document.createElement('td');
    td.textContent = text;
    if (c) td.className = c;
    tr.appendChild(td);
  }
  if (cls) tr.className = cls;
  return tr;
}
async function tick() {
  try {
    const r = await fetch('/requests.json');
    const d = await r.json();
    const tb = document.getElementById('tunnels');
    tb.replaceChildren();
    if (!d.tunnels.length) tb.appendChild(row([['no tunnel online', 'muted']]));
    for (const t of d.tunnels) {
      tb.appendChild(row([[t.hosts.join(', ') + ' ', 'path'], [t.name || 'random', ''], [new Date(t.since).toLocaleTimeString(), ''], [String(t.requests), '']]));
    }
    const rb = document.getElementById('requests');
    rb.replaceChildren();
    if (!d.requests.length) rb.appendChild(row([['no requests yet', 'muted']]));
    for (const q of d.requests.slice().reverse()) {
      rb.appendChild(row([[new Date(q.time).toLocaleTimeString(), ''], [q.host, ''], [q.method, ''], [q.path, 'path'], [String(q.status), q.status >= 400 ? 'err' : 'ok'], [String(q.bytes), ''], [String(q.ms), '']]));
    }
  } catch (e) {}
}
tick(); setInterval(tick, 2000);
</script></body></html>
`
