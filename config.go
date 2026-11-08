package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config mirrors the behaviour of ih-accel but makes every hard-coded value
// configurable, so the same binary can front any server that validates the
// hostname inside the Minecraft handshake packet.
type Config struct {
	// Listen is the local address clients connect to. Default ":25565".
	Listen string `json:"listen"`

	// Backend is the real server, "host:port". Default "mc.hypixel.net:25565".
	Backend string `json:"backend"`

	// HandshakeHost is the hostname written into the handshake packet that is
	// sent to the backend. This is the value the backend actually validates.
	// Defaults to the host part of Backend.
	HandshakeHost string `json:"handshake_host"`

	// PreserveSuffix keeps anything after the first NUL byte of the client's
	// requested address (BungeeCord/Forge forwarding data) appended after
	// HandshakeHost.
	PreserveSuffix bool `json:"preserve_suffix"`

	// BackendIPs is an optional pool of backend IPs. When non-empty the proxy
	// measures them in a round-robin (EveryCast style) and always dials the
	// most recently successful one, instead of resolving Backend.
	BackendIPs []string `json:"backend_ips"`

	DialTimeout  string `json:"dial_timeout"`  // default "5s"
	ScanInterval string `json:"scan_interval"` // default "2s"
	ScanTimeout  string `json:"scan_timeout"`  // initial probe budget, default "1s"

	BufferKB  int    `json:"buffer_kb"` // SO_RCVBUF/SO_SNDBUF, default 128
	KeepAlive string `json:"keepalive"` // TCP keepalive period, default "500ms"
	NoDelay   bool   `json:"nodelay"`   // default false: Nagle stays on

	MOTD         string `json:"motd"`
	VersionName  string `json:"version_name"`
	Protocol     int32  `json:"protocol"` // status response protocol, default 47
	FakeOnline   int    `json:"fake_online"`
	FakeMaxExtra int    `json:"fake_max_extra"`
	Favicon      string `json:"favicon"` // path to a PNG, embedded as data: URI

	DuplicateKick bool   `json:"duplicate_kick"`
	KickMessage   string `json:"kick_message"`

	Debug          bool `json:"debug"`
	LogConnections bool `json:"log_connections"`

	// derived, not serialised
	dialTimeout  time.Duration
	scanInterval time.Duration
	scanTimeout  time.Duration
	keepAlive    time.Duration
	backendHost  string
	backendPort  uint16
}

func defaultConfig() *Config {
	return &Config{
		Listen:        ":25565",
		Backend:       "mc.hypixel.net:25565",
		HandshakeHost: "",
		DialTimeout:   "5s",
		ScanInterval:  "2s",
		ScanTimeout:   "1s",
		BufferKB:      128,
		KeepAlive:     "500ms",
		MOTD:          "§aihproxy\n§7Hypixel-like header-rewriting proxy",
		VersionName:   "ihproxy",
		Protocol:      47,
		FakeOnline:    5,
		FakeMaxExtra:  1,
		KickMessage:   "You are already connected to this proxy.",
	}
}

func loadConfig(path string) (*Config, error) {
	cfg := defaultConfig()
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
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

func (c *Config) normalize() error {
	var err error
	if c.dialTimeout, err = parseDuration("dial_timeout", c.DialTimeout); err != nil {
		return err
	}
	if c.scanInterval, err = parseDuration("scan_interval", c.ScanInterval); err != nil {
		return err
	}
	if c.scanTimeout, err = parseDuration("scan_timeout", c.ScanTimeout); err != nil {
		return err
	}
	if c.keepAlive, err = parseDuration("keepalive", c.KeepAlive); err != nil {
		return err
	}
	if c.BufferKB <= 0 {
		return fmt.Errorf("buffer_kb must be positive")
	}
	if c.Listen == "" {
		return fmt.Errorf("listen must be set")
	}
	host, portStr, err := net.SplitHostPort(c.Backend)
	if err != nil {
		return fmt.Errorf("backend: %w", err)
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return fmt.Errorf("backend port: %w", err)
	}
	c.backendHost = host
	c.backendPort = uint16(port)
	if c.HandshakeHost == "" {
		c.HandshakeHost = host
	}
	if c.Protocol == 0 {
		c.Protocol = 47
	}
	return nil
}

// upstreamName returns the value written into the handshake, optionally
// preserving BungeeCord-style forwarding data from the client's request.
func (c *Config) upstreamName(clientAddr string) string {
	if !c.PreserveSuffix {
		return c.HandshakeHost
	}
	if i := strings.IndexByte(clientAddr, 0); i >= 0 {
		return c.HandshakeHost + clientAddr[i:]
	}
	return c.HandshakeHost
}
