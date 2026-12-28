package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// ---- test helpers ----

func newTestServer(t *testing.T, configure func(*Server)) (*Server, *httptest.Server) {
	t.Helper()
	srv := NewServer("botarena.fun", "control.botarena.fun", "https", "testtoken", log.New(io.Discard, "", 0))
	srv.adminToken = "admintoken"
	srv.rateLimit = 0 // off unless a test turns it on
	srv.rateBurst = 0
	srv.maxConcurrent = 0
	if configure != nil {
		configure(srv)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return srv, ts
}

func doReq(t *testing.T, method, base, host, path string, body string, hdr map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func bodyText(t *testing.T, r *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func wsURL(ts *httptest.Server) string {
	return "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
}

type fakeClient struct {
	t    *testing.T
	conn *websocket.Conn

	writeMu sync.Mutex

	mu       sync.Mutex
	requests map[uint32]*bytes.Buffer
	got      []string
	asks     chan askMsg
	errMsgs  chan string
	closed   chan struct{}

	respond bool   // answer requests with resp
	resp    []byte // raw HTTP response bytes
}

func dialFake(t *testing.T, ts *httptest.Server, reg registerMsg, respond bool, resp string) *fakeClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL(ts), &websocket.DialOptions{Host: "control.botarena.fun"})
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	fc := &fakeClient{
		t: t, conn: conn, requests: map[uint32]*bytes.Buffer{},
		asks: make(chan askMsg, 8), errMsgs: make(chan string, 8), closed: make(chan struct{}),
		respond: respond, resp: []byte(resp),
	}
	if err := fc.send(frameRegister, 0, mustJSON(reg)); err != nil {
		t.Fatal(err)
	}
	go fc.readLoop()
	t.Cleanup(func() { conn.CloseNow() })
	return fc
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func (fc *fakeClient) send(typ byte, id uint32, payload []byte) error {
	fc.writeMu.Lock()
	defer fc.writeMu.Unlock()
	b := make([]byte, 5+len(payload))
	b[0] = typ
	binary.BigEndian.PutUint32(b[1:5], id)
	copy(b[5:], payload)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return fc.conn.Write(ctx, websocket.MessageBinary, b)
}

func (fc *fakeClient) readLoop() {
	defer close(fc.closed)
	for {
		typ, data, err := fc.conn.Read(context.Background())
		if err != nil {
			return
		}
		if typ != websocket.MessageBinary || len(data) < 5 {
			continue
		}
		ft := data[0]
		id := binary.BigEndian.Uint32(data[1:5])
		payload := data[5:]
		switch ft {
		case frameNew:
			fc.mu.Lock()
			fc.requests[id] = &bytes.Buffer{}
			fc.mu.Unlock()
		case frameData:
			fc.mu.Lock()
			buf := fc.requests[id]
			if buf != nil {
				buf.Write(payload)
				if fc.respond && requestComplete(buf.Bytes()) {
					req := append([]byte(nil), buf.Bytes()...)
					fc.got = append(fc.got, string(req))
					resp := append([]byte(nil), fc.resp...)
					fc.mu.Unlock()
					_ = fc.send(frameData, id, resp)
					_ = fc.send(frameClose, id, nil)
					continue
				}
			}
			fc.mu.Unlock()
		case frameAsk:
			var q askMsg
			if json.Unmarshal(payload, &q) == nil {
				fc.asks <- q
			}
		case frameError:
			fc.errMsgs <- string(payload)
		}
	}
}

// requestComplete reports whether buf holds one complete HTTP request.
func requestComplete(buf []byte) bool {
	req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(buf)))
	if err != nil {
		return false
	}
	if req.ContentLength > 0 {
		_, err = io.ReadAll(req.Body)
		return err == nil
	}
	return true
}

func (fc *fakeClient) requestTexts() []string {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return append([]string(nil), fc.got...)
}

func (fc *fakeClient) decide(id uint64, allow, always bool) {
	_ = fc.send(frameDecision, 0, mustJSON(decisionMsg{ID: id, Allow: allow, Always: always}))
}

// dialAccepted registers synchronously and returns the accepted message.
func dialAccepted(t *testing.T, ts *httptest.Server, reg registerMsg, respond bool, resp string) (*fakeClient, acceptedMsg) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL(ts), &websocket.DialOptions{Host: "control.botarena.fun"})
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	fc := &fakeClient{
		t: t, conn: conn, requests: map[uint32]*bytes.Buffer{},
		asks: make(chan askMsg, 8), errMsgs: make(chan string, 8), closed: make(chan struct{}),
		respond: respond, resp: []byte(resp),
	}
	t.Cleanup(func() { conn.CloseNow() })
	if err := fc.send(frameRegister, 0, mustJSON(reg)); err != nil {
		t.Fatal(err)
	}
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read register reply: %v", err)
		}
		if typ != websocket.MessageBinary || len(data) < 5 {
			continue
		}
		switch data[0] {
		case frameAccepted:
			var acc acceptedMsg
			if err := json.Unmarshal(data[5:], &acc); err != nil {
				t.Fatal(err)
			}
			go fc.readLoop()
			return fc, acc
		case frameError:
			t.Fatalf("server refused tunnel: %s", string(data[5:]))
		}
	}
}

func okResponse(body string) string {
	return fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
}

// ---- Milestone 1: control host auth ----

func TestControlHostAuth(t *testing.T) {
	_, ts := newTestServer(t, nil)
	base := ts.URL

	cases := []struct {
		name string
		hdr  map[string]string
		want int
	}{
		{"no auth inspector", nil, 401},
		{"no auth requests.json", nil, 401},
		{"no auth _ask", nil, 401},
		{"wrong bearer", map[string]string{"Authorization": "Bearer nope"}, 401},
		{"right bearer", map[string]string{"Authorization": "Bearer admintoken"}, 200},
	}
	for _, c := range cases {
		path := "/"
		if c.name == "no auth requests.json" || c.name == "wrong bearer" || c.name == "right bearer" {
			path = "/requests.json"
		}
		if c.name == "no auth _ask" {
			path = "/_ask?domain=x.botarena.fun"
		}
		r := doReq(t, "GET", base, "control.botarena.fun", path, "", c.hdr)
		if r.StatusCode != c.want {
			t.Errorf("%s: status %d, want %d", c.name, r.StatusCode, c.want)
		}
	}
	if r := doReq(t, "GET", base, "control.botarena.fun", "/", "", nil); r.Header.Get("WWW-Authenticate") == "" {
		t.Error("401 without WWW-Authenticate Basic challenge")
	}

	// Basic auth: any user, admin token as password.
	req, _ := http.NewRequest("GET", base+"/requests.json", nil)
	req.Host = "control.botarena.fun"
	req.SetBasicAuth("admin", "admintoken")
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != 200 {
		t.Errorf("basic auth: status %d, want 200", r.StatusCode)
	}
	req.SetBasicAuth("admin", "wrong")
	r, _ = http.DefaultClient.Do(req)
	r.Body.Close()
	if r.StatusCode != 401 {
		t.Errorf("basic auth wrong: status %d, want 401", r.StatusCode)
	}

	// /ws still works without admin auth (it uses the register token).
	_, acc := dialAccepted(t, ts, registerMsg{Token: "testtoken", Name: "wsauth"}, true, okResponse("hi"))
	if acc.Host != "wsauth.botarena.fun" {
		t.Errorf("ws host = %q", acc.Host)
	}

	// An open admin token (local dev) leaves the inspector open.
	srv2, ts2 := newTestServer(t, func(s *Server) { s.adminToken = "" })
	_ = srv2
	if r := doReq(t, "GET", ts2.URL, "control.botarena.fun", "/requests.json", "", nil); r.StatusCode != 200 {
		t.Errorf("empty admin token: status %d, want 200", r.StatusCode)
	}
}

func TestRateLimitPerIP(t *testing.T) {
	_, ts := newTestServer(t, func(s *Server) {
		s.rateLimit = 1
		s.rateBurst = 2
	})
	fc, _ := dialAccepted(t, ts, registerMsg{Token: "testtoken", Name: "rl"}, true, okResponse("ok"))
	_ = fc
	host := "rl.botarena.fun"
	get := func(ip string) int {
		return doReq(t, "GET", ts.URL, host, "/", "", map[string]string{"X-Forwarded-For": ip}).StatusCode
	}
	if s := get("1.1.1.1"); s != 200 {
		t.Fatalf("first request: %d", s)
	}
	if s := get("1.1.1.1"); s != 200 {
		t.Fatalf("second request (burst): %d", s)
	}
	if s := get("1.1.1.1"); s != 429 {
		t.Fatalf("third request should be rate limited, got %d", s)
	}
	// A different visitor IP has its own bucket.
	if s := get("2.2.2.2"); s != 200 {
		t.Fatalf("other IP should pass, got %d", s)
	}
}

func TestMaxConcurrent(t *testing.T) {
	_, ts := newTestServer(t, func(s *Server) { s.maxConcurrent = 1 })
	// respond=false: the fake client never answers, so the first request stays open.
	fc, _ := dialAccepted(t, ts, registerMsg{Token: "testtoken", Name: "conc"}, false, "")
	host := "conc.botarena.fun"
	done := make(chan int, 1)
	go func() {
		done <- doReq(t, "GET", ts.URL, host, "/slow", "", nil).StatusCode
	}()
	// Wait until the first request is in flight.
	deadline := time.Now().Add(2 * time.Second)
	for {
		srv := ts.Config.Handler.(*Server)
		srv.mu.Lock()
		tun := srv.tunnels[host]
		srv.mu.Unlock()
		if tun != nil && tun.active.Load() >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first request never became active")
		}
		time.Sleep(10 * time.Millisecond)
	}
	r := doReq(t, "GET", ts.URL, host, "/fast", "", nil)
	if r.StatusCode != 429 {
		t.Errorf("second concurrent request: status %d, want 429", r.StatusCode)
	}
	if body := bodyText(t, r); !strings.Contains(body, "too many concurrent") {
		t.Errorf("unexpected body: %q", body)
	}
	_ = fc
}

// ---- Milestone 2: one-way diode ----

func TestOneWayDiode(t *testing.T) {
	leak := "HTTP/1.1 500 Internal Server Error\r\nX-Secret: topsecret\r\nContent-Type: text/plain\r\nContent-Length: 21\r\nConnection: close\r\n\r\ntrace: password=leak1"
	_, ts := newTestServer(t, nil)
	fc, _ := dialAccepted(t, ts, registerMsg{Token: "testtoken", Name: "diode", Policy: policyMsg{OneWay: true}}, true, leak)
	host := "diode.botarena.fun"
	r := doReq(t, "POST", ts.URL, host, "/hook?x=1", "payload-123", nil)
	if r.StatusCode != http.StatusAccepted {
		t.Fatalf("status %d, want 202", r.StatusCode)
	}
	if ct := r.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("content-type %q", ct)
	}
	body := bodyText(t, r)
	var got struct {
		Status   string `json:"status"`
		StreamID uint32 `json:"stream_id"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("body %q: %v", body, err)
	}
	if got.Status != "accepted" || got.StreamID == 0 {
		t.Errorf("bad body %+v", got)
	}
	if strings.Contains(body, "leak1") || strings.Contains(body, "topsecret") || r.Header.Get("X-Secret") != "" {
		t.Error("local app response leaked to visitor")
	}
	// The request did reach the local app (the fake client got N + D frames).
	deadline := time.Now().Add(2 * time.Second)
	for len(fc.requestTexts()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("fake client never received the request")
		}
		time.Sleep(10 * time.Millisecond)
	}
	req := fc.requestTexts()[0]
	if !strings.Contains(req, "POST /hook?x=1") || !strings.Contains(req, "payload-123") {
		t.Errorf("forwarded request wrong: %q", req)
	}
	// Stats and log show the 202 and the one-way flag.
	srv := ts.Config.Handler.(*Server)
	srv.mu.Lock()
	tun := srv.tunnels[host]
	srv.mu.Unlock()
	sm := tun.stats()
	if !sm.OneWay {
		t.Error("stats.OneWay = false")
	}
	if sm.Total != 1 || sm.S2xx != 1 {
		t.Errorf("stats total=%d s2xx=%d, want 1 and 1", sm.Total, sm.S2xx)
	}
	if len(sm.Recent) != 1 || sm.Recent[0].Status != 202 {
		t.Errorf("recent = %+v", sm.Recent)
	}
}

func TestOneWayBudgetAndCaps(t *testing.T) {
	_, ts := newTestServer(t, nil)
	fc, _ := dialAccepted(t, ts, registerMsg{
		Token:  "testtoken",
		Name:   "diode2",
		Policy: policyMsg{OneWay: true, Price: 2, Budget: 4, MaxRequests: 3},
	}, true, okResponse("x"))
	host := "diode2.botarena.fun"
	statuses := []int{}
	for i := 0; i < 3; i++ {
		r := doReq(t, "GET", ts.URL, host, "/", "", nil)
		statuses = append(statuses, r.StatusCode)
		if r.StatusCode == 202 && r.Header.Get("X-Imok-Cost") != "2" {
			t.Errorf("request %d: X-Imok-Cost = %q, want 2", i, r.Header.Get("X-Imok-Cost"))
		}
	}
	want := []int{202, 202, 402}
	for i := range want {
		if statuses[i] != want[i] {
			t.Errorf("statuses = %v, want %v", statuses, want)
			break
		}
	}
	_ = fc
}

func TestOneWayAskFirst(t *testing.T) {
	_, ts := newTestServer(t, nil)
	fc, _ := dialAccepted(t, ts, registerMsg{
		Token:  "testtoken",
		Name:   "diode3",
		Policy: policyMsg{OneWay: true, Access: "ask"},
	}, true, okResponse("x"))
	host := "diode3.botarena.fun"

	// Deny.
	go func() {
		r := doReq(t, "GET", ts.URL, host, "/a", "", nil)
		if r.StatusCode != 403 {
			t.Errorf("denied request status %d, want 403", r.StatusCode)
		}
	}()
	select {
	case q := <-fc.asks:
		fc.decide(q.ID, false, false)
	case <-time.After(2 * time.Second):
		t.Fatal("no ask arrived")
	}
	time.Sleep(200 * time.Millisecond)

	// Allow once -> 202.
	go func() {
		r := doReq(t, "GET", ts.URL, host, "/b", "", nil)
		if r.StatusCode != 202 {
			t.Errorf("allowed request status %d, want 202", r.StatusCode)
		}
	}()
	select {
	case q := <-fc.asks:
		fc.decide(q.ID, true, false)
	case <-time.After(2 * time.Second):
		t.Fatal("no ask arrived")
	}
	time.Sleep(200 * time.Millisecond)
}

// ---- v0.3.0: token store, sandbox creation cap, audit log ----

func testTokenStoreServer(t *testing.T, configure func(*Server)) (*Server, *httptest.Server, string, *tokenStore) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tokens.json")
	store, err := openTokenStore(path)
	if err != nil {
		t.Fatalf("openTokenStore: %v", err)
	}
	srv, ts := newTestServer(t, func(s *Server) {
		s.tokens = store
		if configure != nil {
			configure(s)
		}
	})
	return srv, ts, path, store
}

func adminReq(t *testing.T, method, base, path string, body any) *http.Response {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = strings.NewReader(string(mustJSON(body)))
	}
	req, err := http.NewRequest(method, base+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "control.botarena.fun"
	req.Header.Set("Authorization", "Bearer admintoken")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func readTokenRecord(t *testing.T, r *http.Response) tokenRecord {
	t.Helper()
	var rec tokenRecord
	if err := json.NewDecoder(r.Body).Decode(&rec); err != nil {
		t.Fatalf("decode token record: %v", err)
	}
	return rec
}

func TestTokensAdminAPIAndPersistence(t *testing.T) {
	_, ts, path, store := testTokenStoreServer(t, nil)

	// Auth required.
	if r := doReq(t, "GET", ts.URL, "control.botarena.fun", "/api/tokens", "", nil); r.StatusCode != 401 {
		t.Errorf("GET /api/tokens without auth: %d, want 401", r.StatusCode)
	}

	// POST creates a token with generated imok_live_<48 hex>.
	r := adminReq(t, "POST", ts.URL, "/api/tokens", map[string]any{
		"label":           "acme-prod",
		"allowed_names":   []string{"acme-bot"},
		"allowed_domains": []string{"https://acme.com"},
		"max_lifetime":    "30m",
		"max_requests":    10,
		"max_bytes":       1048576,
		"force_one_way":   true,
	})
	if r.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/tokens: %d %s", r.StatusCode, bodyText(t, r))
	}
	rec := readTokenRecord(t, r)
	if !strings.HasPrefix(rec.Token, "imok_live_") || len(rec.Token) != len("imok_live_")+48 {
		t.Errorf("generated token = %q", rec.Token)
	}
	if rec.Label != "acme-prod" || !rec.ForceOneWay || rec.MaxRequests != 10 || rec.MaxBytes != 1048576 || rec.MaxLifetime != "30m" {
		t.Errorf("created record = %+v", rec)
	}
	if len(rec.AllowedNames) != 1 || rec.AllowedNames[0] != "acme-bot" || len(rec.AllowedDomains) != 1 || rec.AllowedDomains[0] != "acme.com" {
		t.Errorf("created locks = %+v", rec)
	}
	if rec.CreatedAt.IsZero() {
		t.Error("created_at is zero")
	}

	// File exists with mode 0600 and valid JSON holding the record.
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("token file: %v", err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0600 {
		t.Errorf("token file mode = %o, want 600", fi.Mode().Perm())
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), rec.Token) {
		t.Error("token file does not contain the new token")
	}
	var onDisk []tokenRecord
	if err := json.Unmarshal(raw, &onDisk); err != nil || len(onDisk) != 1 {
		t.Errorf("token file is not a JSON array with 1 record: %v %v", err, onDisk)
	}

	// Persistence across reload.
	reloaded, err := openTokenStore(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	got := reloaded.lookup(rec.Token)
	if got == nil || got.Label != "acme-prod" || !got.ForceOneWay || got.MaxRequests != 10 {
		t.Errorf("reloaded lookup = %+v", got)
	}

	// GET masks tokens; ?reveal=1 shows them.
	r = adminReq(t, "GET", ts.URL, "/api/tokens", nil)
	if r.StatusCode != 200 {
		t.Fatalf("GET /api/tokens: %d", r.StatusCode)
	}
	var list []tokenRecord
	if err := json.NewDecoder(r.Body).Decode(&list); err != nil || len(list) != 1 {
		t.Fatalf("GET list: %v %+v", err, list)
	}
	if list[0].Token == rec.Token || !strings.HasPrefix(list[0].Token, "imok_live_…") || !strings.HasSuffix(list[0].Token, rec.Token[len(rec.Token)-4:]) {
		t.Errorf("masked token = %q", list[0].Token)
	}
	if strings.Contains(string(mustJSON(list)), rec.Token) {
		t.Error("masked list leaks the full token")
	}
	r = adminReq(t, "GET", ts.URL, "/api/tokens?reveal=1", nil)
	list = nil
	if err := json.NewDecoder(r.Body).Decode(&list); err != nil || len(list) != 1 || list[0].Token != rec.Token {
		t.Errorf("reveal list = %v %+v", err, list)
	}

	// Token registers its allowed subdomain, with locks and ceilings applied.
	_, acc := dialAccepted(t, ts, registerMsg{
		Token:  rec.Token,
		Name:   "acme-bot",
		Policy: policyMsg{Access: "open", OneWay: false, MaxRequests: 50, MaxBytes: 1 << 30},
	}, true, okResponse("x"))
	if acc.Host != "acme-bot.botarena.fun" || acc.Sandbox || acc.ExpiresIn != 1800 {
		t.Errorf("accepted = %+v", acc)
	}
	sm, tun := statsFor(ts.Config.Handler.(*Server), acc.Host)
	if !sm.OneWay {
		t.Error("force_one_way not applied")
	}
	if sm.Access != "open" {
		t.Errorf("access = %q, want open (force_approve is false)", sm.Access)
	}
	if sm.MaxRequests != 10 || sm.MaxBytes != 1048576 {
		t.Errorf("ceilings not clamped: requests=%d bytes=%d", sm.MaxRequests, sm.MaxBytes)
	}
	if tun.sandbox {
		t.Error("token tunnel marked sandbox")
	}
	if got := srvExpiryForTest(tun); got != 30*time.Minute {
		t.Errorf("token lifetime = %v, want 30m", got)
	}

	// Empty name auto-claims the single allowed name.
	recAuto, err := store.create(tokenRecord{Label: "auto", AllowedNames: []string{"auto-bot"}})
	if err != nil {
		t.Fatal(err)
	}
	_, accAuto := dialAccepted(t, ts, registerMsg{Token: recAuto.Token}, true, okResponse("x"))
	if accAuto.Host != "auto-bot.botarena.fun" {
		t.Errorf("auto-claim host = %q", accAuto.Host)
	}
	// A token with two allowed names needs the client to pick one.
	recTwo, err := store.create(tokenRecord{Label: "two", AllowedNames: []string{"one-a", "two-b"}})
	if err != nil {
		t.Fatal(err)
	}
	if msg := dialRegisterError(t, ts, registerMsg{Token: recTwo.Token}); msg != "name required for this token" {
		t.Errorf("two-name token without name: %q", msg)
	}

	// Disallowed subdomain.
	if msg := dialRegisterError(t, ts, registerMsg{Token: rec.Token, Name: "other"}); msg != "token not authorized for this subdomain" {
		t.Errorf("disallowed name error = %q", msg)
	}
	// Disallowed domain (when the token also allows a name, a bare domain claim is refused).
	if msg := dialRegisterError(t, ts, registerMsg{Token: rec.Token, Domain: "evil.example.com"}); msg != "token not authorized for this domain" {
		t.Errorf("disallowed domain error = %q", msg)
	}
	// Allowed domain.
	rec2, err := store.create(tokenRecord{Label: "dom", AllowedDomains: []string{"https://Acme.example.com/"}})
	if err != nil {
		t.Fatal(err)
	}
	if rec2.AllowedDomains[0] != "acme.example.com" {
		t.Errorf("domain not normalized: %q", rec2.AllowedDomains[0])
	}
	_, accD := dialAccepted(t, ts, registerMsg{Token: rec2.Token, Domain: "acme.example.com"}, true, okResponse("x"))
	if accD.Host != "acme.example.com" {
		t.Errorf("domain host = %q", accD.Host)
	}
	if msg := dialRegisterError(t, ts, registerMsg{Token: rec2.Token, Domain: "other.example.com"}); msg != "token not authorized for this domain" {
		t.Errorf("other domain error = %q", msg)
	}

	// force_approve flips Access to ask even when the client asked for open;
	// a client asking for less than the ceiling keeps its own lower cap.
	rec3, err := store.create(tokenRecord{Label: "appr", AllowedNames: []string{"appr-app"}, ForceApprove: true, MaxRequests: 5, MaxLifetime: "10m"})
	if err != nil {
		t.Fatal(err)
	}
	_, accA := dialAccepted(t, ts, registerMsg{Token: rec3.Token, Name: "appr-app", Policy: policyMsg{Access: "open", MaxRequests: 2}}, true, okResponse("x"))
	smA, tunA := statsFor(ts.Config.Handler.(*Server), accA.Host)
	if smA.Access != "ask" {
		t.Errorf("force_approve: access = %q, want ask", smA.Access)
	}
	if smA.MaxRequests != 2 {
		t.Errorf("lower client cap raised: %d", smA.MaxRequests)
	}
	if smA.OneWay {
		t.Error("one-way forced on a token that did not ask for it")
	}
	if got := srvExpiryForTest(tunA); got != 10*time.Minute {
		t.Errorf("token lifetime = %v, want 10m", got)
	}

	// Duplicate explicit token -> 409; bad record -> 400.
	r = adminReq(t, "POST", ts.URL, "/api/tokens", map[string]any{"token": rec2.Token})
	if r.StatusCode != http.StatusConflict {
		t.Errorf("duplicate token: %d, want 409", r.StatusCode)
	}
	r = adminReq(t, "POST", ts.URL, "/api/tokens", map[string]any{"max_lifetime": "soon"})
	if r.StatusCode != http.StatusBadRequest {
		t.Errorf("bad max_lifetime: %d, want 400", r.StatusCode)
	}
	r = adminReq(t, "POST", ts.URL, "/api/tokens", map[string]any{"allowed_names": []string{"Bad Name!"}})
	if r.StatusCode != http.StatusBadRequest {
		t.Errorf("bad allowed name: %d, want 400", r.StatusCode)
	}
}

func srvExpiryForTest(tun *tunnel) time.Duration {
	if tun.expiresAt.IsZero() {
		return 0
	}
	return time.Until(tun.expiresAt).Round(time.Second)
}

func TestTokenDeleteRevokesLiveSession(t *testing.T) {
	_, ts, path, store := testTokenStoreServer(t, nil)
	rec, err := store.create(tokenRecord{Label: "revoke-me", AllowedNames: []string{"revokeme"}})
	if err != nil {
		t.Fatal(err)
	}
	fc, acc := dialAccepted(t, ts, registerMsg{Token: rec.Token, Name: "revokeme"}, true, okResponse("x"))
	if acc.Host != "revokeme.botarena.fun" {
		t.Fatalf("host = %q", acc.Host)
	}
	// Works while the token exists.
	if r := doReq(t, "GET", ts.URL, acc.Host, "/", "", nil); r.StatusCode != 200 {
		t.Fatalf("request before revoke: %d", r.StatusCode)
	}
	// DELETE without auth -> 401.
	if r := doReq(t, "DELETE", ts.URL, "control.botarena.fun", "/api/tokens/"+rec.Token, "", nil); r.StatusCode != 401 {
		t.Errorf("DELETE without auth: %d, want 401", r.StatusCode)
	}
	// Revoke.
	r := adminReq(t, "DELETE", ts.URL, "/api/tokens/"+rec.Token, nil)
	if r.StatusCode != 200 {
		t.Fatalf("DELETE: %d %s", r.StatusCode, bodyText(t, r))
	}
	var out struct {
		Revoked      bool `json:"revoked"`
		Disconnected int  `json:"disconnected"`
	}
	if err := json.NewDecoder(r.Body).Decode(&out); err != nil || !out.Revoked || out.Disconnected != 1 {
		t.Fatalf("DELETE response = %+v (%v)", out, err)
	}
	// The live WebSocket session closes.
	select {
	case <-fc.closed:
	case <-time.After(3 * time.Second):
		t.Fatal("live session was not disconnected on DELETE")
	}
	// Gone from memory, disk, and the tunnel table.
	if store.lookup(rec.Token) != nil {
		t.Error("token still in memory after DELETE")
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), rec.Token) {
		t.Error("token still on disk after DELETE")
	}
	time.Sleep(100 * time.Millisecond)
	if _, tun := statsFor(ts.Config.Handler.(*Server), acc.Host); tun != nil {
		t.Error("tunnel still registered after DELETE")
	}
	// Registering again -> invalid token; deleting again -> 404.
	if msg := dialRegisterError(t, ts, registerMsg{Token: rec.Token, Name: "revokeme"}); msg != "invalid token" {
		t.Errorf("register after revoke: %q", msg)
	}
	r = adminReq(t, "DELETE", ts.URL, "/api/tokens/"+rec.Token, nil)
	if r.StatusCode != http.StatusNotFound {
		t.Errorf("second DELETE: %d, want 404", r.StatusCode)
	}
	// Legacy shared token still works when a store is configured.
	_, accS := dialAccepted(t, ts, registerMsg{Token: "testtoken", Name: "shared1"}, true, okResponse("x"))
	if accS.Sandbox || accS.Host != "shared1.botarena.fun" {
		t.Errorf("legacy token with store: %+v", accS)
	}
	// No store configured -> API says so.
	_, ts2 := newTestServer(t, nil)
	if r := adminReq(t, "POST", ts2.URL, "/api/tokens", map[string]any{}); r.StatusCode != http.StatusNotFound {
		t.Errorf("POST without store: %d, want 404", r.StatusCode)
	}
}

func TestSandboxPerHourLimit(t *testing.T) {
	srv, ts := newTestServer(t, func(s *Server) { s.sandboxPerHour = 2 })
	for i := 0; i < 2; i++ {
		_, acc := dialAccepted(t, ts, registerMsg{}, true, okResponse("x"))
		if !acc.Sandbox {
			t.Fatalf("registration %d not sandbox", i+1)
		}
	}
	msg := dialRegisterError(t, ts, registerMsg{})
	if msg != "sandbox rate limit exceeded: set IMOK_TOKEN for unlimited tunnels" {
		t.Errorf("third sandbox message = %q", msg)
	}
	_ = srv
	// Another IP has its own quota.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL(ts), &websocket.DialOptions{
		Host:       "control.botarena.fun",
		HTTPHeader: http.Header{"X-Forwarded-For": {"9.9.9.9"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	if err := conn.Write(ctx, websocket.MessageBinary, encodeFrame(frameRegister, 0, mustJSON(registerMsg{}))); err != nil {
		t.Fatal(err)
	}
	typ, data, err := conn.Read(ctx)
	if err != nil || typ != websocket.MessageBinary || len(data) < 5 || data[0] != frameAccepted {
		t.Errorf("other IP sandbox registration failed: %v %q", err, data)
	}
	// Limit 0 = off.
	_, ts2 := newTestServer(t, func(s *Server) { s.sandboxPerHour = 0 })
	for i := 0; i < 4; i++ {
		if _, acc := dialAccepted(t, ts2, registerMsg{}, true, okResponse("x")); !acc.Sandbox {
			t.Fatalf("limit off: registration %d not sandbox", i+1)
		}
	}
	// countLimiter basics: limit, separate keys, window reset.
	cl := newCountLimiter()
	if left, ok := cl.allow("a", 2, time.Hour); !ok || left != 1 {
		t.Errorf("first allow = %d %v", left, ok)
	}
	if _, ok := cl.allow("a", 2, time.Hour); !ok {
		t.Error("second allow refused")
	}
	if _, ok := cl.allow("a", 2, time.Hour); ok {
		t.Error("third allow should be refused")
	}
	if _, ok := cl.allow("b", 2, time.Hour); !ok {
		t.Error("other key refused")
	}
	if _, ok := cl.allow("c", 0, time.Hour); !ok {
		t.Error("limit 0 should allow")
	}
	cl2 := newCountLimiter()
	if _, ok := cl2.allow("x", 1, 10*time.Millisecond); !ok {
		t.Fatal("first short-window allow refused")
	}
	if _, ok := cl2.allow("x", 1, 10*time.Millisecond); ok {
		t.Error("second short-window allow should be refused")
	}
	time.Sleep(15 * time.Millisecond)
	if _, ok := cl2.allow("x", 1, 10*time.Millisecond); !ok {
		t.Error("allow after window reset refused")
	}
}

func TestAuditLog(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "audit.jsonl")
	al, err := openAuditLog(logPath)
	if err != nil {
		t.Fatal(err)
	}
	_, ts := newTestServer(t, func(s *Server) {
		s.audit = al
		s.rateLimit = 1
		s.rateBurst = 4
	})

	// Priced tunnel: two allowed+metered requests, then budget refusal.
	_, acc := dialAccepted(t, ts, registerMsg{
		Token:  "testtoken",
		Name:   "audit1",
		Policy: policyMsg{Price: 2, Budget: 4},
	}, true, okResponse("hello"))
	host := acc.Host
	for i := 0; i < 2; i++ {
		r := doReq(t, "POST", ts.URL, host, "/paid?x=1", "TOPSECRETBODY", map[string]string{
			"Authorization": "Bearer secret-auth-value",
			"Cookie":        "session=secret-cookie-value",
		})
		if r.StatusCode != 200 {
			t.Fatalf("paid request %d: %d", i, r.StatusCode)
		}
		bodyText(t, r)
	}
	r := doReq(t, "GET", ts.URL, host, "/over", "", nil)
	if r.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("over budget: %d, want 402", r.StatusCode)
	}
	bodyText(t, r)
	// Wait for the rate bucket to refill a little for the next tunnel.

	// Ask-first tunnel: owner denies -> 403 decision denied.
	time.Sleep(1100 * time.Millisecond)
	fcAsk, accAsk := dialAccepted(t, ts, registerMsg{
		Token:  "testtoken",
		Name:   "audit2",
		Policy: policyMsg{Access: "ask"},
	}, true, okResponse("ok"))
	go func() {
		r := doReq(t, "GET", ts.URL, accAsk.Host, "/denied", "", nil)
		if r.StatusCode != http.StatusForbidden {
			t.Errorf("denied: %d", r.StatusCode)
		}
		bodyText(t, r)
	}()
	select {
	case q := <-fcAsk.asks:
		fcAsk.decide(q.ID, false, false)
	case <-time.After(2 * time.Second):
		t.Fatal("no ask")
	}
	time.Sleep(150 * time.Millisecond)

	// Rate limit: 1/s with burst 4 -> the 5th rapid request is 429.
	time.Sleep(1100 * time.Millisecond)
	_, accRL := dialAccepted(t, ts, registerMsg{Token: "testtoken", Name: "audit3"}, true, okResponse("ok"))
	got429 := ""
	for i := 0; i < 6; i++ {
		path := fmt.Sprintf("/rl%d", i)
		r := doReq(t, "GET", ts.URL, accRL.Host, path, "", nil)
		if r.StatusCode == http.StatusTooManyRequests {
			got429 = path
		}
		bodyText(t, r)
	}
	if got429 == "" {
		t.Fatal("no 429 from the rate limiter with burst 4")
	}

	// One-way tunnel: 202 allowed, one_way true.
	time.Sleep(1100 * time.Millisecond)
	_, accOW := dialAccepted(t, ts, registerMsg{Token: "testtoken", Name: "audit4", Policy: policyMsg{OneWay: true}}, true, okResponse("secret-response"))
	if r := doReq(t, "POST", ts.URL, accOW.Host, "/diode", "in-body", nil); r.StatusCode != http.StatusAccepted {
		t.Fatalf("diode request: %d", r.StatusCode)
	} else {
		bodyText(t, r)
	}

	// Sandbox tunnel: token_label "sandbox".
	time.Sleep(1100 * time.Millisecond)
	_, accSB := dialAccepted(t, ts, registerMsg{}, true, okResponse("sb"))
	if r := doReq(t, "GET", ts.URL, accSB.Host, "/sandbox-path", "", nil); r.StatusCode != 200 {
		t.Fatalf("sandbox request: %d", r.StatusCode)
	} else {
		bodyText(t, r)
	}

	// Close all tunnels so tunnel_close events are written.
	for _, tc := range ts.Config.Handler.(*Server).snapshotSessions() {
		tc.conn.CloseNow()
	}
	deadline := time.Now().Add(2 * time.Second)
	var lines []auditEvent
	for {
		raw, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		lines = lines[:0]
		ok := true
		for _, ln := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if ln == "" {
				continue
			}
			var ev auditEvent
			if err := json.Unmarshal([]byte(ln), &ev); err != nil {
				t.Fatalf("audit line is not JSON: %q (%v)", ln, err)
			}
			lines = append(lines, ev)
		}
		if len(lines) > 0 && !ok {
			break
		}
		closed := 0
		for _, ev := range lines {
			if ev.Event == auditTunnelClose {
				closed++
			}
		}
		if closed >= 5 || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	byEvent := map[string][]auditEvent{}
	for _, ev := range lines {
		byEvent[ev.Event] = append(byEvent[ev.Event], ev)
		if _, err := time.Parse(time.RFC3339Nano, ev.TS); err != nil {
			t.Errorf("bad ts %q: %v", ev.TS, err)
		}
		switch ev.Decision {
		case "open", "approved", "denied", "timeout", "rate_limited", "budget":
		default:
			t.Errorf("bad decision %q in %+v", ev.Decision, ev)
		}
	}
	for _, want := range []string{auditTunnelOpen, auditTunnelClose, auditRequestAllow, auditRequestDeny, auditRequestMeter} {
		if len(byEvent[want]) == 0 {
			t.Errorf("no %s event in audit log", want)
		}
	}

	// Specific request events.
	find := func(event string, match func(auditEvent) bool) *auditEvent {
		for i := range byEvent[event] {
			if match(byEvent[event][i]) {
				return &byEvent[event][i]
			}
		}
		return nil
	}
	paid := find(auditRequestAllow, func(e auditEvent) bool { return e.Path == "/paid?x=1" })
	if paid == nil {
		t.Fatal("no request_allowed for /paid?x=1")
	}
	if paid.TunnelHost != host || paid.TokenLabel != "shared" || paid.Method != "POST" || paid.Status != 200 ||
		paid.Decision != "open" || paid.Cost != 2 || paid.BytesIn != int64(len("TOPSECRETBODY")) || paid.BytesOut != int64(len("hello")) || paid.OneWay {
		t.Errorf("paid event = %+v", *paid)
	}
	if paid.VisitorIP == "" {
		t.Error("visitor_ip empty")
	}
	metered := find(auditRequestMeter, func(e auditEvent) bool { return e.Path == "/paid?x=1" })
	if metered == nil || metered.Cost != 2 || metered.Status != 200 || metered.Decision != "open" {
		t.Errorf("metered event = %+v", metered)
	}
	over := find(auditRequestDeny, func(e auditEvent) bool { return e.Path == "/over" })
	if over == nil || over.Status != http.StatusPaymentRequired || over.Decision != "budget" {
		t.Errorf("over budget event = %+v", over)
	}
	denied := find(auditRequestDeny, func(e auditEvent) bool { return e.Path == "/denied" })
	if denied == nil || denied.Status != http.StatusForbidden || denied.Decision != "denied" {
		t.Errorf("denied event = %+v", denied)
	}
	rl := find(auditRequestDeny, func(e auditEvent) bool { return e.Path == got429 })
	if rl == nil || rl.Status != http.StatusTooManyRequests || rl.Decision != "rate_limited" {
		t.Errorf("rate limited event = %+v", rl)
	}
	diode := find(auditRequestAllow, func(e auditEvent) bool { return e.Path == "/diode" })
	if diode == nil || diode.Status != http.StatusAccepted || !diode.OneWay || diode.BytesOut <= 0 || diode.Decision != "open" {
		t.Errorf("diode event = %+v", diode)
	}
	sb := find(auditRequestAllow, func(e auditEvent) bool { return e.Path == "/sandbox-path" })
	if sb == nil || sb.TokenLabel != "sandbox" {
		t.Errorf("sandbox event = %+v", sb)
	}
	// No tunnel event carried a token value; lifecycle events exist for the sandbox and shared labels.
	openSB := find(auditTunnelOpen, func(e auditEvent) bool { return e.TokenLabel == "sandbox" })
	if openSB == nil || openSB.Event != auditTunnelOpen || openSB.Decision != "open" {
		t.Errorf("sandbox tunnel_open = %+v", openSB)
	}
	openShared := find(auditTunnelOpen, func(e auditEvent) bool { return e.TokenLabel == "shared" && e.TunnelHost == host })
	if openShared == nil {
		t.Error("no tunnel_open for the shared label")
	}

	// Data minimization: no bodies, no header values, no token values.
	raw, _ := os.ReadFile(logPath)
	text := string(raw)
	for _, secret := range []string{"TOPSECRETBODY", "secret-auth-value", "secret-cookie-value", "Authorization", "Cookie", "secret-response", "testtoken"} {
		if strings.Contains(text, secret) {
			t.Errorf("audit log contains sensitive value %q", secret)
		}
	}

	// A tunnel's own label appears as token_label once a token record is used.
	if err := al.Close(); err != nil {
		t.Fatalf("audit close: %v", err)
	}
}

func (s *Server) snapshotSessions() []*tunnel {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*tunnel, 0, len(s.sessions))
	for t := range s.sessions {
		out = append(out, t)
	}
	return out
}

func TestClientIPPrecedence(t *testing.T) {
	mk := func(hdr map[string]string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "10.0.0.1:1234"
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		return r
	}
	if got := clientIP(mk(map[string]string{"CF-Connecting-IP": "8.8.8.8", "X-Forwarded-For": "172.68.1.1"})); got != "8.8.8.8" {
		t.Errorf("CF-Connecting-IP not preferred: %q", got)
	}
	if got := clientIP(mk(map[string]string{"CF-Connecting-IP": "not-an-ip", "X-Forwarded-For": "1.2.3.4, 10.0.0.2"})); got != "1.2.3.4" {
		t.Errorf("XFF fallback: %q", got)
	}
	if got := clientIP(mk(nil)); got != "10.0.0.1" {
		t.Errorf("RemoteAddr fallback: %q", got)
	}
}
