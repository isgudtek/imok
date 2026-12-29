package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// passStore keeps visitor passes (keyed by tunnelHost + ":" + pass token) and
// redeemed Stripe Checkout session ids (global keys) on the Server. Without a
// path it lives in memory only; with --passes-file it is saved atomically on
// every mint, deduction or refund, so paying visitors keep their credits when
// a tunnel reconnects or the server restarts.
type passStore struct {
	path string

	mu           sync.Mutex
	passes       map[string]int64
	usedSessions map[string]bool
}

type passStoreFile struct {
	Passes       map[string]int64 `json:"passes"`
	UsedSessions map[string]bool  `json:"used_sessions"`
}

// openPassStore loads path (a missing or empty path is an empty store). A
// corrupt file is a startup error (fail shut).
func openPassStore(path string) (*passStore, error) {
	s := &passStore{
		path:         path,
		passes:       map[string]int64{},
		usedSessions: map[string]bool{},
	}
	if path == "" {
		return s, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read pass store: %w", err)
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return s, nil
	}
	var f passStoreFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("pass store %s is not valid JSON: %w", path, err)
	}
	for k, v := range f.Passes {
		if k == "" || v < 0 {
			return nil, fmt.Errorf("pass store %s has an invalid pass entry", path)
		}
		s.passes[k] = v
	}
	for sid, used := range f.UsedSessions {
		if sid != "" && used {
			s.usedSessions[sid] = true
		}
	}
	return s, nil
}

// passKey binds a pass token to one tunnel host.
func passKey(host, pass string) string {
	return host + ":" + pass
}

// saveLocked writes the whole store atomically: temp file in the same folder,
// fsync, rename over the old file, then fsync the folder. Caller holds mu.
func (s *passStore) saveLocked() error {
	if s.path == "" {
		return nil
	}
	b, err := json.MarshalIndent(passStoreFile{Passes: s.passes, UsedSessions: s.usedSessions}, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	dir := filepath.Dir(s.path)
	tmp, err := os.CreateTemp(dir, ".passes-*.tmp")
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

// balance returns the credits left on pass for host (0 when missing).
func (s *passStore) balance(host, pass string) int64 {
	if pass == "" {
		return 0
	}
	s.mu.Lock()
	rem := s.passes[passKey(host, pass)]
	s.mu.Unlock()
	return rem
}

// hasCredits reports whether pass holds at least need credits for host.
func (s *passStore) hasCredits(host, pass string, need int64) bool {
	if pass == "" {
		return false
	}
	s.mu.Lock()
	rem, ok := s.passes[passKey(host, pass)]
	s.mu.Unlock()
	return ok && rem >= need
}

// deduct takes cost credits from a pass for host. It returns false when the
// pass is missing or has too few credits. On a save error it rolls back.
func (s *passStore) deduct(host, pass string, cost int64) (bool, error) {
	if pass == "" {
		return false, nil
	}
	key := passKey(host, pass)
	s.mu.Lock()
	defer s.mu.Unlock()
	rem, ok := s.passes[key]
	if !ok || rem < cost {
		return false, nil
	}
	s.passes[key] = rem - cost
	if err := s.saveLocked(); err != nil {
		s.passes[key] = rem
		return false, err
	}
	return true, nil
}

// refund adds amount credits back to an existing pass for host. It returns an
// error when the pass is missing or the store cannot be saved.
func (s *passStore) refund(host, pass string, amount int64) error {
	if amount <= 0 {
		return nil
	}
	key := passKey(host, pass)
	s.mu.Lock()
	defer s.mu.Unlock()
	rem, ok := s.passes[key]
	if !ok {
		return errors.New("pass not found")
	}
	s.passes[key] = rem + amount
	if err := s.saveLocked(); err != nil {
		s.passes[key] = rem
		return err
	}
	return nil
}

// sessionRedeemed reports whether a Stripe Checkout session id was already
// exchanged for a pass on this server.
func (s *passStore) sessionRedeemed(sid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usedSessions[sid]
}

// redeem atomically marks sid as used and adds pass with credits for host. It
// returns false (and no error) when sid was already redeemed.
func (s *passStore) redeem(host, sid, pass string, credits int64) (bool, error) {
	key := passKey(host, pass)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.usedSessions[sid] {
		return false, nil
	}
	old, had := s.passes[key]
	s.usedSessions[sid] = true
	s.passes[key] = credits
	if err := s.saveLocked(); err != nil {
		delete(s.usedSessions, sid)
		if had {
			s.passes[key] = old
		} else {
			delete(s.passes, key)
		}
		return false, err
	}
	return true, nil
}
