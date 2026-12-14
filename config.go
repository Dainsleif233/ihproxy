package main

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	toml "github.com/pelletier/go-toml/v2"
)

// Config contains the flat, snake_case TOML configuration for ihproxy.
type Config struct {
	Listen         string   `toml:"listen"`
	Backend        string   `toml:"backend"`
	HandshakeHost  string   `toml:"handshake_host"`
	PreserveSuffix bool     `toml:"preserve_suffix"`
	TrustedProxies []string `toml:"trusted_proxies"`
	BackendIPs     []string `toml:"backend_ips"`

	DialTimeout      string `toml:"dial_timeout"`
	HandshakeTimeout string `toml:"handshake_timeout"`
	StatusTimeout    string `toml:"status_timeout"`
	LoginTimeout     string `toml:"login_timeout"`
	DrainTimeout     string `toml:"drain_timeout"`
	ScanInterval     string `toml:"scan_interval"`
	ScanTimeout      string `toml:"scan_timeout"`

	BufferKB  int    `toml:"buffer_kb"`
	KeepAlive string `toml:"keepalive"`
	NoDelay   bool   `toml:"nodelay"`

	MOTD         string `toml:"motd"`
	VersionName  string `toml:"version_name"`
	Protocol     int32  `toml:"protocol"`
	FakeOnline   int    `toml:"fake_online"`
	FakeMaxExtra int    `toml:"fake_max_extra"`
	Favicon      string `toml:"favicon"`

	Debug          bool `toml:"debug"`
	LogConnections bool `toml:"log_connections"`

	// Derived values, not serialized.
	dialTimeout      time.Duration
	handshakeTimeout time.Duration
	statusTimeout    time.Duration
	loginTimeout     time.Duration
	drainTimeout     time.Duration
	scanInterval     time.Duration
	scanTimeout      time.Duration
	keepAlive        time.Duration
	backendHost      string
	backendPort      uint16
	trustedProxies   []netip.Prefix
}

func defaultConfig() *Config {
	return &Config{
		Listen:           ":25565",
		Backend:          "mc.hypixel.net:25565",
		DialTimeout:      "5s",
		HandshakeTimeout: "5s",
		StatusTimeout:    "5s",
		LoginTimeout:     "10s",
		DrainTimeout:     "5s",
		ScanInterval:     "2s",
		ScanTimeout:      "1s",
		BufferKB:         128,
		KeepAlive:        "500ms",
		MOTD:             "§aihproxy\n§7Hypixel-like header-rewriting proxy",
		VersionName:      "ihproxy",
		Protocol:         47,
		FakeOnline:       5,
		FakeMaxExtra:     1,
	}
}

func loadConfig(path string) (*Config, error) {
	cfg := defaultConfig()
	if path == "" {
		return cfg, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	decoder := toml.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(cfg); err != nil {
		var missing *toml.StrictMissingError
		if errors.As(err, &missing) {
			keys := make([]string, 0, len(missing.Errors))
			for _, field := range missing.Errors {
				line, col := field.Position()
				keys = append(keys, fmt.Sprintf("%s (%d:%d)", strings.Join(field.Key(), "."), line, col))
			}
			return nil, fmt.Errorf("parse %s: unknown fields %s: %w", path, strings.Join(keys, ", "), err)
		}
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return cfg, nil
}

func parseDuration(name, value string) (time.Duration, error) {
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s must be positive", name)
	}
	return d, nil
}

func parseKeepAlive(value string) (time.Duration, error) {
	if value == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("keepalive: %w", err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("keepalive must be positive or exactly \"0\"")
	}
	return d, nil
}

func trustedPrefix(value string) (netip.Prefix, error) {
	if prefix, err := netip.ParsePrefix(value); err == nil {
		addr := prefix.Addr()
		bits := prefix.Bits()
		if addr.Is4In6() {
			if bits < 96 {
				return netip.Prefix{}, fmt.Errorf("mapped IPv4 prefix is broader than /96")
			}
			addr = addr.Unmap()
			bits -= 96
		}
		return netip.PrefixFrom(addr, bits).Masked(), nil
	}
	addr, err := netip.ParseAddr(value)
	if err != nil {
		return netip.Prefix{}, err
	}
	addr = addr.Unmap()
	return netip.PrefixFrom(addr, addr.BitLen()), nil
}

func (c *Config) normalize() error {
	var err error
	if c.dialTimeout, err = parseDuration("dial_timeout", c.DialTimeout); err != nil {
		return err
	}
	if c.handshakeTimeout, err = parseDuration("handshake_timeout", c.HandshakeTimeout); err != nil {
		return err
	}
	if c.statusTimeout, err = parseDuration("status_timeout", c.StatusTimeout); err != nil {
		return err
	}
	if c.loginTimeout, err = parseDuration("login_timeout", c.LoginTimeout); err != nil {
		return err
	}
	if c.drainTimeout, err = parseDuration("drain_timeout", c.DrainTimeout); err != nil {
		return err
	}
	if c.scanInterval, err = parseDuration("scan_interval", c.ScanInterval); err != nil {
		return err
	}
	if c.scanTimeout, err = parseDuration("scan_timeout", c.ScanTimeout); err != nil {
		return err
	}
	if c.keepAlive, err = parseKeepAlive(c.KeepAlive); err != nil {
		return err
	}
	if c.BufferKB < 0 || c.BufferKB > (1<<31-1)/1024 {
		return fmt.Errorf("buffer_kb must be between 0 and 2097151 (socket int32 limit)")
	}
	if c.Listen == "" {
		return fmt.Errorf("listen must be set")
	}
	listenHost, listenPort, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	if _, err := strconv.ParseUint(listenPort, 10, 16); err != nil {
		return fmt.Errorf("listen port: %w", err)
	}
	if strings.TrimSpace(listenHost) != listenHost {
		return fmt.Errorf("listen host contains surrounding whitespace")
	}
	host, portStr, err := net.SplitHostPort(c.Backend)
	if err != nil {
		return fmt.Errorf("backend: %w", err)
	}
	if strings.TrimSpace(host) == "" {
		return fmt.Errorf("backend host must be set")
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return fmt.Errorf("backend port: %w", err)
	}
	if port == 0 {
		return fmt.Errorf("backend port must be non-zero")
	}
	c.backendHost, c.backendPort = host, uint16(port)
	if c.HandshakeHost == "" {
		c.HandshakeHost = host
	}
	if !utf8.ValidString(c.HandshakeHost) || strings.IndexByte(c.HandshakeHost, 0) >= 0 {
		return fmt.Errorf("handshake_host must be valid UTF-8 without NUL")
	}
	if utf8.RuneCountInString(c.HandshakeHost) > 255 || len(c.HandshakeHost) > 1020 {
		return fmt.Errorf("handshake_host must be at most 255 characters and 1020 UTF-8 bytes")
	}
	if len(c.BackendIPs) > 0 {
		for i, value := range c.BackendIPs {
			if _, err := netip.ParseAddr(value); err != nil {
				return fmt.Errorf("backend_ips[%d] must be an IP literal: %w", i, err)
			}
		}
	}
	c.trustedProxies = c.trustedProxies[:0]
	for i, value := range c.TrustedProxies {
		prefix, err := trustedPrefix(value)
		if err != nil {
			return fmt.Errorf("trusted_proxies[%d]: %w", i, err)
		}
		c.trustedProxies = append(c.trustedProxies, prefix)
	}
	if c.PreserveSuffix && len(c.trustedProxies) == 0 {
		return fmt.Errorf("trusted_proxies must be non-empty when preserve_suffix is enabled")
	}
	const maxFakePlayers = 1_000_000
	if c.FakeOnline < 0 || c.FakeMaxExtra < 0 || c.FakeOnline > maxFakePlayers || c.FakeMaxExtra > maxFakePlayers || c.FakeOnline > maxFakePlayers-c.FakeMaxExtra {
		return fmt.Errorf("fake_online and fake_max_extra must be non-negative and their sum at most %d", maxFakePlayers)
	}
	if c.Protocol == 0 {
		c.Protocol = 47
	}
	return nil
}

// trustedProxy reports whether addr is within one of the configured proxy ranges.
func (c *Config) trustedProxy(addr net.Addr) bool {
	if addr == nil {
		return false
	}
	var ip netip.Addr
	switch a := addr.(type) {
	case *net.TCPAddr:
		if a == nil {
			return false
		}
		if parsed, ok := netip.AddrFromSlice(a.IP); ok {
			ip = parsed
		}
	case *net.UDPAddr:
		if a == nil {
			return false
		}
		if parsed, ok := netip.AddrFromSlice(a.IP); ok {
			ip = parsed
		}
	default:
		host, _, err := net.SplitHostPort(addr.String())
		if err != nil {
			return false
		}
		ip, _ = netip.ParseAddr(host)
	}
	if !ip.IsValid() {
		return false
	}
	ip = ip.Unmap()
	for _, prefix := range c.trustedProxies {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

// upstreamName returns the handshake host, optionally retaining forwarding data.
// Callers must first authorize the client address with trustedProxy.
func (c *Config) upstreamName(clientAddr string) string {
	if !c.PreserveSuffix {
		return c.HandshakeHost
	}
	if i := strings.IndexByte(clientAddr, 0); i >= 0 {
		return c.HandshakeHost + clientAddr[i:]
	}
	return c.HandshakeHost
}
