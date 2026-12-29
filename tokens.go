package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Token records are sold packages: one token bound to a label, optional
// vanity names/domains, optional ceilings, and optional enterprise policy
// locks. They live in one JSON file (atomic write) and in memory.

const tokenPrefix = "imok_live_"

// tokenRecord is the on-disk and API schema. Keep the JSON tags stable.
type tokenRecord struct {
	Token          string   `json:"token"`
	Label          string   `json:"label"`
	AllowedNames   []string `json:"allowed_names"`
	AllowedDomains []string `json:"allowed_domains"`
	MaxLifetime    string   `json:"max_lifetime"`
	MaxRequests    uint64   `json:"max_requests"`
	MaxBytes       int64    `json:"max_bytes"`
	ForceOneWay    bool     `json:"force_one_way"`
	ForceApprove   bool     `json:"force_approve"`
	// Stripe paywall: restricted key (rk_live_ / rk_test_), currency
	// (default eur) and the price of one credit in cents. The key is masked
	// in GET /api/tokens unless ?reveal=1, like Token.
	StripeKey       string    `json:"stripe_key,omitempty"`
	StripeCurrency  string    `json:"stripe_currency,omitempty"`
	UnitAmountCents int       `json:"unit_amount_cents,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
}

var (
	errTokenExists   = errors.New("token already exists")
	errTokenNotFound = errors.New("token not found")
)

type tokenStore struct {
	path string

	mu      sync.RWMutex
	byToken map[string]*tokenRecord
}

// openTokenStore loads path (a missing file is an empty store). The file must
// be valid JSON when it exists; a corrupt store is a startup error (fail shut).
func openTokenStore(path string) (*tokenStore, error) {
	s := &tokenStore{path: path, byToken: map[string]*tokenRecord{}}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *tokenStore) load() error {
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read token store: %w", err)
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return nil
	}
	var recs []tokenRecord
	if err := json.Unmarshal(b, &recs); err != nil {
		return fmt.Errorf("token store %s is not valid JSON: %w", s.path, err)
	}
	for i := range recs {
		rec := recs[i]
		if err := normalizeTokenRecord(&rec); err != nil {
			return fmt.Errorf("token store %s: record %d: %w", s.path, i, err)
		}
		s.byToken[rec.Token] = &rec
	}
	return nil
}

// saveLocked writes the whole store atomically: temp file in the same folder,
// fsync, rename over the old file, then fsync the folder. Caller holds mu.
func (s *tokenStore) saveLocked() error {
	recs := make([]tokenRecord, 0, len(s.byToken))
	for _, r := range s.byToken {
		recs = append(recs, *r)
	}
	sort.Slice(recs, func(i, j int) bool {
		if !recs[i].CreatedAt.Equal(recs[j].CreatedAt) {
			return recs[i].CreatedAt.Before(recs[j].CreatedAt)
		}
		return recs[i].Token < recs[j].Token
	})
	b, err := json.MarshalIndent(recs, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	dir := filepath.Dir(s.path)
	tmp, err := os.CreateTemp(dir, ".tokens-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		cleanup()
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// lookup finds a token with constant-time comparison of every stored token, so
// timing does not leak the secret. Nil means no such token.
func (s *tokenStore) lookup(token string) *tokenRecord {
	if token == "" {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var found *tokenRecord
	for k, r := range s.byToken {
		if subtle.ConstantTimeCompare([]byte(k), []byte(token)) == 1 {
			found = r
		}
	}
	if found == nil {
		return nil
	}
	cp := *found
	cp.AllowedNames = append([]string(nil), found.AllowedNames...)
	cp.AllowedDomains = append([]string(nil), found.AllowedDomains...)
	return &cp
}

// list returns all token records sorted by creation time.
func (s *tokenStore) list() []tokenRecord {
	s.mu.RLock()
	out := make([]tokenRecord, 0, len(s.byToken))
	for _, r := range s.byToken {
		cp := *r
		cp.AllowedNames = append([]string(nil), r.AllowedNames...)
		cp.AllowedDomains = append([]string(nil), r.AllowedDomains...)
		out = append(out, cp)
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].Token < out[j].Token
	})
	return out
}

// create validates, stores and persists a new record.
func (s *tokenStore) create(rec tokenRecord) (tokenRecord, error) {
	if rec.Token == "" {
		tok, err := newLiveToken()
		if err != nil {
			return tokenRecord{}, err
		}
		rec.Token = tok
	}
	if err := normalizeTokenRecord(&rec); err != nil {
		return tokenRecord{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.byToken[rec.Token]; exists {
		return tokenRecord{}, errTokenExists
	}
	cp := rec
	s.byToken[rec.Token] = &cp
	if err := s.saveLocked(); err != nil {
		delete(s.byToken, rec.Token)
		return tokenRecord{}, err
	}
	return rec, nil
}

// delete removes a token from memory and disk. It reports whether it existed.
func (s *tokenStore) delete(token string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, ok := s.byToken[token]
	if !ok {
		return false, nil
	}
	delete(s.byToken, token)
	if err := s.saveLocked(); err != nil {
		s.byToken[token] = old
		return false, err
	}
	return true, nil
}

// newLiveToken returns imok_live_<24 random bytes as hex>.
func newLiveToken() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate token: %w", err)
	}
	return tokenPrefix + hex.EncodeToString(b), nil
}

// normalizeDomain turns "https://Acme.com/path/" into "acme.com".
func normalizeDomain(d string) string {
	d = strings.TrimSpace(strings.ToLower(d))
	if i := strings.Index(d, "://"); i >= 0 {
		d = d[i+3:]
	}
	if i := strings.IndexAny(d, "/?#"); i >= 0 {
		d = d[:i]
	}
	if h, _, err := splitHostPortLoose(d); err == nil {
		d = h
	}
	return strings.TrimSuffix(d, ".")
}

// splitHostPortLoose drops a trailing port if present.
func splitHostPortLoose(d string) (string, string, error) {
	i := strings.LastIndex(d, ":")
	if i < 0 || strings.Contains(d[i+1:], ":") {
		return d, "", errors.New("no port")
	}
	if strings.Contains(d[:i], ":") {
		return d, "", errors.New("no port")
	}
	return d[:i], d[i+1:], nil
}

// normalizeTokenRecord trims and validates a record in place.
func normalizeTokenRecord(rec *tokenRecord) error {
	if rec.Token == "" {
		return errors.New("token is empty")
	}
	if len(rec.Token) < 8 || strings.ContainsAny(rec.Token, " \t\r\n/?#") {
		return errors.New("token must be at least 8 characters and contain no spaces, slashes, ? or #")
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	} else {
		rec.CreatedAt = rec.CreatedAt.UTC()
	}
	names := make([]string, 0, len(rec.AllowedNames))
	for _, n := range rec.AllowedNames {
		label := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(n)), ".")
		if i := strings.Index(label, "."); i > 0 {
			// Accept "name.base-domain" too: keep the first label.
			label = label[:i]
		}
		if !validLabel(label) {
			return fmt.Errorf("bad allowed name %q (use a-z, 0-9, -)", n)
		}
		if reservedNames[label] {
			return fmt.Errorf("allowed name is reserved: %s", label)
		}
		names = append(names, label)
	}
	rec.AllowedNames = names
	domains := make([]string, 0, len(rec.AllowedDomains))
	for _, d := range rec.AllowedDomains {
		nd := normalizeDomain(d)
		if !validDomain(nd) {
			return fmt.Errorf("bad allowed domain %q", d)
		}
		domains = append(domains, nd)
	}
	rec.AllowedDomains = domains
	rec.Label = strings.TrimSpace(rec.Label)
	if rec.MaxLifetime != "" {
		d, err := time.ParseDuration(rec.MaxLifetime)
		if err != nil || d < 0 {
			return fmt.Errorf("bad max_lifetime %q (use a duration such as 1h or 0s)", rec.MaxLifetime)
		}
	}
	if rec.MaxBytes < 0 {
		return errors.New("max_bytes must be 0 or more")
	}
	rec.StripeKey = strings.TrimSpace(rec.StripeKey)
	if rec.StripeKey != "" && !strings.HasPrefix(rec.StripeKey, "rk_live_") && !strings.HasPrefix(rec.StripeKey, "rk_test_") {
		return errors.New("stripe_key must be a restricted key (rk_live_... or rk_test_...)")
	}
	if strings.TrimSpace(rec.StripeCurrency) != "" {
		c := normalizeCurrency(rec.StripeCurrency)
		if c == "" {
			return fmt.Errorf("bad stripe_currency %q (use a 3-letter code such as eur or usd)", rec.StripeCurrency)
		}
		rec.StripeCurrency = c
	} else {
		rec.StripeCurrency = "eur"
	}
	if rec.UnitAmountCents < 0 {
		return errors.New("unit_amount_cents must be 0 or more")
	}
	return nil
}

// normalizeCurrency lowers and trims the currency, or returns "" when bad.
// An empty value is allowed (callers apply the "eur" default).
func normalizeCurrency(c string) string {
	c = strings.ToLower(strings.TrimSpace(c))
	if c == "" {
		return ""
	}
	if len(c) != 3 {
		return ""
	}
	for _, r := range c {
		if r < 'a' || r > 'z' {
			return ""
		}
	}
	return c
}

// tokenLifetime reads a record's max_lifetime ceiling (0 = none).
func (r *tokenRecord) tokenLifetime() time.Duration {
	if r == nil || r.MaxLifetime == "" {
		return 0
	}
	d, err := time.ParseDuration(r.MaxLifetime)
	if err != nil || d < 0 {
		return 0
	}
	return d
}

// maskToken hides the secret but keeps the last 4 characters.
func maskToken(t string) string {
	if len(t) <= 4 {
		return "…" + t
	}
	last := t[len(t)-4:]
	if strings.HasPrefix(t, tokenPrefix) {
		return tokenPrefix + "…" + last
	}
	return "…" + last
}
