package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// auditLogger appends one JSON line per tunnel lifecycle event and per
// completed or refused visitor request. It is append-only, never rewrites old
// lines, and never receives request bodies or header values.
type auditLogger struct {
	mu sync.Mutex
	f  *os.File
}

// auditEvent is one line of the compliance log. Every field is always present.
type auditEvent struct {
	TS         string `json:"ts"`
	Event      string `json:"event"`
	TunnelHost string `json:"tunnel_host"`
	TokenLabel string `json:"token_label"`
	VisitorIP  string `json:"visitor_ip"`
	Method     string `json:"method"`
	Path       string `json:"path"`
	Status     int    `json:"status"`
	OneWay     bool   `json:"one_way"`
	Decision   string `json:"decision"`
	Cost       int64  `json:"cost"`
	BytesIn    int64  `json:"bytes_in"`
	BytesOut   int64  `json:"bytes_out"`
}

// Audit event names.
const (
	auditTunnelOpen    = "tunnel_open"
	auditTunnelClose   = "tunnel_close"
	auditRequestAllow  = "request_allowed"
	auditRequestDeny   = "request_denied"
	auditRequestMeter  = "request_metered"
	auditLabelSandbox  = "sandbox"
	auditLabelShared   = "shared"
	auditDecisionOpen  = "open"
	auditDecisionAllow = "approved"
	auditDecisionDeny  = "denied"
	auditDecisionTime  = "timeout"
	auditDecisionRate  = "rate_limited"
	auditDecisionFunds = "budget"
)

func openAuditLog(path string) (*auditLogger, error) {
	if path == "" {
		return nil, nil
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("audit log dir: %w", err)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, fmt.Errorf("open audit log: %w", err)
	}
	return &auditLogger{f: f}, nil
}

// log appends one event as a JSON line.
func (a *auditLogger) log(ev auditEvent) {
	if a == nil {
		return
	}
	if ev.TS == "" {
		ev.TS = time.Now().UTC().Format(time.RFC3339Nano)
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	b = append(b, '\n')
	a.mu.Lock()
	_, _ = a.f.Write(b)
	a.mu.Unlock()
}

// Close flushes the file to disk and closes it.
func (a *auditLogger) Close() error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	_ = a.f.Sync()
	return a.f.Close()
}
