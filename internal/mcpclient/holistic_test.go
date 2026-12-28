package mcpclient

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHTTPCallRejectsJSONRPCRequestFrameAndHandlesMixedCaseSSE(t *testing.T) {
	// 1. Server returns a JSON-RPC request frame (method != "") with matching id: must be rejected.
	reqSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	}))
	defer reqSrv.Close()

	c1, err := New("test-req", ServerConfig{URL: reqSrv.URL}, WithHTTPClient(reqSrv.Client()))
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	if _, err := c1.httpCall(context.Background(), "initialize", nil); err == nil {
		t.Fatal("httpCall accepted a JSON-RPC request frame (method != \"\") as a response")
	}

	// 2. Server returns mixed-case Content-Type: Text/Event-Stream; charset=utf-8: must parse SSE.
	sseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "Text/Event-Stream; charset=utf-8")
		fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"ok\":true}}\n\n")
	}))
	defer sseSrv.Close()

	c2, err := New("test-sse", ServerConfig{URL: sseSrv.URL}, WithHTTPClient(sseSrv.Client()))
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if _, err := c2.httpCall(context.Background(), "initialize", nil); err != nil {
		t.Fatalf("httpCall failed on mixed-case SSE Content-Type: %v", err)
	}
}
