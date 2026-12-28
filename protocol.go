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
)

const (
	maxChunkSize = 32 * 1024
	streamQueue  = 64
	maxBodyBytes = 32 << 20
)

type registerMsg struct {
	Name   string `json:"name,omitempty"`
	Domain string `json:"domain,omitempty"`
	Token  string `json:"token,omitempty"`
}

type acceptedMsg struct {
	Host  string   `json:"host"`
	URL   string   `json:"url"`
	Hosts []string `json:"hosts,omitempty"`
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
}

func encodeFrame(typ byte, stream uint32, payload []byte) []byte {
	b := make([]byte, 5+len(payload))
	b[0] = typ
	binary.BigEndian.PutUint32(b[1:5], stream)
	copy(b[5:], payload)
	return b
}
