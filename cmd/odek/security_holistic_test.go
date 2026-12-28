package main

import (
	"context"
	"net"
	"testing"
)

func TestExtractUntrustedAllNotBlindedByUnclosedFakeOpener(t *testing.T) {
	real := wrapUntrusted(context.Background(), "doc.txt", "secret payload")
	combined := `<untrusted_content_0 source="fake"> prefix ` + real
	bodies, sources := extractUntrustedAll(combined)
	if len(bodies) != 1 || bodies[0] != "secret payload" {
		t.Fatalf("extractUntrustedAll blinded by unclosed fake opener: bodies=%q sources=%q", bodies, sources)
	}
	if !hasUntrustedWrapper(combined) {
		t.Fatal("hasUntrustedWrapper returned false when preceded by unclosed fake opener")
	}
}

func TestSSRFGuardedDialAllowedHostsCaseInsensitive(t *testing.T) {
	dialed := ""
	base := func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed = addr
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}
	lookup := func(_ context.Context, host string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("10.0.0.5")}}, nil
	}
	dial := ssrfGuardedDial(base, lookup, "SearXNG.Example.COM")
	conn, err := dial(context.Background(), "tcp", "searxng.example.com:8080")
	if err != nil {
		t.Fatalf("allowed host rejected due to case mismatch: %v", err)
	}
	_ = conn.Close()
	if dialed == "" {
		t.Fatal("base dialer was not invoked")
	}
}
