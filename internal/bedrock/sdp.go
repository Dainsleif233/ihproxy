package bedrock

import (
	"bytes"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// NetherNet signals over HTTP with one complete SDP offer and one complete
// SDP answer (full ICE, no trickle). The proxy only touches ICE candidate
// lines: a=fingerprint and a=identity stay byte for byte, so DTLS and the
// identity assertions remain end to end between client and backend.

const (
	maxSDPBytes = 64 << 10
	maxSDPLines = 512
)

var (
	errSDPTooLarge = errors.New("SDP too large")
	errSDPInvalid  = errors.New("invalid SDP")
	errNoUfrag     = errors.New("SDP without a=ice-ufrag")
)

// candidate is one parsed a=candidate line.
type candidate struct {
	Transport string
	Addr      netip.AddrPort
	Type      string
}

// answerInfo is what the proxy needs from a backend answer.
type answerInfo struct {
	Ufrag      string
	Candidates []candidate
}

// splitSDP splits an SDP body into lines without their terminators and
// reports the line ending of the first line.
func splitSDP(sdp []byte) ([]string, string, error) {
	if len(sdp) == 0 || len(sdp) > maxSDPBytes {
		if len(sdp) == 0 {
			return nil, "", errSDPInvalid
		}
		return nil, "", errSDPTooLarge
	}
	if bytes.IndexByte(sdp, 0) >= 0 {
		return nil, "", errSDPInvalid
	}
	text := string(sdp)
	eol := "\r\n"
	if i := strings.IndexByte(text, '\n'); i >= 0 && (i == 0 || text[i-1] != '\r') {
		eol = "\n"
	}
	text = strings.TrimRight(text, "\r\n")
	lines := strings.Split(text, "\n")
	if len(lines) > maxSDPLines {
		return nil, "", errSDPTooLarge
	}
	for i, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		if strings.IndexByte(line, '\r') >= 0 {
			return nil, "", errSDPInvalid
		}
		lines[i] = line
	}
	if !strings.HasPrefix(lines[0], "v=") {
		return nil, "", errSDPInvalid
	}
	return lines, eol, nil
}

func joinSDP(lines []string, eol string) []byte {
	var b bytes.Buffer
	for _, line := range lines {
		b.WriteString(line)
		b.WriteString(eol)
	}
	return b.Bytes()
}

func isCandidateLine(line string) bool {
	return strings.HasPrefix(line, "a=candidate:") || line == "a=end-of-candidates"
}

// rewriteOffer removes every ICE candidate from a client offer. The backend
// then learns the client only from the relay's connectivity checks (as a
// peer-reflexive candidate) and never sends media anywhere but the relay.
func rewriteOffer(offer []byte) ([]byte, error) {
	lines, eol, err := splitSDP(offer)
	if err != nil {
		return nil, err
	}
	out := lines[:0]
	for _, line := range lines {
		if !isCandidateLine(line) {
			out = append(out, line)
		}
	}
	return joinSDP(out, eol), nil
}

// parseAnswer reads the ICE username fragment and the candidates of a backend
// answer. All media sections must share one ufrag (NetherNet uses BUNDLE).
func parseAnswer(answer []byte) (*answerInfo, error) {
	lines, _, err := splitSDP(answer)
	if err != nil {
		return nil, err
	}
	info := &answerInfo{}
	media := false
	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "m="):
			media = true
		case strings.HasPrefix(line, "a=ice-ufrag:"):
			ufrag := strings.TrimPrefix(line, "a=ice-ufrag:")
			if !validUfrag(ufrag) {
				return nil, fmt.Errorf("%w: bad ice-ufrag", errSDPInvalid)
			}
			if info.Ufrag != "" && info.Ufrag != ufrag {
				return nil, fmt.Errorf("%w: several ice-ufrag values", errSDPInvalid)
			}
			info.Ufrag = ufrag
		case strings.HasPrefix(line, "a=candidate:"):
			if c, ok := parseCandidate(strings.TrimPrefix(line, "a=")); ok {
				info.Candidates = append(info.Candidates, c)
			}
		}
	}
	if !media {
		return nil, fmt.Errorf("%w: no media section", errSDPInvalid)
	}
	if info.Ufrag == "" {
		return nil, errNoUfrag
	}
	return info, nil
}

// parseCandidate parses "candidate:<foundation> <component> <transport>
// <priority> <address> <port> typ <type> ...". Candidates for RTCP, non-IP
// addresses (mDNS names) and malformed lines are skipped.
func parseCandidate(s string) (candidate, bool) {
	fields := strings.Fields(strings.TrimPrefix(s, "candidate:"))
	if len(fields) < 8 || fields[1] != "1" || fields[6] != "typ" {
		return candidate{}, false
	}
	addr, err := netip.ParseAddr(fields[4])
	if err != nil {
		return candidate{}, false
	}
	port, err := strconv.ParseUint(fields[5], 10, 16)
	if err != nil || port == 0 {
		return candidate{}, false
	}
	return candidate{
		Transport: strings.ToLower(fields[2]),
		Addr:      netip.AddrPortFrom(addr.Unmap(), uint16(port)),
		Type:      fields[7],
	}, true
}

// rewriteAnswer replaces every candidate of a backend answer with one host
// candidate per advertised address on port, at the end of each media
// section, followed by a=end-of-candidates when the section had one.
func rewriteAnswer(answer []byte, addrs []netip.Addr, port uint16) ([]byte, error) {
	if len(addrs) == 0 || port == 0 {
		return nil, errors.New("no advertised address")
	}
	lines, eol, err := splitSDP(answer)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(lines)+len(addrs)+1)
	inMedia, hadEnd := false, false
	flush := func() {
		if !inMedia {
			return
		}
		for i, addr := range addrs {
			out = append(out, fmt.Sprintf("a=candidate:%d 1 udp %d %s %d typ host", i+1, 2130706431-i, addr.Unmap(), port))
		}
		if hadEnd {
			out = append(out, "a=end-of-candidates")
		}
		hadEnd = false
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "m=") {
			flush()
			inMedia = true
		}
		if line == "a=end-of-candidates" {
			hadEnd = true
			continue
		}
		if strings.HasPrefix(line, "a=candidate:") {
			continue
		}
		out = append(out, line)
	}
	flush()
	return joinSDP(out, eol), nil
}

// validUfrag reports whether s is an ICE username fragment (RFC 8839 §5.4).
func validUfrag(s string) bool {
	if len(s) < 4 || len(s) > 256 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '+' || c == '/') {
			return false
		}
	}
	return true
}

// pickCandidate chooses the backend media candidate: UDP only, preferring a
// server-reflexive candidate, then a globally routable host candidate, then
// any UDP candidate.
func pickCandidate(cands []candidate) (candidate, bool) {
	var best candidate
	bestRank := -1
	for _, c := range cands {
		if c.Transport != "udp" {
			continue
		}
		rank := 0
		switch {
		case c.Type == "srflx":
			rank = 3
		case c.Type == "host" && routable(c.Addr.Addr()):
			rank = 2
		case c.Type == "host":
			rank = 1
		}
		if rank > bestRank {
			best, bestRank = c, rank
		}
	}
	return best, bestRank >= 0
}

func routable(a netip.Addr) bool {
	return a.IsGlobalUnicast() && !a.IsPrivate()
}
