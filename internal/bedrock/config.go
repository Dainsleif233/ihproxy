package bedrock

import (
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

// Media target modes: where the relay sends a session's UDP media.
const (
	MediaTargetAuto      = "auto"
	MediaTargetCandidate = "candidate"
	MediaTargetSignaling = "signaling"
)

// Config is the [bedrock] section of the configuration.
type Config struct {
	Listen        string   `toml:"listen"`
	MediaListen   string   `toml:"media_listen"`
	Advertise     []string `toml:"advertise"`
	AdvertisePort uint16   `toml:"advertise_port"`
	TLSCert       string   `toml:"tls_cert"`
	TLSKey        string   `toml:"tls_key"`

	Backend     string   `toml:"backend"`
	BackendTLS  bool     `toml:"backend_tls"`
	Host        string   `toml:"host"`
	BackendIPs  []string `toml:"backend_ips"`
	MediaTarget string   `toml:"media_target"`

	DialTimeout      string `toml:"dial_timeout"`
	SignalingTimeout string `toml:"signaling_timeout"`
	BindTimeout      string `toml:"bind_timeout"`
	IdleTimeout      string `toml:"idle_timeout"`
	ScanInterval     string `toml:"scan_interval"`
	ScanTimeout      string `toml:"scan_timeout"`

	MaxSessions int    `toml:"max_sessions"`
	MOTD        string `toml:"motd"`

	// Set from the global configuration, not from the [bedrock] section.
	Debug          bool `toml:"-"`
	LogConnections bool `toml:"-"`

	// Derived values.
	dialTimeout      time.Duration
	signalingTimeout time.Duration
	bindTimeout      time.Duration
	idleTimeout      time.Duration
	scanInterval     time.Duration
	scanTimeout      time.Duration
	advertise        []netip.Addr // IP literals from advertise
	advertiseHosts   []string     // host names from advertise, resolved per join
	advertisePort    uint16
	backendPort      uint16
	backendHost      string
}

// DefaultConfig returns the [bedrock] defaults.
func DefaultConfig() *Config {
	return &Config{
		Listen:           ":19132",
		MediaTarget:      MediaTargetAuto,
		DialTimeout:      "5s",
		SignalingTimeout: "10s",
		BindTimeout:      "15s",
		IdleTimeout:      "60s",
		ScanInterval:     "2s",
		ScanTimeout:      "1s",
		MaxSessions:      1024,
	}
}

func parseDuration(name, value string) (time.Duration, error) {
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("bedrock.%s: %w", name, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("bedrock.%s must be positive", name)
	}
	return d, nil
}

func listenPort(name, addr string) (uint16, error) {
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return 0, fmt.Errorf("bedrock.%s: %w", name, err)
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return 0, fmt.Errorf("bedrock.%s port: %w", name, err)
	}
	return uint16(port), nil
}

// Normalize validates the configuration and fills derived values.
func (c *Config) Normalize() error {
	durations := []struct {
		name  string
		value string
		dst   *time.Duration
	}{
		{"dial_timeout", c.DialTimeout, &c.dialTimeout},
		{"signaling_timeout", c.SignalingTimeout, &c.signalingTimeout},
		{"bind_timeout", c.BindTimeout, &c.bindTimeout},
		{"idle_timeout", c.IdleTimeout, &c.idleTimeout},
		{"scan_interval", c.ScanInterval, &c.scanInterval},
		{"scan_timeout", c.ScanTimeout, &c.scanTimeout},
	}
	for _, d := range durations {
		v, err := parseDuration(d.name, d.value)
		if err != nil {
			return err
		}
		*d.dst = v
	}

	if c.Listen == "" {
		return fmt.Errorf("bedrock.listen must be set")
	}
	if _, err := listenPort("listen", c.Listen); err != nil {
		return err
	}
	if c.MediaListen == "" {
		c.MediaListen = c.Listen
	}
	mediaPort, err := listenPort("media_listen", c.MediaListen)
	if err != nil {
		return err
	}
	c.advertisePort = c.AdvertisePort
	if c.advertisePort == 0 {
		c.advertisePort = mediaPort
	}
	if c.advertisePort == 0 {
		return fmt.Errorf("bedrock.advertise_port must be set when media_listen uses an ephemeral port")
	}

	if len(c.Advertise) == 0 {
		return fmt.Errorf("bedrock.advertise must list the IP addresses or host names clients use to reach the proxy")
	}
	if len(c.Advertise) > 16 {
		return fmt.Errorf("bedrock.advertise allows at most 16 addresses")
	}
	c.advertise, c.advertiseHosts = c.advertise[:0], c.advertiseHosts[:0]
	for i, value := range c.Advertise {
		if addr, err := netip.ParseAddr(value); err == nil {
			if addr.Zone() != "" || addr.IsUnspecified() {
				return fmt.Errorf("bedrock.advertise[%d] must be a concrete IP address", i)
			}
			c.advertise = append(c.advertise, addr.Unmap())
			continue
		}
		if !validHostname(value) {
			return fmt.Errorf("bedrock.advertise[%d] must be an IP address or host name", i)
		}
		c.advertiseHosts = append(c.advertiseHosts, strings.ToLower(strings.TrimSuffix(value, ".")))
	}

	if (c.TLSCert == "") != (c.TLSKey == "") {
		return fmt.Errorf("bedrock.tls_cert and bedrock.tls_key must be set together")
	}

	if c.Backend == "" {
		return fmt.Errorf("bedrock.backend must be set")
	}
	host, portStr, err := net.SplitHostPort(c.Backend)
	if err != nil {
		return fmt.Errorf("bedrock.backend: %w", err)
	}
	if strings.TrimSpace(host) == "" {
		return fmt.Errorf("bedrock.backend host must be set")
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || port == 0 {
		return fmt.Errorf("bedrock.backend port must be between 1 and 65535")
	}
	c.backendHost, c.backendPort = host, uint16(port)
	if c.Host != "" && (strings.ContainsAny(c.Host, " /\\\x00") || strings.TrimSpace(c.Host) != c.Host) {
		return fmt.Errorf("bedrock.host must be a bare host or host:port")
	}
	for i, value := range c.BackendIPs {
		if _, err := netip.ParseAddr(value); err != nil {
			return fmt.Errorf("bedrock.backend_ips[%d] must be an IP literal: %w", i, err)
		}
	}

	switch c.MediaTarget {
	case "":
		c.MediaTarget = MediaTargetAuto
	case MediaTargetAuto, MediaTargetCandidate, MediaTargetSignaling:
	default:
		return fmt.Errorf("bedrock.media_target must be auto, candidate or signaling")
	}
	if c.MaxSessions <= 0 {
		return fmt.Errorf("bedrock.max_sessions must be positive")
	}
	return nil
}

// tlsServerName is the SNI sent to an HTTPS backend.
func (c *Config) tlsServerName() string {
	if c.Host == "" {
		return c.backendHost
	}
	if h, _, err := net.SplitHostPort(c.Host); err == nil {
		return h
	}
	return c.Host
}

// validHostname reports whether s is a DNS host name (letters, digits and
// hyphens in dot-separated labels).
func validHostname(s string) bool {
	s = strings.TrimSuffix(s, ".")
	if s == "" || len(s) > 253 {
		return false
	}
	for _, label := range strings.Split(s, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}
