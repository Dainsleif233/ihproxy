package bedrock

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"strings"
	"testing"
)

const testOffer = "v=0\r\n" +
	"o=- 123 2 IN IP4 127.0.0.1\r\n" +
	"s=-\r\n" +
	"t=0 0\r\n" +
	"a=group:BUNDLE 0\r\n" +
	"a=fingerprint:sha-256 AA:BB\r\n" +
	"a=identity:eyJpZHAiOnt9fQ==\r\n" +
	"m=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\n" +
	"c=IN IP4 0.0.0.0\r\n" +
	"a=ice-ufrag:cli1\r\n" +
	"a=ice-pwd:clientpasswordclientpass\r\n" +
	"a=setup:actpass\r\n" +
	"a=mid:0\r\n" +
	"a=candidate:1 1 udp 2130706431 192.168.1.100 12345 typ host\r\n" +
	"a=candidate:2 1 udp 1694498815 203.0.113.50 54321 typ srflx raddr 192.168.1.100 rport 12345\r\n" +
	"a=end-of-candidates\r\n"

const testAnswer = "v=0\r\n" +
	"o=- 987 2 IN IP4 127.0.0.1\r\n" +
	"s=-\r\n" +
	"t=0 0\r\n" +
	"a=group:BUNDLE 0\r\n" +
	"a=fingerprint:sha-256 11:22\r\n" +
	"a=identity:c2VydmVy\r\n" +
	"m=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\n" +
	"c=IN IP4 0.0.0.0\r\n" +
	"a=ice-ufrag:srv1\r\n" +
	"a=ice-pwd:serverpasswordserverpass\r\n" +
	"a=setup:active\r\n" +
	"a=mid:0\r\n" +
	"a=candidate:1 1 udp 2130706431 10.0.0.50 23456 typ host\r\n" +
	"a=candidate:2 1 udp 1694498815 198.51.100.7 19132 typ srflx raddr 10.0.0.50 rport 23456\r\n" +
	"a=candidate:3 1 tcp 1518280447 198.51.100.7 9 typ host tcptype active\r\n" +
	"a=end-of-candidates\r\n"

func TestRewriteOfferRemovesOnlyCandidates(t *testing.T) {
	out, err := rewriteOffer([]byte(testOffer))
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if strings.Contains(s, "a=candidate") || strings.Contains(s, "end-of-candidates") {
		t.Fatalf("candidates kept:\n%s", s)
	}
	for _, keep := range []string{"a=fingerprint:sha-256 AA:BB\r\n", "a=identity:eyJpZHAiOnt9fQ==\r\n", "a=ice-ufrag:cli1\r\n", "a=mid:0\r\n"} {
		if !strings.Contains(s, keep) {
			t.Fatalf("missing %q:\n%s", keep, s)
		}
	}
}

func TestParseAnswer(t *testing.T) {
	info, err := parseAnswer([]byte(testAnswer))
	if err != nil {
		t.Fatal(err)
	}
	if info.Ufrag != "srv1" || len(info.Candidates) != 3 {
		t.Fatalf("unexpected info %+v", info)
	}
	c, ok := pickCandidate(info.Candidates)
	if !ok || c.Type != "srflx" || c.Addr != netip.MustParseAddrPort("198.51.100.7:19132") {
		t.Fatalf("picked %+v", c)
	}
}

func TestPickCandidatePrefersRoutableHost(t *testing.T) {
	c, ok := pickCandidate([]candidate{
		{"udp", netip.MustParseAddrPort("10.0.0.1:1"), "host"},
		{"udp", netip.MustParseAddrPort("198.51.100.1:2"), "host"},
		{"tcp", netip.MustParseAddrPort("198.51.100.2:3"), "srflx"},
	})
	if !ok || c.Addr.Port() != 2 {
		t.Fatalf("picked %+v", c)
	}
	if _, ok := pickCandidate(nil); ok {
		t.Fatal("picked from nothing")
	}
}

func TestRewriteAnswer(t *testing.T) {
	addrs := []netip.Addr{netip.MustParseAddr("203.0.113.9"), netip.MustParseAddr("2001:db8::9")}
	out, err := rewriteAnswer([]byte(testAnswer), addrs, 19132)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	want := "a=mid:0\r\n" +
		"a=candidate:1 1 udp 2130706431 203.0.113.9 19132 typ host\r\n" +
		"a=candidate:2 1 udp 2130706430 2001:db8::9 19132 typ host\r\n" +
		"a=end-of-candidates\r\n"
	if !strings.HasSuffix(s, want) {
		t.Fatalf("unexpected answer:\n%s", s)
	}
	if strings.Contains(s, "10.0.0.50") || strings.Contains(s, "198.51.100.7") {
		t.Fatalf("backend address leaked:\n%s", s)
	}
	if !strings.Contains(s, "a=fingerprint:sha-256 11:22\r\na=identity:c2VydmVy\r\n") {
		t.Fatalf("identity changed:\n%s", s)
	}
}

func TestRewriteAnswerKeepsLFEndings(t *testing.T) {
	answer := strings.ReplaceAll(testAnswer, "\r\n", "\n")
	out, err := rewriteAnswer([]byte(answer), []netip.Addr{netip.MustParseAddr("203.0.113.9")}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "\r") {
		t.Fatal("CRLF introduced")
	}
}

func TestSDPRejectsMalformed(t *testing.T) {
	for _, tc := range []struct {
		name string
		sdp  string
		want error
	}{
		{"empty", "", errSDPInvalid},
		{"no version", "o=- 1 1 IN IP4 0.0.0.0\r\n", errSDPInvalid},
		{"nul", "v=0\r\n\x00\r\n", errSDPInvalid},
		{"lone CR", "v=0\r\na=x\ry\r\n", errSDPInvalid},
		{"too large", "v=0\r\n" + strings.Repeat("a", maxSDPBytes), errSDPTooLarge},
		{"no ufrag", "v=0\r\nm=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\n", errNoUfrag},
		{"no media", "v=0\r\na=ice-ufrag:abcd\r\n", errSDPInvalid},
		{"two ufrags", "v=0\r\nm=application 9 x y\r\na=ice-ufrag:abcd\r\nm=application 9 x y\r\na=ice-ufrag:efgh\r\n", errSDPInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseAnswer([]byte(tc.sdp)); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// stunBinding builds a Binding Request carrying USERNAME and a dummy
// MESSAGE-INTEGRITY, as an ICE agent sends it.
func stunBinding(username string) []byte {
	attr := func(typ uint16, value []byte) []byte {
		b := make([]byte, 4, 4+len(value)+3)
		binary.BigEndian.PutUint16(b[0:2], typ)
		binary.BigEndian.PutUint16(b[2:4], uint16(len(value)))
		b = append(b, value...)
		for len(b)%4 != 0 {
			b = append(b, 0)
		}
		return b
	}
	body := append(attr(stunAttrUsername, []byte(username)), attr(stunAttrIntegrity, make([]byte, 20))...)
	msg := make([]byte, stunHeaderSize, stunHeaderSize+len(body))
	binary.BigEndian.PutUint16(msg[0:2], stunBindingRequest)
	binary.BigEndian.PutUint16(msg[2:4], uint16(len(body)))
	binary.BigEndian.PutUint32(msg[4:8], stunMagicCookie)
	copy(msg[8:20], "transaction1")
	return append(msg, body...)
}

func TestBindingUsername(t *testing.T) {
	server, client, err := bindingUsername(stunBinding("srv1:cli1"))
	if err != nil || server != "srv1" || client != "cli1" {
		t.Fatalf("got %q %q %v", server, client, err)
	}
	dtls := append([]byte{22, 0xfe, 0xfd}, make([]byte, 30)...)
	for name, pkt := range map[string][]byte{
		"dtls":      dtls,
		"short":     stunBinding("srv1:cli1")[:19],
		"truncated": stunBinding("srv1:cli1")[:24],
		"no colon":  stunBinding("srv1cli1"),
		"bad ufrag": stunBinding("s!:cli1"),
	} {
		if _, _, err := bindingUsername(pkt); !errors.Is(err, errNotBinding) {
			t.Fatalf("%s accepted: %v", name, err)
		}
	}
}
