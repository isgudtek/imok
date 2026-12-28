package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	sdk "imok/pkg/imok"
)

// dialRegisterError registers a tunnel and expects the server to refuse it.
func dialRegisterError(t *testing.T, ts *httptest.Server, reg registerMsg) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL(ts), &websocket.DialOptions{Host: "control.botarena.fun"})
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer conn.CloseNow()
	if err := conn.Write(ctx, websocket.MessageBinary, encodeFrame(frameRegister, 0, mustJSON(reg))); err != nil {
		t.Fatal(err)
	}
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read reply: %v", err)
		}
		if typ != websocket.MessageBinary || len(data) < 5 {
			continue
		}
		if data[0] == frameError {
			return string(data[5:])
		}
		if data[0] == frameAccepted {
			t.Fatalf("expected refusal, got accepted: %s", string(data[5:]))
		}
	}
}

func statsFor(srv *Server, host string) (statsMsg, *tunnel) {
	srv.mu.Lock()
	tun := srv.tunnels[host]
	srv.mu.Unlock()
	if tun == nil {
		return statsMsg{}, nil
	}
	return tun.stats(), tun
}

// ---- Milestone 3: anonymous sandbox ----

func TestSandboxRegister(t *testing.T) {
	srv, ts := newTestServer(t, nil)

	// Anonymous (empty token): random name, sandbox accepted with 15m limit.
	_, acc := dialAccepted(t, ts, registerMsg{}, true, okResponse("x"))
	if !acc.Sandbox {
		t.Error("accepted.Sandbox = false, want true")
	}
	if acc.ExpiresIn != 900 {
		t.Errorf("accepted.ExpiresIn = %d, want 900", acc.ExpiresIn)
	}
	if !strings.HasSuffix(acc.Host, ".botarena.fun") || strings.HasPrefix(acc.Host, "foo.") {
		t.Errorf("accepted host = %q", acc.Host)
	}
	sm, tun := statsFor(srv, acc.Host)
	if !sm.Sandbox {
		t.Error("stats.Sandbox = false")
	}
	if sm.MaxRequests != sandboxMaxRequests || sm.MaxBytes != sandboxMaxBytes {
		t.Errorf("sandbox limits = %d requests / %d bytes, want %d / %d", sm.MaxRequests, sm.MaxBytes, sandboxMaxRequests, sandboxMaxBytes)
	}
	if sm.Price != 0 || sm.Budget != 0 {
		t.Errorf("sandbox price/budget = %d/%d, want 0/0", sm.Price, sm.Budget)
	}
	if tun.rateLimit != sandboxRateLimit || tun.rateBurst != sandboxRateBurst || tun.maxConcurrent != sandboxMaxConcurrent {
		t.Errorf("sandbox flood limits = %v/%d/%d", tun.rateLimit, tun.rateBurst, tun.maxConcurrent)
	}

	// A client offer cannot raise sandbox caps or add credits.
	_, acc2 := dialAccepted(t, ts, registerMsg{Policy: policyMsg{Price: 5, Budget: 100, MaxRequests: 9999, MaxBytes: 1 << 30}}, true, okResponse("x"))
	sm2, _ := statsFor(srv, acc2.Host)
	if sm2.MaxRequests != sandboxMaxRequests || sm2.MaxBytes != sandboxMaxBytes || sm2.Price != 0 || sm2.Budget != 0 {
		t.Errorf("client policy raised sandbox limits: %+v", sm2)
	}

	// Anonymous with a name or domain is refused.
	if msg := dialRegisterError(t, ts, registerMsg{Name: "foo"}); !strings.Contains(msg, "need a token") {
		t.Errorf("anonymous name claim error = %q", msg)
	}
	if msg := dialRegisterError(t, ts, registerMsg{Domain: "foo.example.com"}); !strings.Contains(msg, "need a token") {
		t.Errorf("anonymous domain claim error = %q", msg)
	}

	// Wrong token is still refused.
	if msg := dialRegisterError(t, ts, registerMsg{Token: "wrong"}); msg != "invalid token" {
		t.Errorf("wrong token error = %q", msg)
	}

	// With the token: named tunnel, no sandbox, full server limits.
	fc, acc3 := dialAccepted(t, ts, registerMsg{Token: "testtoken", Name: "paid", Policy: policyMsg{MaxRequests: 999}}, true, okResponse("x"))
	_ = fc
	if acc3.Sandbox {
		t.Error("token tunnel marked sandbox")
	}
	if acc3.Host != "paid.botarena.fun" {
		t.Errorf("token tunnel host = %q", acc3.Host)
	}
	sm3, tun3 := statsFor(srv, acc3.Host)
	if sm3.Sandbox || sm3.MaxRequests != 999 {
		t.Errorf("token tunnel limits = %+v", sm3)
	}
	if tun3.rateLimit != srv.rateLimit || tun3.maxConcurrent != srv.maxConcurrent {
		t.Errorf("token tunnel flood limits = %v/%d", tun3.rateLimit, tun3.maxConcurrent)
	}
}

func TestSandboxLifetimeOutlivesServerLimit(t *testing.T) {
	srv, _ := newTestServer(t, nil)
	srv.maxLifetime = time.Hour
	if got := srv.sessionLimit(&tunnel{sandbox: true}); got != sandboxLifetime {
		t.Errorf("sandbox limit = %v, want %v", got, sandboxLifetime)
	}
	if got := srv.sessionLimit(&tunnel{}); got != time.Hour {
		t.Errorf("token limit = %v, want 1h", got)
	}
	srv.maxLifetime = 5 * time.Minute
	if got := srv.sessionLimit(&tunnel{sandbox: true}); got != 5*time.Minute {
		t.Errorf("sandbox limit with tighter server = %v, want 5m", got)
	}
}

// ---- Milestone 4: pkg/imok end to end ----

func localApp(t *testing.T, handler http.HandlerFunc) (addr string, ts *httptest.Server) {
	t.Helper()
	ts = httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return strings.TrimPrefix(ts.URL, "http://"), ts
}

func TestSDKOpenAndForward(t *testing.T) {
	srv, ts := newTestServer(t, nil)
	_ = srv
	addr, _ := localApp(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "local-ok %s %s", r.Method, r.URL.Path)
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var statsN int
	var statsMu sync.Mutex
	tun, err := sdk.Listen(ctx, sdk.Config{
		LocalAddr: addr,
		ServerURL: wsURL(ts),
		Token:     "testtoken",
		Name:      "sdk1",
		OnStats: func(s sdk.Stats) {
			statsMu.Lock()
			statsN++
			statsMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer tun.Close()
	if tun.URL != "https://sdk1.botarena.fun" {
		t.Fatalf("URL = %q", tun.URL)
	}
	if tun.Sandbox || tun.OneWay {
		t.Errorf("Sandbox=%v OneWay=%v", tun.Sandbox, tun.OneWay)
	}
	r := doReq(t, "POST", ts.URL, "sdk1.botarena.fun", "/hello?x=1", "greetings", nil)
	if r.StatusCode != 200 {
		t.Fatalf("status %d", r.StatusCode)
	}
	if body := bodyText(t, r); body != "local-ok POST /hello" {
		t.Errorf("body = %q", body)
	}
	// Stats arrive about once per second; wait for one, then check Requests().
	deadline := time.Now().Add(3 * time.Second)
	for {
		statsMu.Lock()
		n := statsN
		statsMu.Unlock()
		if n > 0 && len(tun.Requests()) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no stats received from server")
		}
		time.Sleep(50 * time.Millisecond)
	}
	reqs := tun.Requests()
	last := reqs[len(reqs)-1]
	if last.Method != "POST" || last.Path != "/hello?x=1" || last.Status != 200 {
		t.Errorf("Requests() last = %+v", last)
	}
	tun.Close()
	select {
	case <-tun.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Done not closed after Close")
	}
}

func TestSDKOneWayDiode(t *testing.T) {
	_, ts := newTestServer(t, nil)
	hit := make(chan struct{}, 4)
	addr, _ := localApp(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Secret", "leak")
		w.WriteHeader(500)
		_, _ = io.WriteString(w, "secret stack trace password=hunter2")
		select {
		case hit <- struct{}{}:
		default:
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tun, err := sdk.Listen(ctx, sdk.Config{
		LocalAddr: addr,
		ServerURL: wsURL(ts),
		Token:     "testtoken",
		Name:      "sdkdiode",
		OneWay:    true,
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer tun.Close()
	if !tun.OneWay {
		t.Error("tun.OneWay = false")
	}
	r := doReq(t, "POST", ts.URL, "sdkdiode.botarena.fun", "/hook", "data-1", nil)
	if r.StatusCode != 202 {
		t.Fatalf("status %d, want 202", r.StatusCode)
	}
	body := bodyText(t, r)
	if !strings.Contains(body, `"status":"accepted"`) {
		t.Errorf("body = %q", body)
	}
	if strings.Contains(body, "hunter2") || strings.Contains(body, "checking") || r.Header.Get("X-Secret") != "" {
		t.Error("local app data leaked to visitor")
	}
	select {
	case <-hit:
	case <-time.After(2 * time.Second):
		t.Fatal("local app never got the request")
	}
}

func TestSDKAskAndAllowAll(t *testing.T) {
	_, ts := newTestServer(t, nil)
	addr, _ := localApp(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	asks := make(chan sdk.AskEvent, 4)
	var mode sync.Mutex
	allow, always := false, false
	doneIDs := make(chan uint64, 4)
	tun, err := sdk.Listen(ctx, sdk.Config{
		LocalAddr: addr,
		ServerURL: wsURL(ts),
		Token:     "testtoken",
		Name:      "sdkask",
		Access:    "ask",
		OnAskAlways: func(ctx context.Context, ev sdk.AskEvent) (bool, bool) {
			asks <- ev
			mode.Lock()
			defer mode.Unlock()
			return allow, always
		},
		OnAskDone: func(id uint64, result string) { doneIDs <- id },
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer tun.Close()
	host := "sdkask.botarena.fun"

	// Deny once.
	go func() {
		r := doReq(t, "GET", ts.URL, host, "/deny", "", nil)
		if r.StatusCode != 403 {
			t.Errorf("denied: status %d, want 403", r.StatusCode)
		}
	}()
	select {
	case ev := <-asks:
		if ev.Path != "/deny" || ev.Method != "GET" {
			t.Errorf("ask event = %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no ask event")
	}
	time.Sleep(150 * time.Millisecond)

	// Allow once.
	mode.Lock()
	allow, always = true, false
	mode.Unlock()
	go func() {
		r := doReq(t, "GET", ts.URL, host, "/once", "", nil)
		if r.StatusCode != 200 {
			t.Errorf("allowed once: status %d, want 200", r.StatusCode)
		}
	}()
	select {
	case <-asks:
	case <-time.After(2 * time.Second):
		t.Fatal("no ask event")
	}
	time.Sleep(150 * time.Millisecond)

	// Allow-all: this request and the next one go through without a new ask.
	mode.Lock()
	allow, always = true, true
	mode.Unlock()
	go func() {
		r := doReq(t, "GET", ts.URL, host, "/all", "", nil)
		if r.StatusCode != 200 {
			t.Errorf("allowed all: status %d, want 200", r.StatusCode)
		}
	}()
	select {
	case <-asks:
	case <-time.After(2 * time.Second):
		t.Fatal("no ask event")
	}
	time.Sleep(150 * time.Millisecond)
	r := doReq(t, "GET", ts.URL, host, "/after-all", "", nil)
	if r.StatusCode != 200 {
		t.Errorf("after allow-all: status %d, want 200", r.StatusCode)
	}
	select {
	case <-asks:
		t.Error("unexpected ask after allow-all")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestSDKSandboxWithoutToken(t *testing.T) {
	_, ts := newTestServer(t, nil)
	addr, _ := localApp(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "sb")
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tun, err := sdk.Listen(ctx, sdk.Config{LocalAddr: addr, ServerURL: wsURL(ts)})
	if err != nil {
		t.Fatalf("Listen without token: %v", err)
	}
	defer tun.Close()
	if !tun.Sandbox {
		t.Error("tun.Sandbox = false")
	}
	if strings.Contains(tun.URL, "sdk") {
		t.Errorf("unexpected URL %q", tun.URL)
	}
	host := strings.TrimPrefix(tun.URL, "https://")
	r := doReq(t, "GET", ts.URL, host, "/", "", nil)
	if r.StatusCode != 200 || bodyText(t, r) != "sb" {
		t.Errorf("sandbox request: %d", r.StatusCode)
	}
	// A named tunnel without a token is refused.
	if _, err := sdk.Listen(ctx, sdk.Config{LocalAddr: addr, ServerURL: wsURL(ts), Name: "nope"}); err == nil || !strings.Contains(err.Error(), "token") {
		t.Errorf("named sandbox error = %v", err)
	}
}

// ---- Milestone 5: MCP server ----

func callMCP(t *testing.T, s *mcpServer, method string, params any) (any, *rpcError) {
	t.Helper()
	var raw json.RawMessage
	if params != nil {
		raw = mustJSON(params)
	}
	return s.handle(&rpcRequest{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: method, Params: raw})
}

func toolCall(t *testing.T, s *mcpServer, name string, args map[string]any) mcpToolResult {
	t.Helper()
	res, rerr := callMCP(t, s, "tools/call", map[string]any{"name": name, "arguments": args})
	if rerr != nil {
		t.Fatalf("tools/call %s: rpc error %+v", name, rerr)
	}
	return res.(mcpToolResult)
}

func TestMCPTools(t *testing.T) {
	_, ts := newTestServer(t, nil)
	addr, _ := localApp(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Secret", "mcp-leak")
		_, _ = io.WriteString(w, "mcp-local-response")
	})
	_, portStr, _ := strings.Cut(addr, ":")
	t.Setenv("IMOK_SERVER", wsURL(ts))
	t.Setenv("IMOK_TOKEN", "testtoken")

	s := &mcpServer{}

	// initialize
	res, rerr := callMCP(t, s, "initialize", map[string]any{"protocolVersion": "2024-11-05"})
	if rerr != nil {
		t.Fatal(rerr)
	}
	init := res.(map[string]any)
	if init["protocolVersion"] != "2024-11-05" {
		t.Errorf("protocolVersion = %v", init["protocolVersion"])
	}

	// tools/list
	res, rerr = callMCP(t, s, "tools/list", nil)
	if rerr != nil {
		t.Fatal(rerr)
	}
	tools := res.(map[string]any)["tools"].([]mcpTool)
	names := []string{}
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	if strings.Join(names, ",") != "open_tunnel,list_requests,close_tunnel" {
		t.Errorf("tools = %v", names)
	}

	// open_tunnel: one-way by default, auto-expiring.
	var port int
	fmt.Sscanf(portStr, "%d", &port)
	out := toolCall(t, s, "open_tunnel", map[string]any{"port": port, "ttl": "5s"})
	if out.IsError || !strings.Contains(out.Content[0].Text, "one-way diode") {
		t.Fatalf("open_tunnel: %+v", out)
	}
	s.mu.Lock()
	tun := s.tunnel
	s.mu.Unlock()
	if tun == nil || !tun.OneWay {
		t.Fatal("no one-way tunnel after open_tunnel")
	}
	host := strings.TrimPrefix(tun.URL, "https://")
	r := doReq(t, "POST", ts.URL, host, "/in", "payload", nil)
	if r.StatusCode != 202 {
		t.Fatalf("visitor status %d, want 202", r.StatusCode)
	}
	if body := bodyText(t, r); strings.Contains(body, "mcp-leak") || strings.Contains(body, "mcp-local-response") {
		t.Errorf("leak in body %q", body)
	}

	// A second open_tunnel is refused while one is open.
	out = toolCall(t, s, "open_tunnel", map[string]any{"port": port})
	if !out.IsError {
		t.Error("second open_tunnel should be an error")
	}

	// list_requests: wait for a stats tick, then check the sanitized metadata.
	deadline := time.Now().Add(3 * time.Second)
	var text string
	for {
		out = toolCall(t, s, "list_requests", nil)
		text = out.Content[0].Text
		if strings.Contains(text, "/in") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("list_requests never showed /in: %s", text)
		}
		time.Sleep(100 * time.Millisecond)
	}
	var items []map[string]any
	if err := json.Unmarshal([]byte(text), &items); err != nil {
		t.Fatalf("list_requests not JSON: %q", text)
	}
	if len(items) == 0 || items[0]["method"] != "POST" || items[0]["path"] != "/in" || items[0]["status"] != float64(202) {
		t.Errorf("list_requests = %s", text)
	}
	for _, it := range items {
		for k := range it {
			if k != "time" && k != "method" && k != "path" && k != "status" {
				t.Errorf("unexpected field %q in list_requests", k)
			}
		}
	}
	if strings.Contains(text, "payload") || strings.Contains(text, "mcp-leak") {
		t.Error("list_requests leaked body or headers")
	}

	// close_tunnel, then list_requests says no tunnel.
	out = toolCall(t, s, "close_tunnel", nil)
	if out.IsError || out.Content[0].Text != "tunnel closed" {
		t.Errorf("close_tunnel: %+v", out)
	}
	out = toolCall(t, s, "list_requests", nil)
	if !out.IsError || !strings.Contains(out.Content[0].Text, "no tunnel") {
		t.Errorf("list_requests after close: %+v", out)
	}
	out = toolCall(t, s, "close_tunnel", nil)
	if out.IsError || out.Content[0].Text != "no tunnel is open" {
		t.Errorf("close_tunnel twice: %+v", out)
	}
}

func TestMCPUnknownAndBadInput(t *testing.T) {
	s := &mcpServer{}
	if _, rerr := callMCP(t, s, "tools/call", map[string]any{"name": "nope"}); rerr != nil {
		t.Errorf("unknown tool should be a tool error, not rpc error: %+v", rerr)
	}
	out := toolCall(t, s, "open_tunnel", map[string]any{})
	if !out.IsError || !strings.Contains(out.Content[0].Text, "port") {
		t.Errorf("missing port: %+v", out)
	}
	out = toolCall(t, s, "open_tunnel", map[string]any{"port": 3000, "ttl": "soon"})
	if !out.IsError || !strings.Contains(out.Content[0].Text, "ttl") {
		t.Errorf("bad ttl: %+v", out)
	}
	if _, rerr := callMCP(t, s, "no/such/method", nil); rerr == nil || rerr.Code != -32601 {
		t.Errorf("unknown method error = %+v", rerr)
	}
}

func TestMCPServeFraming(t *testing.T) {
	inR, inW := io.Pipe()
	var out bytes.Buffer
	var outMu sync.Mutex
	s := &mcpServer{in: inR, out: &lockedWriter{w: &out, mu: &outMu}}
	done := make(chan error, 1)
	go func() { done <- s.serve() }()

	write := func(line string) {
		if _, err := io.WriteString(inW, line+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`)
	write(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	write(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	write(`{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	inW.Close()
	if err := <-done; err != nil {
		t.Fatalf("serve: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d reply lines, want 3 (notification gets no reply): %q", len(lines), out.String())
	}
	for i, wantID := range []float64{1, 2, 3} {
		var resp struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Result  json.RawMessage `json:"result"`
			Error   *rpcError       `json:"error"`
		}
		if err := json.Unmarshal([]byte(lines[i]), &resp); err != nil {
			t.Fatalf("line %d: %v", i, err)
		}
		if resp.JSONRPC != "2.0" || resp.Error != nil {
			t.Errorf("line %d: %s", i, lines[i])
		}
		var id float64
		_ = json.Unmarshal(resp.ID, &id)
		if id != wantID {
			t.Errorf("line %d: id %v, want %v", i, id, wantID)
		}
	}
}

type lockedWriter struct {
	w  io.Writer
	mu *sync.Mutex
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
