package java

import (
	"bytes"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func clientLogin(t *testing.T, addr, host string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	hs, err := buildHandshake(766, host, 25565, stateLogin)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePacket(c, hs); err != nil {
		t.Fatal(err)
	}
	var login bytes.Buffer
	_ = writeVarInt(&login, packetIDLoginStart)
	_ = writeString(&login, "Steve")
	// Modern Login Start's trailing UUID must survive byte-for-byte.
	login.Write(make([]byte, 16))
	if err := writePacket(c, login.Bytes()); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSilentBackendDeadline(t *testing.T) {
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := backend.Accept()
		if err == nil {
			accepted <- c
		}
	}()
	ln, srv := startProxy(t, testConfig(backend.Addr().String()))
	defer ln.Close()
	c := clientLogin(t, ln.Addr().String(), "x")
	var upstream net.Conn
	select {
	case upstream = <-accepted:
	case <-time.After(time.Second):
		t.Fatal("backend not dialed")
	}
	defer upstream.Close()
	if _, err := readPacket(upstream); err != nil {
		t.Fatal(err)
	}
	if _, err := readPacket(upstream); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(time.Second))
	var b [1]byte
	if _, err := c.Read(b[:]); err != io.EOF {
		t.Fatalf("silent backend should close login: %v", err)
	}
	if got := srv.online.Load(); got != 0 {
		t.Fatalf("silent backend counted online: %d", got)
	}
	_ = upstream.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := upstream.Read(b[:]); err != io.EOF {
		t.Fatalf("silent upstream not closed: %v", err)
	}
}

func TestStatusDirectPingAndClose(t *testing.T) {
	ln, _ := startProxy(t, testConfig("127.0.0.1:1"))
	defer ln.Close()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(time.Second))
	hs, _ := buildHandshake(47, "x", 25565, stateStatus)
	if err := writePacket(c, hs); err != nil {
		t.Fatal(err)
	}
	payload := []byte{0, 1, 2, 3, 4, 5, 6, 7}
	sendPacket(t, c, packetIDPing, payload)
	id, got := readClientPacket(t, c)
	if id != packetIDPong || !bytes.Equal(got, payload) {
		t.Fatalf("bad direct pong: %d %v", id, got)
	}
	var b [1]byte
	if _, err := c.Read(b[:]); err != io.EOF {
		t.Fatalf("pong should finish session: %v", err)
	}
}

func TestStateReadDeadlines(t *testing.T) {
	for _, state := range []int32{stateLogin, stateStatus} {
		t.Run(map[int32]string{stateLogin: "login", stateStatus: "status"}[state], func(t *testing.T) {
			ln, _ := startProxy(t, testConfig("127.0.0.1:1"))
			defer ln.Close()
			c, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(time.Second))
			hs, _ := buildHandshake(47, "x", 25565, state)
			if err := writePacket(c, hs); err != nil {
				t.Fatal(err)
			}
			var b [1]byte
			if _, err := c.Read(b[:]); err != io.EOF {
				t.Fatalf("incomplete state should close: %v", err)
			}
		})
	}
}

func TestUntrustedSuffixRejected(t *testing.T) {
	m := startMockBackend(t)
	defer m.ln.Close()
	cfg := testConfig(m.ln.Addr().String())
	cfg.PreserveSuffix = true
	cfg.TrustedProxies = []string{"192.0.2.1"}
	ln, srv := startProxy(t, cfg)
	defer ln.Close()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(time.Second))
	hs, _ := buildHandshake(47, "x\x001.2.3.4\x00uuid", 25565, stateLogin)
	if err := writePacket(c, hs); err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	if _, err := c.Read(b[:]); err != io.EOF {
		t.Fatalf("untrusted suffix should close: %v", err)
	}
	if srv.online.Load() != 0 {
		t.Fatal("untrusted connection counted")
	}
	select {
	case <-m.conn:
		t.Fatal("untrusted suffix reached backend")
	default:
	}
}

// tcpPair returns a real connected pair; relay tests depend on TCP half-close.
func tcpPair(tb testing.TB) (*net.TCPConn, *net.TCPConn) {
	tb.Helper()
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		tb.Fatal(err)
	}
	defer ln.Close()
	a, err := net.DialTCP("tcp", nil, ln.Addr().(*net.TCPAddr))
	if err != nil {
		tb.Fatal(err)
	}
	b, err := ln.AcceptTCP()
	if err != nil {
		_ = a.Close()
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	_ = a.SetDeadline(time.Now().Add(5 * time.Second))
	_ = b.SetDeadline(time.Now().Add(5 * time.Second))
	return a, b
}

func TestRelayHalfCloseDeliversFinalReply(t *testing.T) {
	client, front := tcpPair(t)
	back, backend := tcpPair(t)
	done := make(chan error, 1)
	go func() { done <- relay(front, back, time.Second) }()
	if _, err := client.Write([]byte("request")); err != nil {
		t.Fatal(err)
	}
	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	request, err := io.ReadAll(backend)
	if err != nil || string(request) != "request" {
		t.Fatalf("request %q %v", request, err)
	}
	if _, err := backend.Write([]byte("final reply")); err != nil {
		t.Fatal(err)
	}
	if err := backend.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	reply, err := io.ReadAll(client)
	if err != nil || string(reply) != "final reply" {
		t.Fatalf("reply %q %v", reply, err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("relay did not exit")
	}
}

func TestRelayDrainDeadline(t *testing.T) {
	client, front := tcpPair(t)
	back, _ := tcpPair(t)
	done := make(chan error, 1)
	go func() { done <- relay(front, back, 50*time.Millisecond) }()
	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Timeout() {
			t.Fatalf("expected drain timeout: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("relay stuck after EOF")
	}
}

func TestRelayResetClosesOtherDirection(t *testing.T) {
	client, front := tcpPair(t)
	back, backend := tcpPair(t)
	done := make(chan error, 1)
	go func() { done <- relay(front, back, 5*time.Second) }()
	if err := backend.SetLinger(0); err != nil {
		t.Fatal(err)
	}
	_ = backend.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("reset should return error")
		}
	case <-time.After(time.Second):
		t.Fatal("other direction remained blocked after reset")
	}
	_ = client.SetReadDeadline(time.Now().Add(time.Second))
	var b [1]byte
	_, err := client.Read(b[:])
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("client not released")
	}
}

func TestRelayClearsLoginDeadlines(t *testing.T) {
	m := startMockBackend(t)
	defer m.ln.Close()
	cfg := testConfig(m.ln.Addr().String())
	cfg.LoginTimeout = "100ms"
	ln, srv := startProxy(t, cfg)
	defer ln.Close()
	c := clientLogin(t, ln.Addr().String(), "x")
	bc := m.next(t)
	readClientPacket(t, c)
	// Deliberately cross the setup deadline before transmitting opaque bytes.
	time.Sleep(150 * time.Millisecond)
	if srv.online.Load() != 1 {
		t.Fatal("setup deadline closed active relay")
	}
	payload := []byte{0xff, 0, 0xfe, 0x80}
	if err := writeFull(bc.conn, payload); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("opaque bytes modified")
	}
}
