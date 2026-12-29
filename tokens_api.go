package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/coder/websocket"
)

// Shop admin REST API on the control host (behind checkAdmin):
//
//	POST   /api/tokens           create a token (generates one if omitted)
//	GET    /api/tokens           list tokens (masked; ?reveal=1 for full values)
//	DELETE /api/tokens/{token}   revoke: remove from disk/memory, kick live tunnels

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) handleTokens(w http.ResponseWriter, r *http.Request) {
	if s.tokens == nil {
		http.Error(w, "token store not configured (use --tokens-file)", http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodGet:
		reveal := r.URL.Query().Get("reveal") == "1"
		list := s.tokens.list()
		if !reveal {
			for i := range list {
				list[i].Token = maskToken(list[i].Token)
				if list[i].StripeKey != "" {
					list[i].StripeKey = maskToken(list[i].StripeKey)
				}
			}
		}
		writeJSON(w, http.StatusOK, list)
	case http.MethodPost:
		var rec tokenRecord
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		if err := dec.Decode(&rec); err != nil {
			http.Error(w, "bad JSON body: "+err.Error(), http.StatusBadRequest)
			return
		}
		created, err := s.tokens.create(rec)
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, errTokenExists) {
				status = http.StatusConflict
			}
			http.Error(w, err.Error(), status)
			return
		}
		s.logger.Printf("token created: label=%q names=%v domains=%v", created.Label, created.AllowedNames, created.AllowedDomains)
		writeJSON(w, http.StatusCreated, created)
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleTokenByValue(w http.ResponseWriter, r *http.Request) {
	if s.tokens == nil {
		http.Error(w, "token store not configured (use --tokens-file)", http.StatusNotFound)
		return
	}
	token, err := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/api/tokens/"))
	if err != nil || token == "" {
		http.Error(w, "missing token", http.StatusBadRequest)
		return
	}
	if r.Method != http.MethodDelete {
		w.Header().Set("Allow", "DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ok, err := s.tokens.delete(token)
	if err != nil {
		http.Error(w, "could not save token store: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if !ok {
		http.Error(w, "token not found", http.StatusNotFound)
		return
	}
	n := s.kickToken(token)
	s.logger.Printf("token revoked: disconnected=%d", n)
	writeJSON(w, http.StatusOK, map[string]any{"revoked": true, "disconnected": n})
}

// kickToken closes every live tunnel that registered with token and reports
// how many it closed.
func (s *Server) kickToken(token string) int {
	s.mu.Lock()
	var victims []*tunnel
	for t := range s.sessions {
		if t.token == token {
			victims = append(victims, t)
		}
	}
	s.mu.Unlock()
	for _, t := range victims {
		_ = t.send(context.Background(), frameError, 0, []byte("token revoked"))
		t.conn.Close(websocket.StatusPolicyViolation, "token revoked")
		t.closeAll()
	}
	return len(victims)
}
