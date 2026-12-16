package main

import (
	"strings"
	"testing"
	"time"
)

func TestDemoCDNTypeA(t *testing.T) {
	t.Setenv("VORA_CDN_HOST", "cdn.example.com")
	t.Setenv("VORA_CDN_KEY_ID", "k1")
	t.Setenv("VORA_CDN_SECRET", strings.Repeat("s", 32))
	t.Setenv("VORA_CDN_TYPE_A_KEY", "")
	t.Setenv("VORA_CDN_TYPE_A_TTL", "")
	cfg, err := demoCDNConfig()
	if err != nil || cfg.TypeAKey != "" || cfg.TypeATTL != 0 {
		t.Fatal("Type A must be optional")
	}
	const key = "independentTypeAKey"
	t.Setenv("VORA_CDN_TYPE_A_KEY", key)
	for _, ttl := range []string{"30m", "1800s"} {
		t.Setenv("VORA_CDN_TYPE_A_TTL", ttl)
		cfg, err := demoCDNConfig()
		if err != nil || cfg.TypeAKey != key || cfg.TypeATTL != 30*time.Minute || cfg.Secret != strings.Repeat("s", 32) {
			t.Fatal("failed to load Type A settings independently of the Vora secret")
		}
	}
	for _, ttl := range []string{"1800", "0", "-1s", "1.5s", key} {
		t.Setenv("VORA_CDN_TYPE_A_TTL", ttl)
		if _, err := demoCDNConfig(); err == nil || strings.Contains(err.Error(), key) {
			t.Fatal("expected a sanitized duration error")
		}
	}
}
