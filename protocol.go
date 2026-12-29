package main

import "encoding/binary"

// Frame layout over the client WebSocket connection:
//
//	[1 byte type][4 bytes stream id][payload]
//
// One WebSocket connection carries all streams for one tunnel session.
const (
	frameRegister = 'R' // client -> server: JSON registerMsg (stream 0)
	frameAccepted = 'A' // server -> client: JSON acceptedMsg (stream 0)
	frameError    = 'E' // server -> client: text error (stream 0)
	frameNew      = 'N' // server -> client: open a new stream to the local port
	frameData     = 'D' // both ways: raw bytes for a stream
	frameClose    = 'C' // both ways: close a stream
	frameStatsReq = 'S' // client -> server: ask for live tunnel stats (stream 0)
	frameStats    = 'T' // server -> client: JSON statsMsg (stream 0)
	frameAsk      = 'Q' // server -> client: JSON askMsg: a visitor waits for the owner's OK (stream 0)
	frameAskDone  = 'q' // server -> client: JSON askDoneMsg: that pending request is resolved (stream 0)
	frameDecision = 'K' // client -> server: JSON decisionMsg: owner allows or denies (stream 0)
)

const (
	maxChunkSize = 32 * 1024
	streamQueue  = 64
	maxBodyBytes = 32 << 20
)

type registerMsg struct {
	Name   string    `json:"name,omitempty"`
	Domain string    `json:"domain,omitempty"`
	Token  string    `json:"token,omitempty"`
	Policy policyMsg `json:"policy,omitempty"`
}

// policyMsg is what the tunnel owner offers. The server enforces it for every
// visitor request.
//
//   - Access "open" serves everybody. Access "ask" sends each new request to
//     the owner first: the owner allows once, allows all for the session, or
//     denies.
//   - Price is the number of credits one allowed request costs. Budget is the
//     most credits visitors may spend through this tunnel. Zero means free or
//     no limit.
//   - MaxRequests and MaxBytes cap the total served requests and response
//     bytes. Zero means no limit.
type policyMsg struct {
	Access      string `json:"access,omitempty"`
	Price       int64  `json:"price,omitempty"`
	Budget      int64  `json:"budget,omitempty"`
	MaxRequests uint64 `json:"maxRequests,omitempty"`
	MaxBytes    int64  `json:"maxBytes,omitempty"`
	OneWay      bool   `json:"oneWay,omitempty"`
	// Stripe paywall: an optional restricted key (rk_live_ / rk_test_), the
	// currency (default eur) and the price of one credit in cents (default
	// 100). A token record's stripe_key takes precedence over this one.
	StripeKey string `json:"stripeKey,omitempty"`
	Currency  string `json:"currency,omitempty"`
	UnitCents int    `json:"unitCents,omitempty"`
}

// askMsg tells the client that a visitor request waits for the owner's OK.
type askMsg struct {
	ID     uint64 `json:"id"`
	Method string `json:"method"`
	Path   string `json:"path"`
	IP     string `json:"ip,omitempty"`
	Price  int64  `json:"price,omitempty"`
}

// askDoneMsg tells the client that a pending ask is over (approved, denied,
// timed out, or covered by an allow-all).
type askDoneMsg struct {
	ID     uint64 `json:"id"`
	Result string `json:"result"`
}

// decisionMsg is the owner's answer to one askMsg.
type decisionMsg struct {
	ID     uint64 `json:"id"`
	Allow  bool   `json:"allow"`
	Always bool   `json:"always,omitempty"`
}

type acceptedMsg struct {
	Host      string   `json:"host"`
	URL       string   `json:"url"`
	Hosts     []string `json:"hosts,omitempty"`
	Sandbox   bool     `json:"sandbox,omitempty"`
	ExpiresIn int64    `json:"expiresIn,omitempty"`
}

// statsMsg is the live view of one tunnel. Up counts request bytes from the
// browser to the local app; Down counts response bytes back to the browser.
type statsMsg struct {
	Total  uint64   `json:"total"`
	Active int64    `json:"active"`
	Up     int64    `json:"up"`
	Down   int64    `json:"down"`
	S2xx   uint64   `json:"s2xx"`
	S3xx   uint64   `json:"s3xx"`
	S4xx   uint64   `json:"s4xx"`
	S5xx   uint64   `json:"s5xx"`
	Recent []reqLog `json:"recent"`
	// ExpiresIn is the seconds left before the server closes this session.
	// Zero or missing means no limit.
	ExpiresIn int64 `json:"expiresIn,omitempty"`

	// Policy and meter of the tunnel, copied from the register message.
	Access      string `json:"access,omitempty"`
	Price       int64  `json:"price,omitempty"`
	Budget      int64  `json:"budget,omitempty"`
	Spent       int64  `json:"spent,omitempty"`
	Allowed     uint64 `json:"allowed,omitempty"`
	MaxRequests uint64 `json:"maxRequests,omitempty"`
	MaxBytes    int64  `json:"maxBytes,omitempty"`
	OneWay      bool   `json:"oneWay,omitempty"`
	Sandbox     bool   `json:"sandbox,omitempty"`
}

func encodeFrame(typ byte, stream uint32, payload []byte) []byte {
	b := make([]byte, 5+len(payload))
	b[0] = typ
	binary.BigEndian.PutUint32(b[1:5], stream)
	copy(b[5:], payload)
	return b
}
