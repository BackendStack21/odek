package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSecondLoadConfigPreservesScrubbedEnvExpansionAndODEKAPIKey(t *testing.T) {
	home := t.TempDir()
	odekDir := filepath.Join(home, ".odek")
	if err := os.MkdirAll(odekDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgJSON := `{
  "provider": "my-gw",
  "api_key": "sk-file-old",
  "providers": {
    "my-gw": {
      "api_key": "${OPENAI_API_KEY}",
      "base_url": "https://gw.example.com/v1",
      "format": "openai"
    }
  }
}`
	if err := os.WriteFile(filepath.Join(odekDir, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", home)
	t.Setenv("OPENAI_API_KEY", "sk-openai-from-shell")
	t.Setenv("ODEK_API_KEY", "sk-override-from-env")
	t.Cleanup(func() {
		scrubbedProviderEnvMu.Lock()
		delete(scrubbedProviderEnv, "OPENAI_API_KEY")
		delete(scrubbedProviderEnv, "ODEK_API_KEY")
		scrubbedProviderEnvMu.Unlock()
	})

	// First load (like LoadLoggingConfig at startup) scrubs provider env vars.
	_ = LoadConfig(CLIFlags{})

	// Second load (like main()) must still expand ${OPENAI_API_KEY} and apply ODEK_API_KEY precedence.
	second := LoadConfig(CLIFlags{})
	if got := second.Providers["my-gw"].APIKey; got != "sk-openai-from-shell" {
		t.Errorf("second LoadConfig providers[my-gw].APIKey = %q, want %q", got, "sk-openai-from-shell")
	}
	if got := second.APIKey; got != "sk-override-from-env" {
		t.Errorf("second LoadConfig APIKey = %q, want %q (ODEK_API_KEY precedence lost)", got, "sk-override-from-env")
	}
}
