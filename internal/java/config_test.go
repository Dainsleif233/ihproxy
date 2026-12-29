package java

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadConfigDefaultsAndTOML(t *testing.T) {
	cfg, err := LoadConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HandshakeTimeout != "5s" || cfg.StatusTimeout != "5s" || cfg.LoginTimeout != "10s" || cfg.DrainTimeout != "5s" {
		t.Fatalf("unexpected timeout defaults: %+v", cfg)
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if cfg.BufferKB != 128 || cfg.NoDelay || cfg.handshakeTimeout != 5*time.Second || cfg.loginTimeout != 10*time.Second {
		t.Fatalf("unexpected normalized defaults: %+v", cfg)
	}

	cfg, err = LoadConfig("../../configs/example.toml")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatalf("example config is invalid: %v", err)
	}
}

func TestLoadConfigRejectsUnknownFields(t *testing.T) {
	_, err := LoadConfig(writeConfig(t, "listen = \"127.0.0.1:25565\"\nunknown_option = true\n"))
	if err == nil || !strings.Contains(err.Error(), "unknown_option") {
		t.Fatalf("expected unknown field error, got %v", err)
	}
}

func TestNormalizeTrustedProxyAndSuffix(t *testing.T) {
	cfg := defaultConfig()
	cfg.PreserveSuffix = true
	cfg.TrustedProxies = []string{"10.0.0.0/8", "192.0.2.4"}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if !cfg.trustedProxy(&net.TCPAddr{IP: net.ParseIP("10.2.3.4"), Port: 1234}) {
		t.Fatal("expected trusted IPv4 proxy")
	}
	if !cfg.trustedProxy(&net.TCPAddr{IP: net.ParseIP("::ffff:192.0.2.4"), Port: 1234}) {
		t.Fatal("expected mapped IPv4 proxy to match after unmapping")
	}
	if cfg.trustedProxy(&net.TCPAddr{IP: net.ParseIP("203.0.113.1"), Port: 1234}) {
		t.Fatal("unexpected trusted address")
	}
	if got := cfg.upstreamName("requested.example\x00forwarded-data"); got != "mc.hypixel.net\x00forwarded-data" {
		t.Fatalf("upstreamName() = %q", got)
	}
}

func TestNormalizeRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{"suffix without trusted proxies", func(c *Config) { c.PreserveSuffix = true }},
		{"invalid listen", func(c *Config) { c.Listen = "invalid" }},
		{"invalid listen port", func(c *Config) { c.Listen = ":65536" }},
		{"empty backend host", func(c *Config) { c.Backend = ":25565" }},
		{"zero backend port", func(c *Config) { c.Backend = "example.org:0" }},
		{"invalid backend IP", func(c *Config) { c.BackendIPs = []string{"backend.example"} }},
		{"NUL handshake host", func(c *Config) { c.HandshakeHost = "a\x00b" }},
		{"too long handshake host", func(c *Config) { c.HandshakeHost = strings.Repeat("a", 256) }},
		{"negative buffer", func(c *Config) { c.BufferKB = -1 }},
		{"socket buffer overflow", func(c *Config) { c.BufferKB = 2097152 }},
		{"overflow buffer", func(c *Config) { c.BufferKB = int(^uint(0) >> 1) }},
		{"negative online count", func(c *Config) { c.FakeOnline = -1 }},
		{"fake count sum limit", func(c *Config) { c.FakeOnline = 1_000_000; c.FakeMaxExtra = 1 }},
		{"negative timeout", func(c *Config) { c.HandshakeTimeout = "0s" }},
		{"invalid trusted proxy", func(c *Config) { c.TrustedProxies = []string{"host.example"} }},
		{"invalid keepalive", func(c *Config) { c.KeepAlive = "-1s" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := defaultConfig()
			tt.mutate(cfg)
			if err := cfg.Normalize(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestNormalizeOptionalBufferAndDisabledKeepAlive(t *testing.T) {
	cfg := defaultConfig()
	cfg.BufferKB = 0
	cfg.KeepAlive = "0"
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if cfg.keepAlive != 0 {
		t.Fatalf("keepAlive = %s, want disabled", cfg.keepAlive)
	}
}
