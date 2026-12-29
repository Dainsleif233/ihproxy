package bedrock

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeBackend is a NetherNet signaling endpoint whose answer points at a
// UDP echo socket.
type fakeBackend struct {
	http  *httptest.Server
	echo  *net.UDPConn
	mu    sync.Mutex
	offer string
	host  string
	path  string
	code  int
}

func newFakeBackend(t *testing.T) *fakeBackend {
	t.Helper()
	echo, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	b := &fakeBackend{echo: echo, code: http.StatusOK}
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := echo.ReadFromUDP(buf)
			if err != nil {
				return
			}
			_, _ = echo.WriteToUDP(append([]byte("echo:"), buf[:n]...), from)
		}
	}()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/join", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"name":"Backend","protocol":2177,"version":"1.26.50","level":"w","players":1,"maxPlayers":10,"gameType":0}`)
	})
	mux.HandleFunc("POST /v1/join/{id}", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		b.mu.Lock()
		b.offer, b.host, b.path = string(body), r.Host, r.URL.EscapedPath()
		code := b.code
		b.mu.Unlock()
		if code != http.StatusOK {
			http.Error(w, "nope", code)
			return
		}
		port := echo.LocalAddr().(*net.UDPAddr).Port
		answer := strings.Replace(testAnswer, "10.0.0.50 23456", fmt.Sprintf("127.0.0.1 %d", port), 1)
		answer = strings.Replace(answer, "a=candidate:2 1 udp 1694498815 198.51.100.7 19132 typ srflx raddr 10.0.0.50 rport 23456\r\n", "", 1)
		w.Header().Set("Content-Type", "application/sdp")
		_, _ = io.WriteString(w, answer)
	})
	b.http = httptest.NewServer(mux)
	t.Cleanup(func() {
		b.http.Close()
		_ = echo.Close()
	})
	return b
}

func startRelay(t *testing.T, mutate func(*Config)) (*Server, string, *net.UDPAddr) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	media, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.Listen = ln.Addr().String()
	cfg.MediaListen = media.LocalAddr().String()
	cfg.Advertise = []string{"127.0.0.1"}
	cfg.BindTimeout = "200ms"
	cfg.IdleTimeout = "300ms"
	if mutate != nil {
		mutate(cfg)
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.ServeListeners(ctx, ln, media) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("serve: %v", err)
		}
	})
	return srv, "http://" + ln.Addr().String(), media.LocalAddr().(*net.UDPAddr)
}

func backendAddr(b *fakeBackend) string {
	return strings.TrimPrefix(b.http.URL, "http://")
}

func join(t *testing.T, relay string) (int, string) {
	t.Helper()
	resp, err := http.Post(relay+"/v1/join/12345678901234567890", "application/sdp", strings.NewReader(testOffer))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func TestStatusIsForwardedWithMOTD(t *testing.T) {
	b := newFakeBackend(t)
	_, relay, _ := startRelay(t, func(c *Config) {
		c.Backend = backendAddr(b)
		c.MOTD = "Relayed"
	})
	resp, err := http.Get(relay + "/v1/join")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var card map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&card); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || card["name"] != "Relayed" || card["protocol"] != float64(2177) {
		t.Fatalf("status %d card %v", resp.StatusCode, card)
	}
}

func TestJoinRelaysSignalingAndMedia(t *testing.T) {
	b := newFakeBackend(t)
	srv, relay, mediaAddr := startRelay(t, func(c *Config) {
		c.Backend = backendAddr(b)
		c.Host = "play.example.net"
	})

	code, answer := join(t, relay)
	if code != 200 {
		t.Fatalf("join status %d: %s", code, answer)
	}
	wantCand := fmt.Sprintf("a=candidate:1 1 udp 2130706431 127.0.0.1 %d typ host\r\n", mediaAddr.Port)
	if !strings.Contains(answer, wantCand) || !strings.Contains(answer, "a=identity:c2VydmVy\r\n") {
		t.Fatalf("answer not rewritten:\n%s", answer)
	}
	b.mu.Lock()
	offer, host, path := b.offer, b.host, b.path
	b.mu.Unlock()
	if strings.Contains(offer, "a=candidate") || !strings.Contains(offer, "a=identity:") {
		t.Fatalf("offer not rewritten:\n%s", offer)
	}
	if host != "play.example.net" || path != "/v1/join/12345678901234567890" {
		t.Fatalf("backend saw host %q path %q", host, path)
	}

	client, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(2 * time.Second))

	// An unknown sender is dropped until it proves the session's ufrag.
	if _, err := client.WriteToUDP([]byte("garbage"), mediaAddr); err != nil {
		t.Fatal(err)
	}
	binding := stunBinding("srv1:cli1")
	if _, err := client.WriteToUDP(binding, mediaAddr); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2048)
	n, from, err := client.ReadFromUDP(buf)
	if err != nil {
		t.Fatal(err)
	}
	if from.Port != mediaAddr.Port || !bytes.Equal(buf[:n], append([]byte("echo:"), binding...)) {
		t.Fatalf("unexpected reply %q from %v", buf[:n], from)
	}
	// Once bound, any datagram (DTLS, SCTP) flows.
	if _, err := client.WriteToUDP([]byte{22, 1, 2, 3}, mediaAddr); err != nil {
		t.Fatal(err)
	}
	n, _, err = client.ReadFromUDP(buf)
	if err != nil || !bytes.Equal(buf[:n], []byte("echo:\x16\x01\x02\x03")) {
		t.Fatalf("data reply %q %v", buf[:n], err)
	}
	if srv.Sessions() != 1 {
		t.Fatalf("sessions = %d", srv.Sessions())
	}

	// Idle sessions are reaped.
	deadline := time.Now().Add(2 * time.Second)
	for srv.Sessions() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("idle session not reaped")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestUnboundSessionExpires(t *testing.T) {
	b := newFakeBackend(t)
	srv, relay, _ := startRelay(t, func(c *Config) { c.Backend = backendAddr(b) })
	if code, body := join(t, relay); code != 200 {
		t.Fatalf("join %d %s", code, body)
	}
	deadline := time.Now().Add(2 * time.Second)
	for srv.Sessions() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("unbound session not reaped")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestJoinPassesBackendRefusal(t *testing.T) {
	b := newFakeBackend(t)
	b.mu.Lock()
	b.code = http.StatusForbidden
	b.mu.Unlock()
	srv, relay, _ := startRelay(t, func(c *Config) { c.Backend = backendAddr(b) })
	if code, _ := join(t, relay); code != http.StatusForbidden {
		t.Fatalf("status %d", code)
	}
	if srv.Sessions() != 0 {
		t.Fatal("session created for a refused join")
	}
}

func TestJoinRejectsBadOfferAndLimit(t *testing.T) {
	b := newFakeBackend(t)
	_, relay, _ := startRelay(t, func(c *Config) {
		c.Backend = backendAddr(b)
		c.MaxSessions = 1
	})
	resp, err := http.Post(relay+"/v1/join/1", "application/sdp", strings.NewReader("not sdp"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad offer status %d", resp.StatusCode)
	}
	if code, _ := join(t, relay); code != 200 {
		t.Fatalf("first join %d", code)
	}
	if code, _ := join(t, relay); code != http.StatusServiceUnavailable {
		t.Fatalf("second join %d", code)
	}
}

func TestMediaTarget(t *testing.T) {
	info := &answerInfo{Candidates: []candidate{{"udp", netip.MustParseAddrPort("10.0.0.5:19140"), "host"}}}
	sig := netip.MustParseAddr("198.51.100.9")
	for _, tc := range []struct {
		mode string
		want string
	}{
		{MediaTargetAuto, "198.51.100.9:19140"},
		{MediaTargetCandidate, "10.0.0.5:19140"},
		{MediaTargetSignaling, "198.51.100.9:19140"},
	} {
		s := &Server{cfg: &Config{MediaTarget: tc.mode}}
		got, err := s.mediaTarget(info, sig)
		if err != nil || got.String() != tc.want {
			t.Fatalf("%s: %v %v", tc.mode, got, err)
		}
	}
	s := &Server{cfg: &Config{MediaTarget: MediaTargetAuto}}
	public := &answerInfo{Candidates: []candidate{{"udp", netip.MustParseAddrPort("203.0.113.1:2"), "srflx"}}}
	if got, _ := s.mediaTarget(public, sig); got.String() != "203.0.113.1:2" {
		t.Fatalf("auto kept candidate: %v", got)
	}
}

func TestConfigValidation(t *testing.T) {
	valid := func() *Config {
		c := DefaultConfig()
		c.Backend = "play.example.net:19132"
		c.Advertise = []string{"203.0.113.1"}
		return c
	}
	if err := valid().Normalize(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*Config){
		"no backend":        func(c *Config) { c.Backend = "" },
		"no advertise":      func(c *Config) { c.Advertise = nil },
		"bad advertise":     func(c *Config) { c.Advertise = []string{"proxy_example"} },
		"unspecified":       func(c *Config) { c.Advertise = []string{"0.0.0.0"} },
		"bad backend ip":    func(c *Config) { c.BackendIPs = []string{"x"} },
		"bad media target":  func(c *Config) { c.MediaTarget = "nowhere" },
		"half tls":          func(c *Config) { c.TLSCert = "cert.pem" },
		"zero sessions":     func(c *Config) { c.MaxSessions = 0 },
		"bad duration":      func(c *Config) { c.IdleTimeout = "soon" },
		"ephemeral no port": func(c *Config) { c.MediaListen = ":0" },
	} {
		c := valid()
		mutate(c)
		if err := c.Normalize(); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

func TestAdvertiseHostNames(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Backend = "play.example.net:19132"
	cfg.Advertise = []string{"203.0.113.1", "Relay.Example.net."}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if len(cfg.advertise) != 1 || len(cfg.advertiseHosts) != 1 || cfg.advertiseHosts[0] != "relay.example.net" {
		t.Fatalf("advertise split: %v %v", cfg.advertise, cfg.advertiseHosts)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	fail := false
	srv.resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
		calls++
		if fail {
			return nil, fmt.Errorf("dns down")
		}
		return []netip.Addr{netip.MustParseAddr("198.51.100.2"), netip.MustParseAddr("203.0.113.1")}, nil
	}
	got, err := srv.advertiseAddrs(context.Background())
	if err != nil || fmt.Sprint(got) != "[203.0.113.1 198.51.100.2]" {
		t.Fatalf("got %v %v", got, err)
	}
	if _, _ = srv.advertiseAddrs(context.Background()); calls != 1 {
		t.Fatalf("cache not used, %d lookups", calls)
	}
	// An expired entry is kept when the lookup fails.
	srv.dnsCache["relay.example.net"] = dnsEntry{addrs: srv.dnsCache["relay.example.net"].addrs}
	fail = true
	got, err = srv.advertiseAddrs(context.Background())
	if err != nil || len(got) != 2 {
		t.Fatalf("stale fallback: %v %v", got, err)
	}

	for _, bad := range []string{"-bad.example", "a..b", "under_score.example", "has space"} {
		c := DefaultConfig()
		c.Backend = "play.example.net:19132"
		c.Advertise = []string{bad}
		if err := c.Normalize(); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}
