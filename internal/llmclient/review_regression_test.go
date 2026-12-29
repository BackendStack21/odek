package llmclient

import "testing"

func TestInferProviderRequiresHostnameMatch(t *testing.T) {
	if got := InferProvider("https://gw.internal/proxy/api.openai.com/v1"); got != "" {
		t.Fatalf("InferProvider(proxy path) = %q, want empty", got)
	}
	if got := InferProvider("https://api.openai.com/v1"); got != "openai" {
		t.Fatalf("InferProvider(api.openai.com) = %q, want openai", got)
	}
	if got := InferProvider("https://api.anthropic.com/v1"); got != "anthropic" {
		t.Fatalf("InferProvider(api.anthropic.com) = %q, want anthropic", got)
	}
}
