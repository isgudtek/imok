package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"
	"time"

	sdk "imok/pkg/imok"
)

// imok mcp is a small Model Context Protocol server over stdio: one JSON-RPC
// 2.0 message per line. It exposes three tools to an agent:
//
//	open_tunnel   start an ephemeral, one-way tunnel to a local port
//	list_requests recent request metadata (method, path, status, time)
//	close_tunnel  stop the tunnel now
//
// No external MCP library is used.

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type mcpContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpToolResult struct {
	Content []mcpContent `json:"content"`
	IsError bool         `json:"isError,omitempty"`
}

type mcpServer struct {
	in  io.Reader
	out io.Writer

	mu       sync.Mutex
	tunnel   *sdk.Tunnel
	cancel   context.CancelFunc
	tunnelID uint64
}

// runMCP runs the MCP server on stdin and stdout until stdin closes.
func runMCP(args []string) {
	s := &mcpServer{in: os.Stdin, out: os.Stdout}
	if err := s.serve(); err != nil {
		fmt.Fprintln(os.Stderr, "imok mcp:", err)
		os.Exit(1)
	}
}

func (s *mcpServer) serve() error {
	sc := bufio.NewScanner(s.in)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			s.write(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32700, Message: "parse error"}})
			continue
		}
		if len(req.ID) == 0 {
			// Notification (for example notifications/initialized): no reply.
			continue
		}
		result, rerr := s.handle(&req)
		resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
		if rerr != nil {
			resp.Error = rerr
		} else {
			resp.Result = result
		}
		s.write(resp)
	}
	if err := sc.Err(); err != nil {
		return err
	}
	// stdin closed: stop any open tunnel.
	s.closeActive()
	return nil
}

func (s *mcpServer) write(resp rpcResponse) {
	b, err := json.Marshal(resp)
	if err != nil {
		return
	}
	b = append(b, '\n')
	_, _ = s.out.Write(b)
}

func (s *mcpServer) handle(req *rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		ver := p.ProtocolVersion
		if ver == "" {
			ver = "2024-11-05"
		}
		return map[string]any{
			"protocolVersion": ver,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "imok", "version": version},
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": s.tools()}, nil
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &rpcError{Code: -32602, Message: "invalid params"}
		}
		return s.callTool(p.Name, p.Arguments), nil
	default:
		return nil, &rpcError{Code: -32601, Message: "method not found: " + req.Method}
	}
}

func (s *mcpServer) tools() []mcpTool {
	return []mcpTool{
		{
			Name: "open_tunnel",
			Description: "Start an ephemeral, auto-expiring one-way (diode) tunnel from a public HTTPS URL to a local HTTP port. " +
				"The visitor gets 202 at once; responses from the local app are discarded. Returns the public URL.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"port":    map[string]any{"type": "integer", "minimum": 1, "maximum": 65535, "description": "local port to forward to, on 127.0.0.1"},
					"ttl":     map[string]any{"type": "string", "description": "how long the tunnel lives, e.g. 5m or 1h", "default": "10m"},
					"one_way": map[string]any{"type": "boolean", "description": "discard local app responses (default true)"},
					"name":    map[string]any{"type": "string", "description": "optional subdomain (needs a token)"},
					"token":   map[string]any{"type": "string", "description": "optional tunnel token (default: IMOK_TOKEN env)"},
				},
				"required": []string{"port"},
			},
		},
		{
			Name:        "list_requests",
			Description: "Return recent sanitized request metadata (time, method, path, status) received on the open tunnel. No headers or bodies.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			Name:        "close_tunnel",
			Description: "Stop the open tunnel now.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		},
	}
}

func toolError(msg string) mcpToolResult {
	return mcpToolResult{Content: []mcpContent{{Type: "text", Text: msg}}, IsError: true}
}

func toolText(msg string) mcpToolResult {
	return mcpToolResult{Content: []mcpContent{{Type: "text", Text: msg}}}
}

func (s *mcpServer) callTool(name string, args map[string]any) mcpToolResult {
	switch name {
	case "open_tunnel":
		return s.openTunnel(args)
	case "list_requests":
		return s.listRequests()
	case "close_tunnel":
		if !s.closeActive() {
			return toolText("no tunnel is open")
		}
		return toolText("tunnel closed")
	default:
		return toolError("unknown tool: " + name)
	}
}

func argInt(args map[string]any, key string) (int, bool) {
	v, ok := args[key]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return int(n), true
	case string:
		i, err := strconv.Atoi(n)
		return i, err == nil
	}
	return 0, false
}

func argString(args map[string]any, key string) string {
	if v, ok := args[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func argBool(args map[string]any, key string, def bool) bool {
	v, ok := args[key]
	if !ok {
		return def
	}
	switch b := v.(type) {
	case bool:
		return b
	case string:
		if b == "true" || b == "yes" || b == "1" {
			return true
		}
		if b == "false" || b == "no" || b == "0" {
			return false
		}
	}
	return def
}

func (s *mcpServer) openTunnel(args map[string]any) mcpToolResult {
	port, ok := argInt(args, "port")
	if !ok || port < 1 || port > 65535 {
		return toolError("open_tunnel needs a port from 1 to 65535")
	}
	ttl := 10 * time.Minute
	if v := argString(args, "ttl"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return toolError("bad ttl: use a duration such as 5m or 1h")
		}
		ttl = d
	}
	oneWay := argBool(args, "one_way", true)
	token := argString(args, "token")
	if token == "" {
		token = os.Getenv("IMOK_TOKEN")
	}
	serverURL := os.Getenv("IMOK_SERVER")

	s.mu.Lock()
	if s.tunnel != nil && s.cancel != nil {
		select {
		case <-s.tunnel.Done():
			s.tunnel, s.cancel = nil, nil
		default:
			s.mu.Unlock()
			return toolError("a tunnel is already open; call close_tunnel first")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), ttl)
	s.mu.Unlock()

	t, err := sdk.Listen(ctx, sdk.Config{
		LocalAddr: fmt.Sprintf("127.0.0.1:%d", port),
		ServerURL: serverURL,
		Token:     token,
		Name:      argString(args, "name"),
		OneWay:    oneWay,
	})
	if err != nil {
		cancel()
		return toolError("open_tunnel failed: " + err.Error())
	}

	s.mu.Lock()
	s.tunnel, s.cancel = t, cancel
	s.tunnelID++
	id := s.tunnelID
	s.mu.Unlock()

	// When the TTL ends (or the tunnel closes), forget it.
	go func() {
		<-t.Done()
		s.mu.Lock()
		if s.tunnelID == id {
			s.tunnel, s.cancel = nil, nil
		}
		s.mu.Unlock()
	}()

	mode := "two-way"
	if oneWay {
		mode = "one-way diode"
	}
	extra := ""
	if t.Sandbox {
		extra = " · anonymous sandbox (random name, 15m, 50 requests, 5 MB)"
	}
	return toolText(fmt.Sprintf("Tunnel open: %s -> http://127.0.0.1:%d (%s, TTL %s, id %d)%s", t.URL, port, mode, ttl, id, extra))
}

func (s *mcpServer) listRequests() mcpToolResult {
	s.mu.Lock()
	t := s.tunnel
	s.mu.Unlock()
	if t == nil {
		return toolError("no tunnel is open")
	}
	type item struct {
		Time   string `json:"time"`
		Method string `json:"method"`
		Path   string `json:"path"`
		Status int    `json:"status"`
	}
	reqs := t.Requests()
	items := make([]item, 0, len(reqs))
	for _, r := range reqs {
		items = append(items, item{
			Time:   r.Time.UTC().Format(time.RFC3339),
			Method: r.Method,
			Path:   r.Path,
			Status: r.Status,
		})
	}
	b, _ := json.Marshal(items)
	return toolText(string(b))
}

// closeActive closes the open tunnel. It reports whether one was open.
func (s *mcpServer) closeActive() bool {
	s.mu.Lock()
	t, cancel := s.tunnel, s.cancel
	s.tunnel, s.cancel = nil, nil
	s.mu.Unlock()
	if t == nil {
		return false
	}
	if cancel != nil {
		cancel()
	}
	_ = t.Close()
	return true
}
