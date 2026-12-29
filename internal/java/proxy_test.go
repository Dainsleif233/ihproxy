package java

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"strconv"
	"testing"
	"time"
)

// ---- test helpers -------------------------------------------------------

func frame(packetID int32, body []byte) []byte {
	var buf bytes.Buffer
	_ = writeVarInt(&buf, packetID)
	buf.Write(body)
	return buf.Bytes()
}

func sendPacket(t *testing.T, w io.Writer, packetID int32, body []byte) {
	t.Helper()
	if err := writePacket(w, frame(packetID, body)); err != nil {
		t.Fatalf("write packet: %v", err)
	}
}

func readClientPacket(t *testing.T, r io.Reader) (int32, []byte) {
	t.Helper()
	body, err := readPacket(r)
	if err != nil {
		t.Fatalf("read packet: %v", err)
	}
	br := bytes.NewReader(body)
	id, err := readVarInt(br)
	if err != nil {
		t.Fatalf("read id: %v", err)
	}
	rest := make([]byte, br.Len())
	_, _ = io.ReadFull(br, rest)
	return id, rest
}

func testConfig(backend string) *Config {
	cfg := defaultConfig()
	cfg.Listen = "127.0.0.1:0"
	cfg.Backend = backend
	cfg.HandshakeHost = "forced.example.net"
	cfg.HandshakeTimeout = "100ms"
	cfg.StatusTimeout = "100ms"
	cfg.LoginTimeout = "300ms"
	cfg.DrainTimeout = "100ms"
	return cfg
}

func startProxy(t *testing.T, cfg *Config) (net.Listener, *Server) {
	t.Helper()
	if err := cfg.Normalize(); err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = srv.serveListener(ln) }()
	return ln, srv
}

type backendConn struct {
	hs   *handshakeInfo
	body []byte
	conn net.Conn
}

type mockBackend struct {
	ln   net.Listener
	conn chan *backendConn
}

func startMockBackend(t *testing.T) *mockBackend {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("mock listen: %v", err)
	}
	m := &mockBackend{ln: ln, conn: make(chan *backendConn, 8)}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				body, err := readPacket(conn)
				if err != nil {
					_ = conn.Close()
					return
				}
				hs, err := parseHandshake(body)
				if err != nil {
					_ = conn.Close()
					return
				}
				body, err = readPacket(conn)
				if err != nil {
					_ = conn.Close()
					return
				}
				m.conn <- &backendConn{hs: hs, body: body, conn: conn}
				// Reply with a marker and keep the socket open for splicing.
				var buf bytes.Buffer
				_ = writeVarInt(&buf, 0x02)
				buf.WriteString("welcome")
				_ = writePacket(conn, buf.Bytes())
				_, _ = io.Copy(io.Discard, conn)
				_ = conn.Close()
			}(conn)
		}
	}()
	return m
}

func (m *mockBackend) next(t *testing.T) *backendConn {
	t.Helper()
	select {
	case c := <-m.conn:
		return c
	case <-time.After(2 * time.Second):
		t.Fatal("backend did not receive a connection")
		return nil
	}
}

// ---- tests --------------------------------------------------------------

func TestLoginHandshakeRewrite(t *testing.T) {
	m := startMockBackend(t)
	defer m.ln.Close()
	cfg := testConfig(m.ln.Addr().String())
	ln, _ := startProxy(t, cfg)
	defer ln.Close()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer conn.Close()

	// The client asks for a completely different destination; the proxy must
	// replace it with handshake_host / backend port.
	hs, err := buildHandshake(47, "play.example.com", 12345, stateLogin)
	if err != nil {
		t.Fatalf("build handshake: %v", err)
	}
	if err := writePacket(conn, hs); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	var login bytes.Buffer
	_ = writeVarInt(&login, 0)
	_ = writeString(&login, "Steve")
	if err := writePacket(conn, login.Bytes()); err != nil {
		t.Fatalf("write login: %v", err)
	}

	bc := m.next(t)
	if bc.hs.ServerAddress != "forced.example.net" {
		t.Fatalf("handshake host = %q, want forced.example.net", bc.hs.ServerAddress)
	}
	_, portStr, _ := net.SplitHostPort(m.ln.Addr().String())
	wantPort, _ := strconv.ParseUint(portStr, 10, 16)
	if bc.hs.ServerPort != uint16(wantPort) || bc.hs.ProtocolVersion != 47 || bc.hs.NextState != stateLogin {
		t.Fatalf("handshake = %+v", bc.hs)
	}
	name, err := loginStartUsername(bc.body)
	if err != nil || name != "Steve" {
		t.Fatalf("login body: name=%q err=%v", name, err)
	}

	if _, err := readPacket(conn); err != nil {
		t.Fatalf("read backend reply through proxy: %v", err)
	}
}

func TestPreserveBungeeSuffix(t *testing.T) {
	m := startMockBackend(t)
	defer m.ln.Close()
	cfg := testConfig(m.ln.Addr().String())
	cfg.PreserveSuffix = true
	cfg.TrustedProxies = []string{"127.0.0.1/32"}
	ln, _ := startProxy(t, cfg)
	defer ln.Close()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer conn.Close()

	hs, _ := buildHandshake(766, "play.example.com\x001.2.3.4\x00uuid", 12345, stateLogin)
	if err := writePacket(conn, hs); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	var login bytes.Buffer
	_ = writeVarInt(&login, 0)
	_ = writeString(&login, "Alex")
	_ = writePacket(conn, login.Bytes())

	bc := m.next(t)
	want := "forced.example.net\x001.2.3.4\x00uuid"
	if bc.hs.ServerAddress != want {
		t.Fatalf("handshake host = %q, want %q", bc.hs.ServerAddress, want)
	}
}

func TestStatusAndPing(t *testing.T) {
	m := startMockBackend(t)
	defer m.ln.Close()
	cfg := testConfig(m.ln.Addr().String())
	cfg.MOTD = "hello motd"
	cfg.VersionName = "testver"
	cfg.Protocol = 47
	cfg.FakeOnline = 5
	cfg.FakeMaxExtra = 1
	ln, _ := startProxy(t, cfg)
	defer ln.Close()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer conn.Close()

	hs, _ := buildHandshake(47, "anything", 25565, stateStatus)
	if err := writePacket(conn, hs); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	sendPacket(t, conn, packetIDStatusReq, nil)

	id, rest := readClientPacket(t, conn)
	if id != packetIDStatusRes {
		t.Fatalf("status id = %#x", id)
	}
	str, err := readString(bytes.NewReader(rest))
	if err != nil {
		t.Fatalf("read json: %v", err)
	}
	var resp map[string]any
	if err := json.Unmarshal([]byte(str), &resp); err != nil {
		t.Fatalf("bad json %q: %v", str, err)
	}
	if resp["description"] != "hello motd" {
		t.Fatalf("description = %v", resp["description"])
	}
	ver := resp["version"].(map[string]any)
	if ver["name"] != "testver" || ver["protocol"].(float64) != 47 {
		t.Fatalf("version = %v", ver)
	}
	players := resp["players"].(map[string]any)
	if players["online"].(float64) != 5 || players["max"].(float64) != 6 {
		t.Fatalf("players = %v", players)
	}

	payload := []byte{0, 0, 0, 0, 0, 0, 0, 42}
	sendPacket(t, conn, packetIDPing, payload)
	id, rest = readClientPacket(t, conn)
	if id != packetIDPong || !bytes.Equal(rest, payload) {
		t.Fatalf("pong id=%#x payload=%v", id, rest)
	}

	select {
	case <-m.conn:
		t.Fatal("status request leaked to backend")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestSameUsernameForwardedAndConnectionsReleased(t *testing.T) {
	m := startMockBackend(t)
	defer m.ln.Close()
	cfg := testConfig(m.ln.Addr().String())
	ln, srv := startProxy(t, cfg)
	defer ln.Close()

	loginAs := func(name string) net.Conn {
		conn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		hs, _ := buildHandshake(47, "x", 25565, stateLogin)
		_ = writePacket(conn, hs)
		var buf bytes.Buffer
		_ = writeVarInt(&buf, 0)
		_ = writeString(&buf, name)
		_ = writePacket(conn, buf.Bytes())
		return conn
	}

	first := loginAs("Steve")
	defer first.Close()
	m.next(t)
	readClientPacket(t, first)

	if got := srv.online.Load(); got != 1 {
		t.Fatalf("online = %d, want 1", got)
	}

	second := loginAs("Steve")
	defer second.Close()
	readClientPacket(t, second)
	m.next(t)
	if got := srv.online.Load(); got != 2 {
		t.Fatalf("online = %d, want 2", got)
	}
	_ = first.Close()
	_ = second.Close()
	until := time.Now().Add(time.Second)
	for srv.online.Load() != 0 && time.Now().Before(until) {
		time.Sleep(time.Millisecond)
	}
	if got := srv.online.Load(); got != 0 {
		t.Fatalf("online after close = %d", got)
	}
}

func TestHandshakeDeadlineClosesSilentConnection(t *testing.T) {
	ln, _ := startProxy(t, testConfig("127.0.0.1:1"))
	defer ln.Close()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	if _, err := conn.Read(b[:]); err != io.EOF {
		t.Fatalf("silent handshake should be closed, read error = %v", err)
	}
}
