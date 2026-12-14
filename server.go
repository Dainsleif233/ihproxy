package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Server implements the same tunnel shape as ih-accel:
//
//  1. terminate the client handshake locally (read protocol version + state),
//  2. answer status/ping locally so the MOTD can be replaced,
//  3. for login, dial the backend and replay the handshake with a rewritten
//     host field, then splice the sockets byte-for-byte.
type Server struct {
	cfg     *Config
	favicon string // ready-to-use data: URI, empty when disabled

	online atomic.Int64

	ipMu      sync.RWMutex
	currentIP string
	scanRTT   atomic.Int64 // adaptive probe budget, nanoseconds
}

func newServer(cfg *Config) (*Server, error) {
	s := &Server{cfg: cfg}
	if cfg.Favicon != "" {
		file, err := os.Open(cfg.Favicon)
		if err != nil {
			return nil, fmt.Errorf("favicon: %w", err)
		}
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, 20*1024+1))
		if err != nil {
			return nil, fmt.Errorf("favicon: %w", err)
		}
		if len(data) > 20*1024 {
			return nil, fmt.Errorf("favicon must not exceed 20 KiB")
		}
		image, err := png.DecodeConfig(bytes.NewReader(data))
		if err != nil || image.Width != 64 || image.Height != 64 {
			return nil, fmt.Errorf("favicon must be a 64x64 PNG")
		}
		if _, err := png.Decode(bytes.NewReader(data)); err != nil {
			return nil, fmt.Errorf("favicon: %w", err)
		}
		s.favicon = "data:image/png;base64," + base64.StdEncoding.EncodeToString(data)
	}
	if len(cfg.BackendIPs) > 0 {
		s.currentIP = cfg.BackendIPs[0]
	}
	s.scanRTT.Store(int64(cfg.scanTimeout))
	// Reserve the full decimal width of both changing player counts.
	maxCount := int(^uint(0) >> 1)
	if err := s.sendStatusCounts(io.Discard, maxCount, maxCount); err != nil {
		return nil, fmt.Errorf("status configuration: %w", err)
	}
	return s, nil
}

func (s *Server) logf(format string, args ...any) {
	if s.cfg.Debug {
		log.Printf(format, args...)
	}
}

func (s *Server) serve() error {
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return err
	}
	return s.serveListener(ln)
}

func (s *Server) serveListener(ln net.Listener) error {
	log.Printf("listening on %s, backend %s, handshake host %q", s.cfg.Listen, s.cfg.Backend, s.cfg.HandshakeHost)
	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		go s.handleConn(conn)
	}
}

// optimizeTCP applies optional tuning without making socket options a prerequisite.
func (s *Server) optimizeTCP(conn net.Conn) {
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		return
	}
	apply := func(option string, err error) {
		if err != nil {
			log.Printf("socket %s %s: %v", conn.RemoteAddr(), option, err)
		}
	}
	if s.cfg.BufferKB > 0 {
		apply("read buffer", tcp.SetReadBuffer(s.cfg.BufferKB*1024))
		apply("write buffer", tcp.SetWriteBuffer(s.cfg.BufferKB*1024))
	}
	apply("keepalive", tcp.SetKeepAlive(s.cfg.keepAlive > 0))
	if s.cfg.keepAlive > 0 {
		apply("keepalive period", tcp.SetKeepAlivePeriod(s.cfg.keepAlive))
	}
	apply("nodelay", tcp.SetNoDelay(s.cfg.NoDelay))
}

func (s *Server) handleConn(client net.Conn) {
	defer client.Close()

	s.optimizeTCP(client)
	if err := client.SetDeadline(time.Now().Add(s.cfg.handshakeTimeout)); err != nil {
		return
	}
	body, err := readPacketLimit(client, maxHandshakeLength)
	if err != nil {
		s.logf("read handshake: %v", err)
		return
	}
	hs, err := parseHandshake(body)
	if err != nil {
		s.logf("parse handshake: %v", err)
		return
	}

	// Only trusted upstream proxies may supply extended handshake metadata.
	if i := strings.IndexByte(hs.ServerAddress, 0); i >= 0 {
		if !s.cfg.PreserveSuffix || !s.cfg.trustedProxy(client.RemoteAddr()) {
			s.logf("untrusted handshake suffix from %s", client.RemoteAddr())
			return
		}
		if utf8.RuneCountInString(hs.ServerAddress[:i]) > maxHandshakeAddrLen {
			return
		}
	} else if utf8.RuneCountInString(hs.ServerAddress) > maxHandshakeAddrLen {
		return
	}

	switch hs.NextState {
	case stateStatus:
		s.handleStatus(client)
	case stateLogin:
		s.handleLogin(client, hs)
	default:
		s.logf("unhandled next state %d", hs.NextState)
	}
}

func (s *Server) handleStatus(client net.Conn) {
	if err := client.SetDeadline(time.Now().Add(s.cfg.statusTimeout)); err != nil {
		return
	}
	requested := false
	for {
		body, err := readPacketLimit(client, maxStatusLength)
		if err != nil {
			return
		}
		r := bytes.NewReader(body)
		id, err := readVarInt(r)
		if err != nil {
			return
		}
		switch id {
		case packetIDStatusReq:
			if requested || r.Len() != 0 {
				return
			}
			requested = true
			if err := s.sendStatus(client); err != nil {
				s.logf("send status: %v", err)
				return
			}
		case packetIDPing:
			if r.Len() != 8 {
				return
			}
			var payload [8]byte
			if _, err := io.ReadFull(r, payload[:]); err != nil {
				s.logf("read ping payload: %v", err)
				return
			}
			var buf bytes.Buffer
			_ = writeVarInt(&buf, packetIDPong)
			buf.Write(payload[:])
			if err := writePacket(client, buf.Bytes()); err != nil {
				s.logf("send pong: %v", err)
				return
			}
			return
		default:
			return
		}
	}
}

type statusVersion struct {
	Name     string `json:"name"`
	Protocol int32  `json:"protocol"`
}

type statusPlayers struct {
	Max    int   `json:"max"`
	Online int   `json:"online"`
	Sample []any `json:"sample"`
}

type statusResponse struct {
	Version     statusVersion `json:"version"`
	Players     statusPlayers `json:"players"`
	Description string        `json:"description"`
	Favicon     string        `json:"favicon,omitempty"`
}

func (s *Server) sendStatus(w io.Writer) error {
	online := int(s.online.Load()) + s.cfg.FakeOnline
	return s.sendStatusCounts(w, online, online+s.cfg.FakeMaxExtra)
}

func (s *Server) sendStatusCounts(w io.Writer, online, maximum int) error {
	resp := statusResponse{
		Version: statusVersion{
			Name:     s.cfg.VersionName,
			Protocol: s.cfg.Protocol,
		},
		Players: statusPlayers{
			Max:    maximum,
			Online: online,
			Sample: []any{},
		},
		Description: s.cfg.MOTD,
		Favicon:     s.favicon,
	}
	data, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	_ = writeVarInt(&buf, packetIDStatusRes)
	if err := writeString(&buf, string(data)); err != nil {
		return err
	}
	return writePacket(w, buf.Bytes())
}

func (s *Server) disconnect(w io.Writer, reason string) {
	body, err := buildDisconnectPacket(reason)
	if err != nil {
		return
	}
	_ = writePacket(w, body)
}

func (s *Server) handleLogin(client net.Conn, hs *handshakeInfo) {
	deadline := time.Now().Add(s.cfg.loginTimeout)
	if err := client.SetDeadline(deadline); err != nil {
		return
	}
	body, err := readPacketLimit(client, maxLoginStartLength)
	if err != nil {
		s.logf("read login start: %v", err)
		return
	}
	username, err := loginStartUsername(body)
	if err != nil {
		s.logf("parse login start: %v", err)
		s.disconnect(client, "Failed to read username")
		return
	}
	s.logf("Login attempt from: %s", username)

	if s.cfg.LogConnections {
		log.Printf("Forwarding connection for %s to %s", username, s.cfg.Backend)
	}

	s.proxy(client, body, hs.ProtocolVersion, hs.ServerAddress, deadline)
}

func (s *Server) upstreamAddr() string {
	if len(s.cfg.BackendIPs) > 0 {
		s.ipMu.RLock()
		ip := s.currentIP
		s.ipMu.RUnlock()
		return net.JoinHostPort(ip, strconv.Itoa(int(s.cfg.backendPort)))
	}
	return s.cfg.Backend
}

func (s *Server) proxy(client net.Conn, loginBody []byte, protocolVersion int32, clientAddr string, deadline time.Time) {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return
	}
	if remaining > s.cfg.dialTimeout {
		remaining = s.cfg.dialTimeout
	}
	upstream, err := net.DialTimeout("tcp", s.upstreamAddr(), remaining)
	if err != nil {
		s.logf("dial backend: %v", err)
		s.disconnect(client, "Failed to connect to server")
		return
	}
	defer upstream.Close()

	s.optimizeTCP(upstream)
	if err := upstream.SetDeadline(deadline); err != nil {
		return
	}

	// HeaderMod: replace the client's requested host/port with the configured
	// backend host/port used for virtual-host routing.
	handshake, err := buildHandshake(protocolVersion, s.cfg.upstreamName(clientAddr), s.cfg.backendPort, stateLogin)
	if err != nil {
		s.logf("build handshake: %v", err)
		s.disconnect(client, "Failed to create handshake packet")
		return
	}
	if err := writePacket(upstream, handshake); err != nil {
		s.logf("send handshake: %v", err)
		s.disconnect(client, "Failed to send handshake to server")
		return
	}
	if err := writePacket(upstream, loginBody); err != nil {
		s.logf("send login start: %v", err)
		s.disconnect(client, "Failed to send login packet to server")
		return
	}

	// Wait for the first upstream byte within the same login budget. Do not
	// decode or reframe it: encryption/compression and packet bytes stay opaque.
	var first [32 * 1024]byte
	n, err := upstream.Read(first[:])
	if n == 0 {
		s.logf("read first backend response: %v", err)
		return
	}
	s.online.Add(1)
	defer s.online.Add(-1)
	if err := writeFull(client, first[:n]); err != nil {
		s.logf("forward first backend response: %v", err)
		return
	}

	// Front-end deadlines apply only to setup; opaque gameplay has no idle timeout.
	if err := upstream.SetDeadline(time.Time{}); err != nil {
		return
	}
	if err := client.SetDeadline(time.Time{}); err != nil {
		return
	}
	if err := relay(client, upstream, s.cfg.drainTimeout); err != nil {
		s.logf("relay: %v", err)
	}
}

// relay retains half-close on EOF but bounds the remaining drain. Any I/O
// failure closes both sockets immediately so the other copy cannot remain stuck.
func relay(client, upstream net.Conn, drainTimeout time.Duration) error {
	results := make(chan error, 2)
	copyTo := func(dst, src net.Conn) {
		_, err := io.Copy(dst, src)
		if err == nil {
			if cw, ok := dst.(interface{ CloseWrite() error }); ok {
				err = cw.CloseWrite()
			} else {
				err = fmt.Errorf("connection does not support half-close")
			}
		}
		results <- err
	}
	go copyTo(upstream, client)
	go copyTo(client, upstream)
	first := <-results
	if first != nil {
		_ = client.Close()
		_ = upstream.Close()
	} else {
		// Both writes and reads are bounded while the peer finishes its final reply.
		end := time.Now().Add(drainTimeout)
		first = errors.Join(client.SetDeadline(end), upstream.SetDeadline(end))
		if first != nil {
			_ = client.Close()
			_ = upstream.Close()
		}
	}
	second := <-results
	_ = client.Close()
	_ = upstream.Close()
	return errors.Join(first, second)
}

// startScanner runs the EveryCast-style probe loop: it walks BackendIPs in
// round-robin, measures a TCP connect, keeps the last reachable IP as the
// dial target, and adapts the shared probe budget with an asymmetric EWMA
// (fast samples get 25% weight, slow ones 2.5%).
func (s *Server) startScanner() {
	if len(s.cfg.BackendIPs) == 0 {
		return
	}
	go func() {
		idx := 0
		ticker := time.NewTicker(s.cfg.scanInterval)
		defer ticker.Stop()
		for ; ; <-ticker.C {
			ip := s.cfg.BackendIPs[idx%len(s.cfg.BackendIPs)]
			idx++
			addr := net.JoinHostPort(ip, strconv.Itoa(int(s.cfg.backendPort)))
			budget := time.Duration(s.scanRTT.Load())

			start := time.Now()
			conn, err := net.DialTimeout("tcp", addr, budget)
			if err != nil {
				s.logf("probe %s: %v", addr, err)
				continue
			}
			rtt := time.Since(start)
			_ = conn.Close()

			t := budget.Nanoseconds()
			var next int64
			if rtt.Nanoseconds() < t {
				next = (3*t + rtt.Nanoseconds()) / 4
			} else {
				next = (39*t + rtt.Nanoseconds()) / 40
			}
			if next < int64(time.Millisecond) {
				next = int64(time.Millisecond)
			}
			s.scanRTT.Store(next)

			s.ipMu.Lock()
			s.currentIP = ip
			s.ipMu.Unlock()
			s.logf("probe %s: %v (budget %v)", addr, rtt, time.Duration(next))
		}
	}()
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
