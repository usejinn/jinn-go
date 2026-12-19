package jinn

import (
	"testing"
)

func TestTunnelFramesAndURL(t *testing.T) {
	tkt := TunnelTicket{Ticket: "tkt_abc", RelayURL: "wss://ssh.usejinn.com/tunnel"}
	if got := tkt.URL(); got != "wss://ssh.usejinn.com/tunnel?ticket=tkt_abc" {
		t.Fatalf("URL = %q", got)
	}

	open := EncodeTunnelOpen(42, 3000)
	kind, sid, data, err := DecodeTunnelFrame(open)
	if err != nil || kind != TunnelOpen || sid != 42 {
		t.Fatalf("decode open: kind=%d sid=%d err=%v", kind, sid, err)
	}
	port, err := DecodeTunnelOpen(data)
	if err != nil || port != 3000 {
		t.Fatalf("decode open port: %d %v", port, err)
	}

	win := EncodeTunnelWindow(42, 65536)
	kind, sid, data, err = DecodeTunnelFrame(win)
	if err != nil || kind != TunnelWindow || sid != 42 {
		t.Fatalf("decode window: kind=%d sid=%d err=%v", kind, sid, err)
	}
	delta, err := DecodeTunnelWindow(data)
	if err != nil || delta != 65536 {
		t.Fatalf("decode window delta: %d %v", delta, err)
	}

	if _, _, _, err := DecodeTunnelFrame([]byte{1, 2, 3}); err == nil {
		t.Fatal("accepted short tunnel frame")
	}
	if _, err := DecodeTunnelOpen([]byte{0, 0}); err == nil {
		t.Fatal("accepted port 0")
	}
	if _, err := DecodeTunnelWindow([]byte{0, 0, 0, 0}); err == nil {
		t.Fatal("accepted zero window delta")
	}
}
