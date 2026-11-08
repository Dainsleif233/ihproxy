package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Server implements the same tunnel shape as ih-accel:
//
//  1. termiante the client handshake locally (read protocol version + state),
//  2. answer status/ping locally so the MOTD can be replaced,
//  3. for login, dial the backend and replay the handshake with a rewritten
//     host field, then splice the sockets byte-for-byte.
type Server struct {
	cfg     *Config
	favicon string // ready-to-use data: URI, empty when disabled

	online atomic.Int64

	mu    sync.Mutex
	users map[string]struct{}

	ipMu      sync.RWMutex
	currentIP string
	scanRTT   atomic.Int64 // adaptive probe budget, nanoseconds
}

func newServer(cfg *Config) (*Server, error) {
	s := &Server{
		cfg:   cfg,
		users: make(map[string]struct{}),
	}
	if cfg.Favicon != "" {
		png, err := os.ReadFile(cfg.Favicon)
		if err != nil {
			return nil, fmt.Errorf("favicon: %w", err)
		}
		s.favicon = "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
	}
	if len(cfg.BackendIPs) > 0 {
		s.currentIP = cfg.BackendIPs[0]
	}
	s.scanRTT.Store(int64(cfg.scanTimeout))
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

// optimizeTCP applies the socket tuning observed in ih-accel's OptimTcp.
func (s *Server) optimizeTCP(conn net.Conn) error {
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		return fmt.Errorf("not a TCP connection")
	}
	buf := s.cfg.BufferKB * 1024
	if err := tcp.SetReadBuffer(buf); err != nil {
		return err
	}
	if err := tcp.SetWriteBuffer(buf); err != nil {
		return err
	}
	if err := tcp.SetKeepAlive(true); err != nil {
		return err
	}
	if err := tcp.SetKeepAlivePeriod(s.cfg.keepAlive); err != nil {
		return err
	}
	return tcp.SetNoDelay(s.cfg.NoDelay)
}

func (s *Server) handleConn(client net.Conn) {
	defer client.Close()

	if err := s.optimizeTCP(client); err != nil {
		s.logf("optimize client: %v", err)
		s.disconnect(client, "Failed to optimize connection")
		return
	}

	body, err := readPacket(client)
	if err != nil {
		s.logf("read handshake: %v", err)
		return
	}
	hs, err := parseHandshake(body)
	if err != nil {
		s.logf("parse handshake: %v", err)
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
	for {
		body, err := readPacket(client)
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
			if err := s.sendStatus(client); err != nil {
				s.logf("send status: %v", err)
				return
			}
		case packetIDPing:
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
	resp := statusResponse{
		Version: statusVersion{
			Name:     s.cfg.VersionName,
			Protocol: s.cfg.Protocol,
		},
		Players: statusPlayers{
			Max:    online + s.cfg.FakeMaxExtra,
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
	body, err := readPacket(client)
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

	if s.cfg.DuplicateKick && !s.addUser(username) {
		s.logf("Disconnected user: %s (duplicate)", username)
		s.disconnect(client, s.cfg.KickMessage)
		return
	}

	s.online.Add(1)
	defer s.online.Add(-1)
	defer s.removeUser(username)

	if s.cfg.LogConnections {
		log.Printf("Forwarding connection for %s to %s", username, s.cfg.Backend)
	}

	s.proxy(client, body, hs.ProtocolVersion, hs.ServerAddress)
}

func (s *Server) addUser(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.users[name]; ok {
		return false
	}
	s.users[name] = struct{}{}
	return true
}

func (s *Server) removeUser(name string) {
	s.mu.Lock()
	delete(s.users, name)
	s.mu.Unlock()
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

func (s *Server) proxy(client net.Conn, loginBody []byte, protocolVersion int32, clientAddr string) {
	upstream, err := net.DialTimeout("tcp", s.upstreamAddr(), s.cfg.dialTimeout)
	if err != nil {
		s.logf("dial backend: %v", err)
		s.disconnect(client, "Failed to connect to server")
		return
	}
	defer upstream.Close()

	if err := s.optimizeTCP(upstream); err != nil {
		s.logf("optimize backend: %v", err)
		s.disconnect(client, "Failed to optimize connection")
		return
	}

	// HeaderMod: replace the client's requested host/port with the configured
	// backend host/port. The backend validates this field, not the TCP peer.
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

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.CopyBuffer(upstream, client, make([]byte, 1024))
		closeWrite(upstream)
	}()
	go func() {
		defer wg.Done()
		_, _ = io.CopyBuffer(client, upstream, make([]byte, 4096))
		closeWrite(client)
	}()
	wg.Wait()
}

func closeWrite(conn net.Conn) {
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.CloseWrite()
	}
}

// startScanner runs the EveryCast-style probe loop: it walks BackendIPs in
// round-robin, measures a TCP connect, keeps the last reachable IP as the
// dial target, and adapts the probe budget with the same EWMA as ih-accel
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
