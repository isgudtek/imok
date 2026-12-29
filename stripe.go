package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Thin Stripe client for the 402 paywall. Only net/http, net/url and
// encoding/json are used: no Stripe SDK, no third-party payment library.
//
// stripeAPIBase points at the Stripe API. Tests replace it with an httptest
// server URL (stripe_test.go). The real API host is api.stripe.com.
// IMOK_STRIPE_API_BASE overrides it for local demos with a mock Stripe server.
var stripeAPIBase = func() string {
	if v := strings.TrimSpace(os.Getenv("IMOK_STRIPE_API_BASE")); v != "" {
		return v
	}
	return "https://api.stripe.com"
}()

var stripeHTTPClient = &http.Client{Timeout: 20 * time.Second}

// stripeError is the error message from a Stripe error response body.
func stripeError(body []byte, status int) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error.Message != "" {
		return fmt.Sprintf("stripe %d: %s", status, e.Error.Message)
	}
	msg := strings.TrimSpace(string(body))
	if len(msg) > 200 {
		msg = msg[:200]
	}
	if msg == "" {
		msg = http.StatusText(status)
	}
	return fmt.Sprintf("stripe %d: %s", status, msg)
}

// createCheckoutSession starts a Stripe Checkout payment for a pack of
// credits for one tunnel host. It asks Stripe for a host-only payment link:
// mode=payment, one line item whose unit amount is credits*unitCents in
// currency, quantity 1, metadata tunnel_host and credits.
//
// It returns the Checkout URL the visitor must be sent to and the session id
// that /_imok/unlock later verifies.
func createCheckoutSession(stripeKey, successURL, cancelURL, tunnelHost, currency string, credits, unitCents int) (checkoutURL, sessionID string, err error) {
	if stripeKey == "" {
		return "", "", errors.New("missing stripe key")
	}
	if credits <= 0 {
		return "", "", fmt.Errorf("bad credits: %d", credits)
	}
	if unitCents <= 0 {
		return "", "", fmt.Errorf("bad unit amount: %d", unitCents)
	}
	currency = normalizeCurrency(currency)
	if currency == "" {
		currency = "eur"
	}
	if successURL == "" || cancelURL == "" || tunnelHost == "" {
		return "", "", errors.New("missing checkout URLs or tunnel host")
	}
	amount := int64(credits) * int64(unitCents)
	form := url.Values{}
	form.Set("mode", "payment")
	form.Set("success_url", successURL)
	form.Set("cancel_url", cancelURL)
	form.Set("line_items[0][price_data][currency]", currency)
	form.Set("line_items[0][price_data][product_data][name]", "imok credits for "+tunnelHost)
	form.Set("line_items[0][price_data][unit_amount]", strconv.FormatInt(amount, 10))
	form.Set("line_items[0][quantity]", "1")
	form.Set("metadata[tunnel_host]", tunnelHost)
	form.Set("metadata[credits]", strconv.Itoa(credits))

	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(stripeAPIBase, "/")+"/v1/checkout/sessions", strings.NewReader(form.Encode()))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Authorization", "Bearer "+stripeKey)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := stripeHTTPClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("stripe checkout: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return "", "", errors.New(stripeError(body, resp.StatusCode))
	}
	var out struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", "", fmt.Errorf("stripe checkout reply: %w", err)
	}
	if out.URL == "" || out.ID == "" {
		return "", "", errors.New("stripe checkout reply has no url or id")
	}
	return out.URL, out.ID, nil
}

// verifyCheckoutSession fetches one Checkout Session from Stripe and reports
// whether it is paid and how many credits were bought (metadata[credits]).
// credits is 0 when the session is not paid or the metadata is missing.
func verifyCheckoutSession(stripeKey, sessionID string) (paid bool, credits int, err error) {
	if stripeKey == "" {
		return false, 0, errors.New("missing stripe key")
	}
	if strings.TrimSpace(sessionID) == "" {
		return false, 0, errors.New("missing session id")
	}
	u := strings.TrimRight(stripeAPIBase, "/") + "/v1/checkout/sessions/" + url.PathEscape(sessionID)
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return false, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+stripeKey)

	resp, err := stripeHTTPClient.Do(req)
	if err != nil {
		return false, 0, fmt.Errorf("stripe verify: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return false, 0, errors.New(stripeError(body, resp.StatusCode))
	}
	var out struct {
		PaymentStatus string            `json:"payment_status"`
		Metadata      map[string]string `json:"metadata"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return false, 0, fmt.Errorf("stripe verify reply: %w", err)
	}
	if out.PaymentStatus != "paid" {
		return false, 0, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(out.Metadata["credits"]))
	if err != nil || n <= 0 {
		return false, 0, errors.New("paid session has no valid credits metadata")
	}
	return true, n, nil
}
