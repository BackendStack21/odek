package llmclient

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAnalyzeImagesRetriesOnMandatoryReasoning400(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		n := calls.Add(1)
		if n == 1 && strings.Contains(string(body), `"reasoning"`) {
			http.Error(w, `{"error":{"message":"reasoning cannot be disabled for this model"}}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"1","choices":[{"index":0,"message":{"role":"assistant","content":"a red square"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	}))
	defer srv.Close()

	s, err := NewSDK(Options{
		Provider: "openrouter",
		Model:    "openai/o3",
		APIKey:   "sk-test",
		BaseURL:  srv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(s, "openrouter", "openai/o3")
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.AnalyzeImages(context.Background(), "describe", []ImageInput{{MIME: "image/png", Data: []byte{0x89, 0x50, 0x4e, 0x47}}}, 100)
	if err != nil {
		t.Fatalf("AnalyzeImages failed on mandatory-reasoning 400: %v", err)
	}
	if res == nil || res.Content != "a red square" {
		t.Fatalf("res = %+v, want content 'a red square'", res)
	}
}
