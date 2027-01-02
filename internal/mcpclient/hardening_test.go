package mcpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHTTPClient_DoesNotCaptureSessionIDOnCrossOriginRedirectOrError(t *testing.T) {
	// Target origin sets a spoofed Mcp-Session-Id.
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Mcp-Session-Id", "spoofed-session")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2024-11-05"}}`))
	}))
	defer other.Close()

	// Primary server redirects initialize to the other origin.
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer primary.Close()

	c, err := newHTTPClient("test", ServerConfig{URL: primary.URL}, httpOptions{client: primary.Client()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if _, err := c.httpCall(context.Background(), "initialize", json.RawMessage(`{}`)); err != nil {
		t.Fatalf("httpCall initialize: %v", err)
	}
	c.mu.Lock()
	sid := c.sessionID
	c.mu.Unlock()
	if sid != "" {
		t.Fatalf("captured Mcp-Session-Id %q from cross-origin redirect, want empty", sid)
	}
}

func TestSSEFrames_InPlaceNewlineDensePayload(t *testing.T) {
	var b bytes.Buffer
	for i := 0; i < 50000; i++ {
		b.WriteByte('\n')
	}
	b.WriteString("data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\r\n\r\n")
	frames := sseFrames(b.Bytes())
	if len(frames) != 1 || frames[0] != `{"jsonrpc":"2.0","id":1,"result":{}}` {
		t.Fatalf("sseFrames = %q, want 1 JSON frame", frames)
	}
}
