package config

import (
	"path/filepath"
	"testing"
)

func TestLoadConfig_AIAndEnvOverrides(t *testing.T) {
	cfgDir, err := filepath.Abs("../../../configs")
	if err != nil {
		t.Fatalf("abs config dir: %v", err)
	}
	t.Setenv("CONFIG_PATH", cfgDir)

	// 1) Default YAML values
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig default err: %v", err)
	}
	if cfg.AI.BaseURL != "http://127.0.0.1:18081" || cfg.AI.SmallModel != "mock-small" || cfg.AI.LargeModel != "mock-large" {
		t.Fatalf("unexpected default AI config: %+v", cfg.AI)
	}
	if !cfg.AI.UseJSONSchema || cfg.AI.PerAttemptTimeoutMs != 8000 {
		t.Fatalf("unexpected default AI flags/timeout: %+v", cfg.AI)
	}

	// 2) Env overrides (e.g. switching to real DeepSeek)
	t.Setenv("XFEED_AI_BASE_URL", "https://api.deepseek.com")
	t.Setenv("XFEED_AI_API_KEY", "sk-test-override")
	t.Setenv("XFEED_AI_SMALL_MODEL", "deepseek-chat")
	t.Setenv("XFEED_AI_LARGE_MODEL", "deepseek-reasoner")
	t.Setenv("XFEED_AI_USE_JSON_SCHEMA", "false")
	t.Setenv("XFEED_AI_MAX_RETRIES", "2")

	cfg2, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig override err: %v", err)
	}
	if cfg2.AI.BaseURL != "https://api.deepseek.com" ||
		cfg2.AI.APIKey != "sk-test-override" ||
		cfg2.AI.SmallModel != "deepseek-chat" ||
		cfg2.AI.LargeModel != "deepseek-reasoner" ||
		cfg2.AI.UseJSONSchema != false ||
		cfg2.AI.MaxRetries != 2 {
		t.Fatalf("env overrides did not apply cleanly: %+v", cfg2.AI)
	}
}
