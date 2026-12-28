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
