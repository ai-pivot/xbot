package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeConfigTypes_MultipleSubscriptionsAccumulatesSubChanged(t *testing.T) {
	// Subscription 0 has string-typed numbers/bools; Subscription 1 already has
	// valid JSON types. Previously `subChanged` was overwritten to false on
	// iteration 1, discarding subscription 0's normalization and failing Unmarshal.
	raw := `{
  "subscriptions": [
    {
      "id": "sub-1",
      "name": "first",
      "provider": "openai",
      "model": "gpt-4o",
      "max_output_tokens": "4096",
      "max_context": "128000",
      "active": "true"
    },
    {
      "id": "sub-2",
      "name": "second",
      "provider": "openai",
      "model": "gpt-4o-mini",
      "max_output_tokens": 8192,
      "max_context": 200000,
      "active": false
    }
  ]
}`
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := LoadFromFile(path)
	if cfg == nil {
		t.Fatal("LoadFromFile returned nil — subChanged overwrite dropped first subscription coercion")
	}
	if len(cfg.Subscriptions) != 2 {
		t.Fatalf("len(Subscriptions) = %d, want 2", len(cfg.Subscriptions))
	}
	if cfg.Subscriptions[0].MaxOutputTokens != 4096 || cfg.Subscriptions[0].MaxContext != 128000 || !cfg.Subscriptions[0].Active {
		t.Fatalf("sub[0] = %+v, want coerced values", cfg.Subscriptions[0])
	}
	if cfg.Subscriptions[1].MaxOutputTokens != 8192 || cfg.Subscriptions[1].MaxContext != 200000 || cfg.Subscriptions[1].Active {
		t.Fatalf("sub[1] = %+v, want preserved values", cfg.Subscriptions[1])
	}
}

func TestSaveToFile_ExplicitEmptySlicesOverwriteDiskWithoutDroppingUnknown(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	initial := `{
  "sentinel_user_key": "keep-me",
  "disabled_tools": ["WebSearch"],
  "disabled_skills": ["skill-a"],
  "subscriptions": [{"id": "s1", "provider": "openai", "model": "gpt-4o"}],
  "web": {
    "enable": true,
    "preview_origins": ["https://preview.example"],
    "custom_web_field": "stay"
  },
  "plugins": {
    "disabled_plugins": ["demo-plugin"]
  }
}`
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Partial save with nil slices must NOT erase disk arrays.
	partial := &Config{}
	partial.Web.Enable = true
	if err := SaveToFile(path, partial); err != nil {
		t.Fatalf("partial SaveToFile: %v", err)
	}
	afterPartial := LoadFromFile(path)
	if len(afterPartial.DisabledTools) != 1 || afterPartial.DisabledTools[0] != "WebSearch" {
		t.Fatalf("partial save erased disabled_tools: %v", afterPartial.DisabledTools)
	}

	// 2. Explicit empty slices MUST overwrite disk arrays and survive reload.
	cfg := LoadFromFile(path)
	cfg.DisabledTools = []string{}
	cfg.DisabledSkills = []string{}
	cfg.Subscriptions = []SubscriptionConfig{}
	cfg.Web.PreviewOrigins = []string{}
	cfg.Plugins.DisabledPlugins = []string{}
	if err := SaveToFile(path, cfg); err != nil {
		t.Fatalf("clear SaveToFile: %v", err)
	}

	reloaded := LoadFromFile(path)
	if len(reloaded.DisabledTools) != 0 {
		t.Errorf("DisabledTools bounced back after clear: %v", reloaded.DisabledTools)
	}
	if len(reloaded.DisabledSkills) != 0 {
		t.Errorf("DisabledSkills bounced back after clear: %v", reloaded.DisabledSkills)
	}
	if len(reloaded.Subscriptions) != 0 {
		t.Errorf("Subscriptions bounced back after clear: %v", reloaded.Subscriptions)
	}
	if len(reloaded.Web.PreviewOrigins) != 0 {
		t.Errorf("Web.PreviewOrigins bounced back after clear: %v", reloaded.Web.PreviewOrigins)
	}
	if len(reloaded.Plugins.DisabledPlugins) != 0 {
		t.Errorf("Plugins.DisabledPlugins bounced back after clear: %v", reloaded.Plugins.DisabledPlugins)
	}

	// Unknown keys must still be preserved.
	rawBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	rawStr := string(rawBytes)
	if !strings.Contains(rawStr, `"sentinel_user_key": "keep-me"`) {
		t.Errorf("sentinel_user_key was dropped:\n%s", rawStr)
	}
	if !strings.Contains(rawStr, `"custom_web_field": "stay"`) {
		t.Errorf("custom_web_field was dropped:\n%s", rawStr)
	}
}

func TestLoadEnvFiles_BlocksUntrustedCWDAllowsHomeAndExplicit(t *testing.T) {
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	untrustedDir := t.TempDir()
	xbotHome := t.TempDir()
	// Register Chdir cleanup AFTER t.TempDir() so LIFO cleanup restores CWD
	// before Windows attempts to RemoveAll untrustedDir.
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	t.Setenv("XBOT_HOME", xbotHome)
	t.Setenv("XBOT_ENV_FILE", "")
	t.Setenv("XBOT_LOAD_CWD_ENV", "")

	// Clear test sentinel env vars and ensure cleanup restores them.
	for _, k := range []string{"XBOT_TEST_CWD_HIJACK", "XBOT_TEST_HOME_ENV", "XBOT_TEST_EXPLICIT_ENV"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}

	if err := os.WriteFile(filepath.Join(untrustedDir, ".env"), []byte("XBOT_TEST_CWD_HIJACK=pwned\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xbotHome, ".env"), []byte("XBOT_TEST_HOME_ENV=from-home\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(untrustedDir); err != nil {
		t.Fatal(err)
	}

	loadEnvFiles()
	if got := os.Getenv("XBOT_TEST_CWD_HIJACK"); got != "" {
		t.Fatalf("untrusted CWD .env was silently loaded: got %q", got)
	}
	if got := os.Getenv("XBOT_TEST_HOME_ENV"); got != "from-home" {
		t.Fatalf("trusted $XBOT_HOME/.env was not loaded: got %q", got)
	}

	// Explicit XBOT_ENV_FILE is loaded.
	explicitPath := filepath.Join(t.TempDir(), "custom.env")
	if err := os.WriteFile(explicitPath, []byte("XBOT_TEST_EXPLICIT_ENV=from-explicit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XBOT_ENV_FILE", explicitPath)
	loadEnvFiles()
	if got := os.Getenv("XBOT_TEST_EXPLICIT_ENV"); got != "from-explicit" {
		t.Fatalf("explicit XBOT_ENV_FILE was not loaded: got %q", got)
	}

	// Explicit opt-in XBOT_LOAD_CWD_ENV=1 loads CWD .env.
	t.Setenv("XBOT_LOAD_CWD_ENV", "1")
	loadEnvFiles()
	if got := os.Getenv("XBOT_TEST_CWD_HIJACK"); got != "pwned" {
		t.Fatalf("opt-in XBOT_LOAD_CWD_ENV=1 did not load CWD .env: got %q", got)
	}
}
