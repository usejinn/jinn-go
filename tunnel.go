package jinn

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
)

// Binary tunnel frame kinds carried over TLS WebSocket to wss://ssh.usejinn.com/tunnel.
// Every message has a 5-byte header: [kind:1][streamID:4 big-endian][payload...].
const (
	TunnelOpen       = byte(1) // client -> relay: [remotePort:2 big-endian]
	TunnelOpenOK     = byte(2) // relay -> client: stream connected
	TunnelOpenErr    = byte(3) // relay -> client: UTF-8 error message
	TunnelData       = byte(4) // bidirectional: raw TCP stream bytes
	TunnelCloseWrite = byte(5) // bidirectional: half-close (EOF)
	TunnelClose      = byte(6) // bidirectional: full stream teardown
	TunnelWindow     = byte(7) // bidirectional: [delta:4 big-endian] receive window credit
)

const (
	// TunnelFrameHeaderBytes is the fixed header size ([kind:1][streamID:4]).
	TunnelFrameHeaderBytes = 5
	// TunnelMaxChunk bounds one TunnelData frame's payload (fits inside 64 KiB WS limit).
	TunnelMaxChunk = 32 << 10
	// TunnelInitialWindow is the initial per-stream flow-control credit in bytes.
	TunnelInitialWindow = 256 << 10
	// TunnelWindowStep is the consumed-byte threshold before emitting a TunnelWindow credit.
	TunnelWindowStep = 64 << 10
)

// TunnelRequest optionally selects the Linux user inside the VM (default "jinn").
type TunnelRequest struct {
	User string `json:"user,omitempty"`
}

// TunnelTicket is a single-use short-lived ticket for opening a multiplexed
// loopback TCP tunnel session through ssh.usejinn.com/tunnel.
type TunnelTicket struct {
	Ticket   string `json:"ticket"`
	RelayURL string `json:"relay_url"`
}

// URL returns the full WebSocket URL including the single-use ticket.
func (t TunnelTicket) URL() string {
	q := url.Values{"ticket": {t.Ticket}}
	return t.RelayURL + "?" + q.Encode()
}

// OpenTunnel requests a single-use tunnel ticket for an active run (default user jinn).
func (c *Client) OpenTunnel(ctx context.Context, run string) (TunnelTicket, error) {
	return c.OpenTunnelWith(ctx, run, TunnelRequest{})
}

// OpenTunnelWith requests a single-use tunnel ticket for an active run with options.
func (c *Client) OpenTunnelWith(ctx context.Context, run string, req TunnelRequest) (TunnelTicket, error) {
	var body any
	if req != (TunnelRequest{}) {
		body = req
	}
	var t TunnelTicket
	return t, c.do(ctx, "POST", "/v1/runs/"+url.PathEscape(run)+"/tunnel", body, &t)
}

// OpenMachineTunnel requests a single-use tunnel ticket for a running machine (default user jinn).
func (c *Client) OpenMachineTunnel(ctx context.Context, machine string) (TunnelTicket, error) {
	return c.OpenMachineTunnelWith(ctx, machine, TunnelRequest{})
}

// OpenMachineTunnelWith requests a single-use tunnel ticket for a running machine with options.
func (c *Client) OpenMachineTunnelWith(ctx context.Context, machine string, req TunnelRequest) (TunnelTicket, error) {
	var body any
	if req != (TunnelRequest{}) {
		body = req
	}
	var t TunnelTicket
	return t, c.do(ctx, "POST", "/v1/machines/"+url.PathEscape(machine)+"/tunnel", body, &t)
}

// EncodeTunnelFrame encodes one binary tunnel frame ([kind:1][streamID:4][data...]).
func EncodeTunnelFrame(kind byte, streamID uint32, data []byte) []byte {
	f := make([]byte, TunnelFrameHeaderBytes+len(data))
	f[0] = kind
	binary.BigEndian.PutUint32(f[1:5], streamID)
	copy(f[5:], data)
	return f
}

// DecodeTunnelFrame splits a binary tunnel WebSocket message into kind, streamID, and payload.
func DecodeTunnelFrame(frame []byte) (kind byte, streamID uint32, data []byte, err error) {
	if len(frame) < TunnelFrameHeaderBytes {
		return 0, 0, nil, errors.New("tunnel: short frame")
	}
	return frame[0], binary.BigEndian.Uint32(frame[1:5]), frame[5:], nil
}

// EncodeTunnelOpen encodes a TunnelOpen frame targeting remotePort on the VM's loopback.
func EncodeTunnelOpen(streamID uint32, remotePort uint16) []byte {
	var p [2]byte
	binary.BigEndian.PutUint16(p[:], remotePort)
	return EncodeTunnelFrame(TunnelOpen, streamID, p[:])
}

// DecodeTunnelOpen parses the 2-byte remote port payload of a TunnelOpen frame.
func DecodeTunnelOpen(payload []byte) (uint16, error) {
	if len(payload) != 2 {
		return 0, fmt.Errorf("tunnel: invalid open payload length %d", len(payload))
	}
	port := binary.BigEndian.Uint16(payload)
	if port == 0 {
		return 0, errors.New("tunnel: remote port must be 1..65535")
	}
	return port, nil
}

// EncodeTunnelWindow encodes a TunnelWindow credit frame.
func EncodeTunnelWindow(streamID uint32, delta uint32) []byte {
	var p [4]byte
	binary.BigEndian.PutUint32(p[:], delta)
	return EncodeTunnelFrame(TunnelWindow, streamID, p[:])
}

// DecodeTunnelWindow parses the 4-byte credit delta of a TunnelWindow frame.
func DecodeTunnelWindow(payload []byte) (uint32, error) {
	if len(payload) != 4 {
		return 0, fmt.Errorf("tunnel: invalid window payload length %d", len(payload))
	}
	delta := binary.BigEndian.Uint32(payload)
	if delta == 0 {
		return 0, errors.New("tunnel: zero window delta")
	}
	return delta, nil
}
