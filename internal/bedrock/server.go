// Package bedrock relays Minecraft: Bedrock Edition NetherNet connections.
//
// NetherNet is WebRTC negotiated over HTTP: the client sends one complete SDP
// offer to POST /v1/join/{networkId} and receives one complete SDP answer,
// then runs ICE, DTLS and SCTP over UDP to the candidates in the answer. The
// relay forwards the signaling to the backend, rewrites the candidates so
// that each side only knows the relay, and forwards UDP datagrams on a single
// port, binding a client to its session by the USERNAME of its first STUN
// Binding Request. DTLS, the identity assertions and game data stay end to
// end; the relay never decrypts anything.
package bedrock

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Dainsleif233/ihproxy/internal/pool"
)

const (
	maxStatusBytes = 64 << 10
	maxDatagram    = 64 << 10
)

// Server is a NetherNet relay.
type Server struct {
	cfg    *Config
	pool   *pool.Pool
	client *http.Client
	scheme string

	media *net.UDPConn

	resolve  func(ctx context.Context, host string) ([]netip.Addr, error)
	dnsMu    sync.Mutex
	dnsCache map[string]dnsEntry

	mu       sync.Mutex
	sessions map[string]*session         // by backend ICE ufrag
	clients  map[netip.AddrPort]*session // by client UDP address
	closed   bool
}

type session struct {
	ufrag     string
	networkID string
	target    netip.AddrPort
	upstream  *net.UDPConn
	created   time.Time

	client   atomic.Pointer[netip.AddrPort]
	lastSeen atomic.Int64 // unix nanoseconds
	once     sync.Once
}

// NewServer validates nothing beyond what Normalize did; cfg must be normalized.
func NewServer(cfg *Config) (*Server, error) {
	s := &Server{
		cfg:      cfg,
		sessions: make(map[string]*session),
		clients:  make(map[netip.AddrPort]*session),
		scheme:   "http",
		dnsCache: make(map[string]dnsEntry),
		resolve: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		},
	}
	s.pool = pool.New(cfg.BackendIPs, cfg.backendPort, cfg.scanInterval, cfg.scanTimeout, s.logf)
	if cfg.BackendTLS {
		s.scheme = "https"
	}
	dialer := &net.Dialer{Timeout: cfg.dialTimeout}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if s.pool.Enabled() {
				addr = net.JoinHostPort(s.pool.Current(), fmt.Sprint(cfg.backendPort))
			}
			return dialer.DialContext(ctx, network, addr)
		},
		TLSClientConfig:       &tls.Config{ServerName: cfg.tlsServerName()},
		TLSHandshakeTimeout:   cfg.dialTimeout,
		ResponseHeaderTimeout: cfg.signalingTimeout,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       30 * time.Second,
	}
	s.client = &http.Client{
		Transport: transport,
		Timeout:   cfg.signalingTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return s, nil
}

func (s *Server) logf(format string, args ...any) {
	if s.cfg.Debug {
		log.Printf("bedrock: "+format, args...)
	}
}

// Serve listens on the configured TCP and UDP addresses until ctx is done.
func (s *Server) Serve(ctx context.Context) error {
	udpAddr, err := net.ResolveUDPAddr("udp", s.cfg.MediaListen)
	if err != nil {
		return err
	}
	media, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		_ = media.Close()
		return err
	}
	return s.ServeListeners(ctx, ln, media)
}

// ServeListeners serves signaling on ln and media on media until ctx is done
// or either listener fails. It closes both.
func (s *Server) ServeListeners(ctx context.Context, ln net.Listener, media *net.UDPConn) error {
	s.media = media
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/join", s.handleStatus)
	mux.HandleFunc("POST /v1/join/{id}", s.handleJoin)
	srv := &http.Server{
		Handler:           s.accessLog(mux),
		ReadHeaderTimeout: s.cfg.signalingTimeout,
		ReadTimeout:       s.cfg.signalingTimeout,
		WriteTimeout:      2 * s.cfg.signalingTimeout,
		IdleTimeout:       30 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	if s.cfg.Debug {
		srv.ErrorLog = nil
	}

	s.pool.Start(ctx)
	go s.reap(ctx)

	errs := make(chan error, 2)
	go func() { errs <- s.readMedia() }()
	go func() {
		var err error
		if s.cfg.TLSCert != "" {
			err = srv.ServeTLS(ln, s.cfg.TLSCert, s.cfg.TLSKey)
		} else {
			err = srv.Serve(ln)
		}
		errs <- err
	}()
	scheme := "http"
	if s.cfg.TLSCert != "" {
		scheme = "https"
	}
	log.Printf("bedrock: signaling on %s (%s), media on udp %s, backend %s://%s, advertising %v port %d",
		ln.Addr(), scheme, media.LocalAddr(), s.scheme, s.cfg.Backend, s.cfg.Advertise, s.cfg.advertisePort)

	var err error
	select {
	case <-ctx.Done():
	case err = <-errs:
	}
	shutdown, stop := context.WithTimeout(context.Background(), time.Second)
	_ = srv.Shutdown(shutdown)
	stop()
	_ = media.Close()
	s.closeAll()
	if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
		err = nil
	}
	return err
}

func (s *Server) backendURL(path string) string {
	return s.scheme + "://" + s.cfg.Backend + path
}

func (s *Server) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.backendURL(path), body)
	if err != nil {
		return nil, err
	}
	if s.cfg.Host != "" {
		req.Host = s.cfg.Host
	}
	req.Header.Set("User-Agent", "ihproxy")
	return req, nil
}

// statusRecorder remembers the status code a handler wrote.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// accessLog logs every signaling request with debug, and failed joins with
// log_connections, so a client that never reaches the relay is told apart
// from one the backend refused.
func (s *Server) accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		failedJoin := r.Method == http.MethodPost && rec.status/100 != 2
		if s.cfg.Debug || (s.cfg.LogConnections && failedJoin) {
			log.Printf("bedrock: %s %s %s from %s host %q: %d in %v",
				r.Proto, r.Method, r.URL.EscapedPath(), r.RemoteAddr, r.Host, rec.status, time.Since(start).Round(time.Millisecond))
		}
	})
}

// handleStatus forwards the capability check and server card, optionally
// replacing its name.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/join" {
		http.NotFound(w, r)
		return
	}
	req, err := s.newRequest(r.Context(), http.MethodGet, "/v1/join", nil)
	if err != nil {
		http.Error(w, "bad backend", http.StatusBadGateway)
		return
	}
	resp, err := s.client.Do(req)
	if err != nil {
		s.logf("status: %v", err)
		http.Error(w, "backend unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxStatusBytes+1))
	if err != nil || len(body) > maxStatusBytes {
		http.Error(w, "bad backend response", http.StatusBadGateway)
		return
	}
	if resp.StatusCode/100 == 2 && s.cfg.MOTD != "" {
		var card map[string]json.RawMessage
		if json.Unmarshal(body, &card) == nil {
			name, _ := json.Marshal(s.cfg.MOTD)
			card["name"] = name
			if out, err := json.Marshal(card); err == nil {
				body = out
			}
		}
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

// handleJoin forwards one SDP offer and answers with the rewritten answer.
func (s *Server) handleJoin(w http.ResponseWriter, r *http.Request) {
	networkID := r.PathValue("id")
	offer, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSDPBytes))
	if err != nil {
		http.Error(w, "offer too large", http.StatusRequestEntityTooLarge)
		return
	}
	offer, err = rewriteOffer(offer)
	if err != nil {
		s.logf("join %s from %s: offer: %v", networkID, r.RemoteAddr, err)
		http.Error(w, "invalid offer", http.StatusBadRequest)
		return
	}
	if s.full() {
		http.Error(w, "too many sessions", http.StatusServiceUnavailable)
		return
	}

	var remote netip.AddrPort
	ctx := httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			if ap, err := netip.ParseAddrPort(info.Conn.RemoteAddr().String()); err == nil {
				remote = ap
			}
		},
	})
	req, err := s.newRequest(ctx, http.MethodPost, "/v1/join/"+url.PathEscape(networkID), bytes.NewReader(offer))
	if err != nil {
		http.Error(w, "bad backend", http.StatusBadGateway)
		return
	}
	req.Header.Set("Content-Type", "application/sdp")
	resp, err := s.client.Do(req)
	if err != nil {
		s.logf("join %s: backend: %v", networkID, err)
		http.Error(w, "backend unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxSDPBytes+1))
	if err != nil || len(answer) > maxSDPBytes {
		http.Error(w, "bad backend response", http.StatusBadGateway)
		return
	}
	if resp.StatusCode/100 != 2 {
		// The client treats any non-2xx as a refusal; pass the backend's on.
		if ct := resp.Header.Get("Content-Type"); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(answer)
		return
	}

	info, err := parseAnswer(answer)
	if err != nil {
		s.logf("join %s: answer: %v", networkID, err)
		http.Error(w, "bad backend answer", http.StatusBadGateway)
		return
	}
	target, err := s.mediaTarget(info, remote.Addr())
	if err != nil {
		s.logf("join %s: %v", networkID, err)
		http.Error(w, "bad backend answer", http.StatusBadGateway)
		return
	}
	advertise, err := s.advertiseAddrs(r.Context())
	if err != nil {
		s.logf("join %s: advertise: %v", networkID, err)
		http.Error(w, "relay unavailable", http.StatusServiceUnavailable)
		return
	}
	rewritten, err := rewriteAnswer(answer, advertise, s.cfg.advertisePort)
	if err != nil {
		http.Error(w, "bad backend answer", http.StatusBadGateway)
		return
	}
	if err := s.addSession(info.Ufrag, networkID, target); err != nil {
		s.logf("join %s: %v", networkID, err)
		http.Error(w, "relay unavailable", http.StatusServiceUnavailable)
		return
	}
	if s.cfg.LogConnections {
		log.Printf("bedrock: join %s from %s, media to %s", networkID, r.RemoteAddr, target)
	}
	w.Header().Set("Content-Type", "application/sdp")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(rewritten)
}

const (
	dnsTTL       = 30 * time.Second
	maxAdvertise = 16
)

type dnsEntry struct {
	addrs   []netip.Addr
	expires time.Time
}

// advertiseAddrs returns the advertised IP literals plus the current
// addresses of the advertised host names. A name that fails to resolve keeps
// its last known addresses.
func (s *Server) advertiseAddrs(ctx context.Context) ([]netip.Addr, error) {
	addrs := append([]netip.Addr(nil), s.cfg.advertise...)
	var firstErr error
	for _, host := range s.cfg.advertiseHosts {
		resolved, err := s.lookupAdvertise(ctx, host)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		for _, a := range resolved {
			a = a.Unmap()
			if a.IsValid() && !a.IsUnspecified() && a.Zone() == "" && !slices.Contains(addrs, a) {
				addrs = append(addrs, a)
			}
		}
	}
	if len(addrs) > maxAdvertise {
		addrs = addrs[:maxAdvertise]
	}
	if len(addrs) == 0 {
		if firstErr == nil {
			firstErr = errors.New("no advertised address")
		}
		return nil, firstErr
	}
	return addrs, nil
}

func (s *Server) lookupAdvertise(ctx context.Context, host string) ([]netip.Addr, error) {
	now := time.Now()
	s.dnsMu.Lock()
	entry, ok := s.dnsCache[host]
	s.dnsMu.Unlock()
	if ok && now.Before(entry.expires) {
		return entry.addrs, nil
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.dialTimeout)
	defer cancel()
	addrs, err := s.resolve(ctx, host)
	if err != nil || len(addrs) == 0 {
		if err == nil {
			err = fmt.Errorf("%s has no addresses", host)
		}
		return entry.addrs, err
	}
	s.dnsMu.Lock()
	s.dnsCache[host] = dnsEntry{addrs: addrs, expires: now.Add(dnsTTL)}
	s.dnsMu.Unlock()
	return addrs, nil
}

// mediaTarget decides where a session's UDP goes. signaling is the address
// the signaling request reached, invalid when unknown.
func (s *Server) mediaTarget(info *answerInfo, signaling netip.Addr) (netip.AddrPort, error) {
	cand, ok := pickCandidate(info.Candidates)
	if !ok {
		return netip.AddrPort{}, errors.New("answer has no UDP candidate")
	}
	signaling = signaling.Unmap()
	useSignaling := false
	switch s.cfg.MediaTarget {
	case MediaTargetSignaling:
		if !signaling.IsValid() {
			return netip.AddrPort{}, errors.New("signaling address unknown")
		}
		useSignaling = true
	case MediaTargetAuto:
		useSignaling = signaling.IsValid() && !routable(cand.Addr.Addr()) && routable(signaling)
	}
	if useSignaling {
		return netip.AddrPortFrom(signaling, cand.Addr.Port()), nil
	}
	return cand.Addr, nil
}

func (s *Server) full() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions) >= s.cfg.MaxSessions
}

func (s *Server) addSession(ufrag, networkID string, target netip.AddrPort) error {
	upstream, err := net.DialUDP("udp", nil, net.UDPAddrFromAddrPort(target))
	if err != nil {
		return err
	}
	sess := &session{
		ufrag:     ufrag,
		networkID: networkID,
		target:    target,
		upstream:  upstream,
		created:   time.Now(),
	}
	sess.lastSeen.Store(sess.created.UnixNano())

	s.mu.Lock()
	if s.closed || len(s.sessions) >= s.cfg.MaxSessions {
		s.mu.Unlock()
		_ = upstream.Close()
		return errors.New("session limit reached")
	}
	old := s.sessions[ufrag]
	s.sessions[ufrag] = sess
	s.mu.Unlock()
	if old != nil {
		s.removeSession(old)
	}
	go s.readUpstream(sess)
	return nil
}

func (s *Server) removeSession(sess *session) {
	sess.once.Do(func() {
		s.mu.Lock()
		if s.sessions[sess.ufrag] == sess {
			delete(s.sessions, sess.ufrag)
		}
		for addr, owner := range s.clients {
			if owner == sess {
				delete(s.clients, addr)
			}
		}
		s.mu.Unlock()
		_ = sess.upstream.Close()
		if s.cfg.LogConnections {
			log.Printf("bedrock: session %s closed", sess.networkID)
		}
	})
}

func (s *Server) closeAll() {
	s.mu.Lock()
	s.closed = true
	all := make([]*session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		all = append(all, sess)
	}
	s.mu.Unlock()
	for _, sess := range all {
		s.removeSession(sess)
	}
}

// readMedia forwards client datagrams to their session's backend.
func (s *Server) readMedia() error {
	buf := make([]byte, maxDatagram)
	for {
		n, from, err := s.media.ReadFromUDPAddrPort(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return err
			}
			s.logf("media read: %v", err)
			continue
		}
		from = netip.AddrPortFrom(from.Addr().Unmap(), from.Port())
		pkt := buf[:n]
		sess := s.lookup(from, pkt)
		if sess == nil {
			continue
		}
		sess.lastSeen.Store(time.Now().UnixNano())
		if _, err := sess.upstream.Write(pkt); err != nil {
			s.logf("media to %s: %v", sess.target, err)
		}
	}
}

// lookup returns the session of a client address, or binds the address to a
// session when pkt is a STUN Binding Request naming that session's ufrag.
func (s *Server) lookup(from netip.AddrPort, pkt []byte) *session {
	s.mu.Lock()
	sess := s.clients[from]
	s.mu.Unlock()
	if sess != nil {
		return sess
	}
	ufrag, _, err := bindingUsername(pkt)
	if err != nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess = s.sessions[ufrag]
	if sess == nil {
		return nil
	}
	s.clients[from] = sess
	prev := sess.client.Swap(&from)
	if prev == nil {
		s.logf("session %s bound to %s", sess.networkID, from)
	} else {
		s.logf("session %s moved from %s to %s", sess.networkID, *prev, from)
	}
	return sess
}

// readUpstream forwards backend datagrams to the session's current client.
func (s *Server) readUpstream(sess *session) {
	defer s.removeSession(sess)
	buf := make([]byte, maxDatagram)
	for {
		n, err := sess.upstream.Read(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// ICMP errors surface as read errors on a connected socket;
			// the idle reaper ends sessions that stay unreachable.
			s.logf("media from %s: %v", sess.target, err)
			continue
		}
		client := sess.client.Load()
		if client == nil {
			continue
		}
		sess.lastSeen.Store(time.Now().UnixNano())
		if _, err := s.media.WriteToUDPAddrPort(buf[:n], *client); err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			s.logf("media to %s: %v", *client, err)
		}
	}
}

// reap closes sessions never bound within bind_timeout and sessions idle for
// idle_timeout.
func (s *Server) reap(ctx context.Context) {
	interval := min(s.cfg.bindTimeout, s.cfg.idleTimeout) / 4
	interval = max(interval, 10*time.Millisecond)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			var expired []*session
			s.mu.Lock()
			for _, sess := range s.sessions {
				if sess.client.Load() == nil {
					if now.Sub(sess.created) > s.cfg.bindTimeout {
						expired = append(expired, sess)
					}
				} else if now.Sub(time.Unix(0, sess.lastSeen.Load())) > s.cfg.idleTimeout {
					expired = append(expired, sess)
				}
			}
			s.mu.Unlock()
			for _, sess := range expired {
				s.removeSession(sess)
			}
		}
	}
}

// Sessions reports the number of live sessions.
func (s *Server) Sessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}
