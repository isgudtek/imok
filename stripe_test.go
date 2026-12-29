package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// mockStripeServer imitates the two Stripe endpoints the paywall uses:
//
//	POST /v1/checkout/sessions          -> {id, url}
//	GET  /v1/checkout/sessions/{id}     -> {payment_status, metadata{credits}}
//
// The first POST creates cs_test_123 (paid, with the credits from the form).
// Predefined sessions: cs_test_unpaid (unpaid) and cs_test_browser (paid, 2).
type mockStripeServer struct {
	mu       sync.Mutex
	forms    []url.Values
	auths    []string
	sessions map[string][2]string // id -> {payment_status, credits}
	next     int
	srv      *httptest.Server
}

func newMockStripe(t *testing.T) *mockStripeServer {
	t.Helper()
	m := &mockStripeServer{sessions: map[string][2]string{
		"cs_test_unpaid":  {"unpaid", "20"},
		"cs_test_browser": {"paid", "2"},
	}}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.srv.Close)
	old := stripeAPIBase
	stripeAPIBase = m.srv.URL
	t.Cleanup(func() { stripeAPIBase = old })
	return m
}

func (m *mockStripeServer) handle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/checkout/sessions":
		_ = r.ParseForm()
		m.mu.Lock()
		m.forms = append(m.forms, r.PostForm)
		m.auths = append(m.auths, r.Header.Get("Authorization"))
		id := "cs_test_123"
		if len(m.forms) > 1 {
			id = fmt.Sprintf("cs_test_%d", 100+len(m.forms))
		}
		m.next++
		m.sessions[id] = [2]string{"paid", r.PostForm.Get("metadata[credits]")}
		m.mu.Unlock()
		fmt.Fprintf(w, `{"id":%q,"url":"http://%s/checkout/%s"}`, id, r.Host, id)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/checkout/sessions/"):
		id := strings.TrimPrefix(r.URL.Path, "/v1/checkout/sessions/")
		m.mu.Lock()
		m.auths = append(m.auths, r.Header.Get("Authorization"))
		s, ok := m.sessions[id]
		m.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"type":"invalid_request_error","message":"No such checkout session"}}`)
			return
		}
		fmt.Fprintf(w, `{"id":%q,"payment_status":%q,"metadata":{"credits":%q}}`, id, s[0], s[1])
	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":{"message":"not found"}}`)
	}
}

func (m *mockStripeServer) lastForm(t *testing.T) url.Values {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.forms) == 0 {
		t.Fatal("mock Stripe got no checkout POST")
	}
	return m.forms[len(m.forms)-1]
}

func (m *mockStripeServer) lastAuth(t *testing.T) string {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.auths) == 0 {
		t.Fatal("mock Stripe got no authenticated call")
	}
	return m.auths[len(m.auths)-1]
}

// getNoFollow does a GET without following redirects.
func getNoFollow(t *testing.T, base, host, path string, hdr map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func passCookie(t *testing.T, r *http.Response) *http.Cookie {
	t.Helper()
	for _, c := range r.Cookies() {
		if c.Name == "imok_pass" {
			return c
		}
	}
	t.Fatalf("no imok_pass cookie; Set-Cookie=%q", r.Header.Values("Set-Cookie"))
	return nil
}

func TestStripePaywallFlow(t *testing.T) {
	mock := newMockStripe(t)
	_, ts := newTestServer(t, nil)
	tunnelKey := "rk_test_flowkey"
	_, acc := dialAccepted(t, ts, registerMsg{
		Token: "testtoken",
		Name:  "stripebot",
		Policy: policyMsg{
			Price: 2, Budget: 20,
			StripeKey: tunnelKey, Currency: "eur", UnitCents: 50,
		},
	}, true, okResponse("paid-ok"))
	host := acc.Host
	if host != "stripebot.botarena.fun" {
		t.Fatalf("host = %q", host)
	}

	// 1. Unpaid request, browser mode: 402 HTML with the Pay with Stripe button.
	r := doReq(t, "GET", ts.URL, host, "/data", "", map[string]string{"Accept": "text/html"})
	if r.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("browser unpaid request: %d, want 402", r.StatusCode)
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("browser 402 content-type = %q", ct)
	}
	html := bodyText(t, r)
	for _, want := range []string{"402 Payment Required", host, "Pay with Stripe", "https://" + host + "/_imok/pay", "2 credits"} {
		if !strings.Contains(html, want) {
			t.Errorf("402 HTML does not contain %q", want)
		}
	}
	if strings.Contains(html, tunnelKey) {
		t.Error("402 HTML leaks the Stripe key")
	}

	// 2. Unpaid request, API mode: 402 JSON via Accept and via X-Imok-Format.
	for _, hdr := range []map[string]string{
		{"Accept": "application/json"},
		{"Accept": "*/*", "X-Imok-Format": "json"},
	} {
		r = doReq(t, "GET", ts.URL, host, "/api/data", "", hdr)
		if r.StatusCode != http.StatusPaymentRequired {
			t.Fatalf("JSON unpaid request (%v): %d, want 402", hdr, r.StatusCode)
		}
		if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("JSON 402 content-type = %q", ct)
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(bodyText(t, r)), &body); err != nil {
			t.Fatalf("402 JSON: %v", err)
		}
		if body["error"] != "payment_required" || body["price"] != float64(2) || body["pay_url"] != "https://"+host+"/_imok/pay" {
			t.Errorf("402 JSON body = %v", body)
		}
		if strings.Contains(fmt.Sprint(body), tunnelKey) {
			t.Error("402 JSON leaks the Stripe key")
		}
	}

	// 3. GET /_imok/pay creates a Checkout Session and redirects (303) to it.
	r = getNoFollow(t, ts.URL, host, "/_imok/pay", nil)
	if r.StatusCode != http.StatusSeeOther {
		t.Fatalf("GET /_imok/pay: %d, want 303", r.StatusCode)
	}
	if loc := r.Header.Get("Location"); loc != "http://"+strings.TrimPrefix(mock.srv.URL, "http://")+"/checkout/cs_test_123" {
		t.Errorf("pay redirect Location = %q", loc)
	}
	form := mock.lastForm(t)
	if got := mock.lastAuth(t); got != "Bearer "+tunnelKey {
		t.Errorf("Stripe Authorization = %q, want Bearer tunnel key", got)
	}
	// Pack = max(budget=20, price*10=20) = 20 credits; 20 * 50 cents = 1000.
	checks := map[string]string{
		"mode":                                   "payment",
		"line_items[0][price_data][currency]":    "eur",
		"line_items[0][price_data][unit_amount]": "1000",
		"line_items[0][quantity]":                "1",
		"metadata[tunnel_host]":                  host,
		"metadata[credits]":                      "20",
		"success_url":                            "https://" + host + "/_imok/unlock?session_id={CHECKOUT_SESSION_ID}",
		"cancel_url":                             "https://" + host + "/",
		"line_items[0][price_data][product_data][name]": "imok credits for " + host,
	}
	for k, want := range checks {
		if got := form.Get(k); got != want {
			t.Errorf("checkout form %s = %q, want %q", k, got, want)
		}
	}

	// 4. GET /_imok/unlock?session_id=cs_test_123 verifies paid, sets the
	// cookie and returns the pass token.
	r = doReq(t, "GET", ts.URL, host, "/_imok/unlock?session_id=cs_test_123", "", map[string]string{"Accept": "application/json"})
	if r.StatusCode != http.StatusOK {
		t.Fatalf("unlock: %d (%s)", r.StatusCode, bodyText(t, r))
	}
	if got := mock.lastAuth(t); got != "Bearer "+tunnelKey {
		t.Errorf("verify Authorization = %q", got)
	}
	ck := passCookie(t, r)
	if !strings.HasPrefix(ck.Value, "imok_pass_") || len(ck.Value) != len("imok_pass_")+48 {
		t.Fatalf("pass = %q", ck.Value)
	}
	if !ck.HttpOnly || !ck.Secure || ck.SameSite != http.SameSiteLaxMode {
		t.Errorf("cookie flags: HttpOnly=%v Secure=%v SameSite=%v, want true true Lax", ck.HttpOnly, ck.Secure, ck.SameSite)
	}
	var unlocked struct {
		Pass    string `json:"pass"`
		Credits int    `json:"credits"`
		Price   int64  `json:"price"`
	}
	if err := json.Unmarshal([]byte(bodyText(t, r)), &unlocked); err != nil {
		t.Fatalf("unlock JSON: %v", err)
	}
	if unlocked.Pass != ck.Value || unlocked.Credits != 20 || unlocked.Price != 2 {
		t.Errorf("unlock body = %+v", unlocked)
	}
	pass := unlocked.Pass

	// 5. Replay of the same session id is rejected.
	r = doReq(t, "GET", ts.URL, host, "/_imok/unlock?session_id=cs_test_123", "", nil)
	if r.StatusCode != http.StatusConflict {
		t.Fatalf("replayed unlock: %d, want 409", r.StatusCode)
	}
	bodyText(t, r)

	// 6. Requests with the cookie or the Bearer pass are served and metered
	// until the 20 credits are gone (price 2 -> 10 requests).
	for i := 0; i < 10; i++ {
		hdr := map[string]string{}
		if i%2 == 0 {
			hdr["Cookie"] = "imok_pass=" + pass
		} else {
			hdr["Authorization"] = "Bearer " + pass
		}
		r = doReq(t, "GET", ts.URL, host, fmt.Sprintf("/paid/%d", i), "", hdr)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("paid request %d: %d, want 200", i, r.StatusCode)
		}
		if got := r.Header.Get("X-Imok-Cost"); got != "2" {
			t.Errorf("paid request %d X-Imok-Cost = %q, want 2", i, got)
		}
		bodyText(t, r)
	}
	// The pass is empty now: the next request gets 402 again.
	r = doReq(t, "GET", ts.URL, host, "/paid/over", "", map[string]string{"Authorization": "Bearer " + pass, "Accept": "application/json"})
	if r.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("after depletion: %d, want 402", r.StatusCode)
	}
	var over map[string]any
	if err := json.Unmarshal([]byte(bodyText(t, r)), &over); err != nil || over["error"] != "payment_required" || over["price"] != float64(2) {
		t.Errorf("after depletion body = %v (err %v)", over, err)
	}

	// 7. Browser unlock renders HTML with the pass token; a pass with 2
	// credits pays exactly one request.
	r = doReq(t, "GET", ts.URL, host, "/_imok/unlock?session_id=cs_test_browser", "", map[string]string{"Accept": "text/html"})
	if r.StatusCode != http.StatusOK {
		t.Fatalf("browser unlock: %d", r.StatusCode)
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("browser unlock content-type = %q", ct)
	}
	ck2 := passCookie(t, r)
	htmlUnlock := bodyText(t, r)
	if !strings.Contains(htmlUnlock, ck2.Value) || strings.Contains(htmlUnlock, tunnelKey) {
		t.Error("unlock HTML must show the pass and never the Stripe key")
	}
	if r = doReq(t, "GET", ts.URL, host, "/once", "", map[string]string{"Authorization": "Bearer " + ck2.Value}); r.StatusCode != http.StatusOK {
		t.Fatalf("browser pass request: %d, want 200", r.StatusCode)
	} else {
		bodyText(t, r)
	}
	if r = doReq(t, "GET", ts.URL, host, "/twice", "", map[string]string{"Cookie": "imok_pass=" + ck2.Value}); r.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("spent browser pass: %d, want 402", r.StatusCode)
	} else {
		bodyText(t, r)
	}

	// 8. Unpaid session and unknown session.
	if r = doReq(t, "GET", ts.URL, host, "/_imok/unlock?session_id=cs_test_unpaid", "", map[string]string{"Accept": "application/json"}); r.StatusCode != http.StatusPaymentRequired {
		t.Errorf("unpaid unlock: %d, want 402 (%s)", r.StatusCode, bodyText(t, r))
	} else {
		bodyText(t, r)
	}
	if r = doReq(t, "GET", ts.URL, host, "/_imok/unlock?session_id=cs_test_missing", "", map[string]string{"Accept": "application/json"}); r.StatusCode != http.StatusBadGateway {
		t.Errorf("unknown session unlock: %d, want 502 (%s)", r.StatusCode, bodyText(t, r))
	} else {
		bodyText(t, r)
	}
	if r = doReq(t, "GET", ts.URL, host, "/_imok/unlock", "", map[string]string{"Accept": "application/json"}); r.StatusCode != http.StatusBadRequest {
		t.Errorf("unlock without session_id: %d, want 400", r.StatusCode)
	} else {
		bodyText(t, r)
	}

	// 9. Without a Stripe key the edge routes do not exist: they go to the
	// local app (200 from the fake tunnel that answers everything).
	_, acc2 := dialAccepted(t, ts, registerMsg{Token: "testtoken", Name: "plainbot", Policy: policyMsg{Price: 2, Budget: 20}}, true, okResponse("local-app"))
	r = doReq(t, "GET", ts.URL, acc2.Host, "/_imok/pay", "", nil)
	if r.StatusCode != http.StatusOK || bodyText(t, r) != "local-app" {
		t.Errorf("no-stripe /_imok/pay went to the app? status=%d", r.StatusCode)
	}
}

func TestStripeTokenRecordPrecedenceAndMasking(t *testing.T) {
	mock := newMockStripe(t)
	srv, ts, _, store := testTokenStoreServer(t, nil)
	logPath := filepath.Join(t.TempDir(), "audit.jsonl")
	al, err := openAuditLog(logPath)
	if err != nil {
		t.Fatal(err)
	}
	srv.audit = al
	t.Cleanup(func() { _ = al.Close() })

	recordKey := "rk_test_record_key_9876"
	rec, err := store.create(tokenRecord{
		Label: "stripe-shop", AllowedNames: []string{"rekbot"},
		StripeKey: recordKey, StripeCurrency: "USD", UnitAmountCents: 50,
	})
	if err != nil {
		t.Fatalf("create record: %v", err)
	}
	_ = rec

	// GET /api/tokens masks stripe_key without ?reveal=1 and shows it with it.
	r := adminReq(t, "GET", ts.URL, "/api/tokens", nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/tokens: %d", r.StatusCode)
	}
	maskedRaw := bodyText(t, r)
	var masked []tokenRecord
	if err := json.Unmarshal([]byte(maskedRaw), &masked); err != nil || len(masked) != 1 {
		t.Fatalf("masked list: %v %v", err, masked)
	}
	if strings.Contains(maskedRaw, recordKey) {
		t.Error("GET /api/tokens leaks the full stripe_key")
	}
	if masked[0].StripeKey != "…9876" {
		t.Errorf("masked stripe_key = %q, want …9876", masked[0].StripeKey)
	}
	if masked[0].StripeCurrency != "usd" || masked[0].UnitAmountCents != 50 {
		t.Errorf("record stripe fields = %q %d", masked[0].StripeCurrency, masked[0].UnitAmountCents)
	}
	r = adminReq(t, "GET", ts.URL, "/api/tokens?reveal=1", nil)
	revealRaw := bodyText(t, r)
	if !strings.Contains(revealRaw, recordKey) {
		t.Error("GET /api/tokens?reveal=1 does not show the stripe_key")
	}

	// The token record's stripe_key, currency and unit amount win over the
	// client's policy values.
	_, acc := dialAccepted(t, ts, registerMsg{
		Token: rec.Token, Name: "rekbot",
		Policy: policyMsg{Price: 2, Budget: 4, StripeKey: "rk_test_client_key_0000", Currency: "eur", UnitCents: 100},
	}, true, okResponse("ok"))
	host := acc.Host
	_, tun := statsFor(srv, host)
	info := tun.payInfo()
	if info.key != recordKey || info.currency != "usd" || info.unit != 50 || info.price != 2 || info.budget != 4 {
		t.Errorf("payInfo = %+v, want record key/usd/50", info)
	}
	// Pack = max(budget 4, price*10 20) = 20 credits * 50 usd cents = 1000.
	r = getNoFollow(t, ts.URL, host, "/_imok/pay", nil)
	if r.StatusCode != http.StatusSeeOther {
		t.Fatalf("pay: %d", r.StatusCode)
	}
	form := mock.lastForm(t)
	if got := mock.lastAuth(t); got != "Bearer "+recordKey {
		t.Errorf("Stripe auth = %q, want record key (not client key)", got)
	}
	if form.Get("line_items[0][price_data][currency]") != "usd" || form.Get("line_items[0][price_data][unit_amount]") != "1000" {
		t.Errorf("record stripe settings not used: currency=%q amount=%q", form.Get("line_items[0][price_data][currency]"), form.Get("line_items[0][price_data][unit_amount]"))
	}

	// A 402 paywall refusal is audited; the Stripe key never reaches the
	// audit log or the control-host surfaces.
	r = doReq(t, "GET", ts.URL, host, "/no-pass", "", map[string]string{"Accept": "application/json"})
	if r.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("no pass: %d", r.StatusCode)
	}
	bodyText(t, r)
	for _, tun2 := range srv.snapshotSessions() {
		tun2.conn.CloseNow()
	}
	deadlineWait(t, func() bool {
		b, _ := os.ReadFile(logPath)
		return strings.Contains(string(b), auditRequestDeny)
	})
	raw, _ := os.ReadFile(logPath)
	if strings.Contains(string(raw), recordKey) || strings.Contains(string(raw), "rk_test_") {
		t.Error("audit log contains a Stripe key")
	}
	for _, path := range []string{"/", "/requests.json"} {
		r = adminReq(t, "GET", ts.URL, path, nil)
		text := bodyText(t, r)
		if strings.Contains(text, recordKey) || strings.Contains(text, "rk_test_") {
			t.Errorf("control host %s leaks a Stripe key", path)
		}
	}
	// requests.json also has no stripe fields.
	r = adminReq(t, "GET", ts.URL, "/requests.json", nil)
	if strings.Contains(bodyText(t, r), "stripe") {
		t.Error("requests.json mentions stripe")
	}

	// Bad Stripe settings are rejected by the record validator.
	if _, err := store.create(tokenRecord{Label: "badkey", StripeKey: "sk_live_123"}); err == nil {
		t.Error("sk_live_ key accepted; want error")
	}
	if _, err := store.create(tokenRecord{Label: "badcur", StripeKey: "rk_test_x", StripeCurrency: "euro"}); err == nil {
		t.Error("bad currency accepted; want error")
	}
	if _, err := store.create(tokenRecord{Label: "badcents", StripeKey: "rk_test_x", UnitAmountCents: -1}); err == nil {
		t.Error("negative unit_amount_cents accepted; want error")
	}
}

func TestStripeCLIFlags(t *testing.T) {
	cfg, err := parseHTTPArgs([]string{"3000", "--stripe-key", "rk_test_abc", "--currency", "USD", "--unit-cents", "50", "--price", "2"})
	if err != nil {
		t.Fatalf("parseHTTPArgs: %v", err)
	}
	if cfg.stripeKey != "rk_test_abc" || cfg.currency != "usd" || cfg.unitCents != 50 || cfg.price != 2 {
		t.Errorf("cfg = %+v", cfg)
	}
	// Defaults: eur, 100 cents.
	cfg, err = parseHTTPArgs([]string{"3000"})
	if err != nil {
		t.Fatalf("parseHTTPArgs defaults: %v", err)
	}
	if cfg.currency != "eur" || cfg.unitCents != 100 || cfg.stripeKey != "" {
		t.Errorf("defaults = %+v", cfg)
	}
	for _, args := range [][]string{
		{"3000", "--stripe-key", "sk_live_abc"},
		{"3000", "--currency", "euro"},
		{"3000", "--unit-cents", "0"},
		{"3000", "--unit-cents", "abc"},
	} {
		if _, err := parseHTTPArgs(args); err == nil {
			t.Errorf("parseHTTPArgs(%v): no error", args)
		}
	}
	// The SDK policy message carries the Stripe fields.
	pm := policyMsg{Price: 2, StripeKey: "rk_test_abc", Currency: "eur", UnitCents: 50}
	var round map[string]any
	if err := json.Unmarshal(mustJSON(pm), &round); err != nil {
		t.Fatal(err)
	}
	if round["stripeKey"] != "rk_test_abc" || round["currency"] != "eur" || round["unitCents"] != float64(50) {
		t.Errorf("policy JSON = %v", round)
	}
}

// deadlineWait polls cond for up to 2 seconds.
func deadlineWait(t *testing.T, cond func() bool) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestStripePayRateLimited verifies that /_imok/pay sits behind the tunnel's
// per-IP token bucket: rapid hits get 429 before Stripe is called again.
func TestStripePayRateLimited(t *testing.T) {
	mock := newMockStripe(t)
	logPath := filepath.Join(t.TempDir(), "audit.jsonl")
	al, err := openAuditLog(logPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = al.Close() })
	srv, ts := newTestServer(t, func(s *Server) {
		s.rateLimit = 1
		s.rateBurst = 2
		s.audit = al
	})
	_, acc := dialAccepted(t, ts, registerMsg{
		Token:  "testtoken",
		Name:   "paylimit",
		Policy: policyMsg{Price: 2, Budget: 20, StripeKey: "rk_test_limitkey", Currency: "eur", UnitCents: 100},
	}, true, okResponse("ok"))
	host := acc.Host

	// Two quick requests fit in the burst: both redirect to Stripe.
	for i := 0; i < 2; i++ {
		r := getNoFollow(t, ts.URL, host, "/_imok/pay", nil)
		if r.StatusCode != http.StatusSeeOther {
			t.Fatalf("pay %d: %d, want 303", i, r.StatusCode)
		}
	}
	mock.mu.Lock()
	postsBefore := len(mock.forms)
	mock.mu.Unlock()
	if postsBefore != 2 {
		t.Fatalf("Stripe POSTs before limit = %d, want 2", postsBefore)
	}

	// The third rapid hit is refused by the tunnel rate limiter.
	r := getNoFollow(t, ts.URL, host, "/_imok/pay", nil)
	if r.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("rapid pay hit: %d, want 429", r.StatusCode)
	}
	if body := bodyText(t, r); !strings.Contains(body, "rate limit exceeded") {
		t.Errorf("429 body = %q, want rate limit exceeded", body)
	}
	mock.mu.Lock()
	postsAfter := len(mock.forms)
	mock.mu.Unlock()
	if postsAfter != postsBefore {
		t.Fatalf("Stripe POSTs after 429 = %d, want still %d (mock Stripe must not be called)", postsAfter, postsBefore)
	}

	// /_imok/unlock is behind the same limiter: it is also refused with 429
	// and never reaches Stripe.
	r = getNoFollow(t, ts.URL, host, "/_imok/unlock?session_id=cs_test_123", nil)
	if r.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("rapid unlock hit: %d, want 429", r.StatusCode)
	}
	bodyText(t, r)

	// The request log and audit trail record the 429 with decision rate_limited.
	srv.logMu.Lock()
	var denied bool
	for _, e := range srv.requests {
		if e.Status == http.StatusTooManyRequests && e.Path == "/_imok/pay" {
			denied = true
		}
	}
	srv.logMu.Unlock()
	if !denied {
		t.Error("no 429 request log entry for /_imok/pay")
	}
	raw, _ := os.ReadFile(logPath)
	var auditHit bool
	for _, ln := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if ln == "" {
			continue
		}
		var ev auditEvent
		if err := json.Unmarshal([]byte(ln), &ev); err != nil {
			t.Fatalf("audit line not JSON: %q", ln)
		}
		if ev.Event == auditRequestDeny && ev.Path == "/_imok/pay" && ev.Status == http.StatusTooManyRequests && ev.Decision == auditDecisionRate {
			auditHit = true
		}
	}
	if !auditHit {
		t.Errorf("no audit request_denied/rate_limited line for /_imok/pay 429; log=%s", string(raw))
	}
	if strings.Contains(string(raw), "rk_test_limitkey") {
		t.Error("audit log leaks the Stripe key")
	}
}

// paidPass runs /_imok/pay and /_imok/unlock on host and returns the minted
// pass and the redeemed Stripe session id. The mock marks sessions paid on
// creation, so unlock succeeds. The tunnel policy must use budget 20.
func paidPass(t *testing.T, ts *httptest.Server, host string) (pass, sid string) {
	t.Helper()
	r := getNoFollow(t, ts.URL, host, "/_imok/pay", nil)
	if r.StatusCode != http.StatusSeeOther {
		t.Fatalf("pay: %d, want 303 (%s)", r.StatusCode, bodyText(t, r))
	}
	loc := r.Header.Get("Location")
	sid = loc[strings.LastIndex(loc, "/")+1:]
	if !strings.HasPrefix(sid, "cs_test_") {
		t.Fatalf("pay Location = %q, no session id", loc)
	}
	r = doReq(t, "GET", ts.URL, host, "/_imok/unlock?session_id="+sid, "", map[string]string{"Accept": "application/json"})
	if r.StatusCode != http.StatusOK {
		t.Fatalf("unlock %s: %d (%s)", sid, r.StatusCode, bodyText(t, r))
	}
	var out struct {
		Pass    string `json:"pass"`
		Credits int    `json:"credits"`
	}
	if err := json.Unmarshal([]byte(bodyText(t, r)), &out); err != nil {
		t.Fatalf("unlock JSON: %v", err)
	}
	if out.Pass == "" || out.Credits != 20 {
		t.Fatalf("unlock = %+v, want pass and 20 credits", out)
	}
	return out.Pass, sid
}

// TestStripePassPersistsAcrossReconnectAndReload verifies that a visitor pass
// survives a tunnel reconnect on the same host and a server reload from
// --passes-file, and that a redeemed Stripe session id cannot be replayed.
func TestStripePassPersistsAcrossReconnectAndReload(t *testing.T) {
	newMockStripe(t)
	passesFile := filepath.Join(t.TempDir(), "passes.json")
	policy := policyMsg{Price: 2, Budget: 20, StripeKey: "rk_test_passkey", Currency: "eur", UnitCents: 100}
	withPassStore := func(s *Server) {
		ps, err := openPassStore(passesFile)
		if err != nil {
			t.Fatalf("openPassStore: %v", err)
		}
		s.passes = ps
	}

	srv1, ts1 := newTestServer(t, withPassStore)
	fc1, acc := dialAccepted(t, ts1, registerMsg{Token: "testtoken", Name: "stripepass", Policy: policy}, true, okResponse("first"))
	host := acc.Host
	pass, sid := paidPass(t, ts1, host)
	if got := srv1.passes.balance(host, pass); got != 20 {
		t.Fatalf("balance after mint = %d, want 20", got)
	}

	// Spend one request on the first tunnel connection.
	r := doReq(t, "GET", ts1.URL, host, "/one", "", map[string]string{"Authorization": "Bearer " + pass})
	if r.StatusCode != http.StatusOK {
		t.Fatalf("first paid request: %d, want 200", r.StatusCode)
	}
	bodyText(t, r)
	if got := srv1.passes.balance(host, pass); got != 18 {
		t.Fatalf("balance after one request = %d, want 18", got)
	}

	// The pass file is written atomically with mode 0600.
	st, err := os.Stat(passesFile)
	if err != nil {
		t.Fatalf("stat passes file: %v", err)
	}
	if perm := st.Mode().Perm(); perm != 0600 {
		t.Errorf("passes file mode = %o, want 600", perm)
	}

	// Close the tunnel and reconnect the same host: the pass still works.
	fc1.conn.CloseNow()
	deadlineWait(t, func() bool {
		srv1.mu.Lock()
		defer srv1.mu.Unlock()
		return srv1.tunnels[host] == nil
	})
	fc2, acc2 := dialAccepted(t, ts1, registerMsg{Token: "testtoken", Name: "stripepass", Policy: policy}, true, okResponse("second"))
	if acc2.Host != host {
		t.Fatalf("reconnected host = %q, want %q", acc2.Host, host)
	}
	r = doReq(t, "GET", ts1.URL, host, "/two", "", map[string]string{"Cookie": "imok_pass=" + pass})
	if r.StatusCode != http.StatusOK {
		t.Fatalf("request after reconnect: %d, want 200", r.StatusCode)
	}
	if got := bodyText(t, r); got != "second" {
		t.Errorf("body after reconnect = %q, want second", got)
	}
	if got := srv1.passes.balance(host, pass); got != 16 {
		t.Fatalf("balance after reconnect = %d, want 16", got)
	}
	r = doReq(t, "GET", ts1.URL, host, "/_imok/unlock?session_id="+sid, "", nil)
	if r.StatusCode != http.StatusConflict {
		t.Fatalf("replay after reconnect: %d, want 409", r.StatusCode)
	}
	bodyText(t, r)

	// Stop the first server and start a fresh one from the same passes file:
	// the remaining credits and the redeemed session id both survive.
	fc2.conn.CloseNow()
	ts1.Close()
	srv2, ts2 := newTestServer(t, withPassStore)
	if srv2 == srv1 {
		t.Fatal("reload reused the same server")
	}
	fc3, acc3 := dialAccepted(t, ts2, registerMsg{Token: "testtoken", Name: "stripepass", Policy: policy}, true, okResponse("after-reload"))
	t.Cleanup(func() { fc3.conn.CloseNow() })
	if acc3.Host != host {
		t.Fatalf("reloaded host = %q, want %q", acc3.Host, host)
	}
	r = doReq(t, "GET", ts2.URL, host, "/three", "", map[string]string{"Authorization": "Bearer " + pass})
	if r.StatusCode != http.StatusOK {
		t.Fatalf("request after reload: %d, want 200", r.StatusCode)
	}
	if got := bodyText(t, r); got != "after-reload" {
		t.Errorf("body after reload = %q, want after-reload", got)
	}
	if got := srv2.passes.balance(host, pass); got != 14 {
		t.Fatalf("balance after reload = %d, want 14", got)
	}
	r = doReq(t, "GET", ts2.URL, host, "/_imok/unlock?session_id="+sid, "", nil)
	if r.StatusCode != http.StatusConflict {
		t.Fatalf("replay after reload: %d, want 409", r.StatusCode)
	}
	bodyText(t, r)
}

// TestStripeRefundOnLocalFailure verifies that a 5xx answer or an offline
// tunnel refunds the charged credits in two-way mode, while a one-way diode
// request keeps the charge.
func TestStripeRefundOnLocalFailure(t *testing.T) {
	newMockStripe(t)
	srv, ts := newTestServer(t, nil)
	policy := policyMsg{Price: 2, Budget: 20, StripeKey: "rk_test_refundkey", Currency: "eur", UnitCents: 100}

	// 500 response from the local app.
	resp500 := "HTTP/1.1 500 Internal Server Error\r\nContent-Type: text/plain\r\nContent-Length: 3\r\nConnection: close\r\n\r\nbad"
	_, acc := dialAccepted(t, ts, registerMsg{Token: "testtoken", Name: "refund500", Policy: policy}, true, resp500)
	host := acc.Host
	pass, _ := paidPass(t, ts, host)
	r := doReq(t, "GET", ts.URL, host, "/fail500", "", map[string]string{"Authorization": "Bearer " + pass})
	if r.StatusCode != http.StatusInternalServerError {
		t.Fatalf("local 500: %d, want 500", r.StatusCode)
	}
	if got := bodyText(t, r); got != "bad" {
		t.Errorf("local 500 body = %q, want bad", got)
	}
	if got := srv.passes.balance(host, pass); got != 20 {
		t.Errorf("balance after local 500 = %d, want 20 (refund)", got)
	}
	if got := r.Header.Get("X-Imok-Cost"); got != "" {
		t.Errorf("X-Imok-Cost on refunded 500 = %q, want empty", got)
	}

	// Offline local app: the tunnel closes while the request waits, so the
	// visitor gets 502 and the credits come back.
	fc, acc2 := dialAccepted(t, ts, registerMsg{Token: "testtoken", Name: "refund502", Policy: policy}, false, "")
	host2 := acc2.Host
	pass2, _ := paidPass(t, ts, host2)
	statusCh := make(chan int, 1)
	errCh := make(chan error, 1)
	go func() {
		req, err := http.NewRequest("GET", ts.URL+"/offline", nil)
		if err != nil {
			errCh <- err
			return
		}
		req.Host = host2
		req.Header.Set("Authorization", "Bearer "+pass2)
		c := &http.Client{Timeout: 5 * time.Second}
		resp, err := c.Do(req)
		if err != nil {
			errCh <- err
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		statusCh <- resp.StatusCode
	}()
	deadlineWait(t, func() bool {
		fc.mu.Lock()
		defer fc.mu.Unlock()
		for _, b := range fc.requests {
			if bytes.Contains(b.Bytes(), []byte("\r\n\r\n")) {
				return true
			}
		}
		return false
	})
	fc.conn.CloseNow()
	select {
	case err := <-errCh:
		t.Fatalf("offline request failed: %v", err)
	case got := <-statusCh:
		if got != http.StatusBadGateway {
			t.Fatalf("offline local app: %d, want 502", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("offline request timed out")
	}
	if got := srv.passes.balance(host2, pass2); got != 20 {
		t.Errorf("balance after offline 502 = %d, want 20 (refund)", got)
	}

	// One-way diode mode keeps the charge: 202 was accepted at the edge.
	diodePolicy := policy
	diodePolicy.OneWay = true
	_, accD := dialAccepted(t, ts, registerMsg{Token: "testtoken", Name: "refunddiode", Policy: diodePolicy}, false, "")
	passD, _ := paidPass(t, ts, accD.Host)
	r = doReq(t, "GET", ts.URL, accD.Host, "/diode", "", map[string]string{"Authorization": "Bearer " + passD})
	if r.StatusCode != http.StatusAccepted {
		t.Fatalf("diode request: %d, want 202", r.StatusCode)
	}
	bodyText(t, r)
	if got := srv.passes.balance(accD.Host, passD); got != 18 {
		t.Errorf("balance after diode 202 = %d, want 18 (no refund)", got)
	}
}
