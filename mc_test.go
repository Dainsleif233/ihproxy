package main

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

func TestVarIntRoundTripAndOverflow(t *testing.T) {
	for _, v := range []int32{0, 127, 128, 2147483647, -1, -2147483648} {
		var b bytes.Buffer
		if err := writeVarInt(&b, v); err != nil {
			t.Fatal(err)
		}
		got, err := readVarInt(&b)
		if err != nil || got != v {
			t.Fatalf("%d -> %d, %v", v, got, err)
		}
	}
	for _, data := range [][]byte{{0xff, 0xff, 0xff, 0xff, 0x10}, {0x80, 0x80, 0x80, 0x80, 0x80, 0}} {
		if _, err := readVarInt(bytes.NewReader(data)); !errors.Is(err, errVarIntTooLong) {
			t.Fatalf("overflow accepted: %x %v", data, err)
		}
	}
}

func TestStageLimitsRejectBeforeBodyRead(t *testing.T) {
	for _, limit := range []int32{maxHandshakeLength, maxLoginStartLength, maxStatusLength} {
		var header bytes.Buffer
		_ = writeVarInt(&header, limit+1)
		if _, err := readPacketLimit(&header, limit); !errors.Is(err, errPacketTooLarge) {
			t.Fatalf("limit %d: %v", limit, err)
		}
	}
}

func TestLoginStartKeepsVersionSpecificBytes(t *testing.T) {
	m := startMockBackend(t)
	defer m.ln.Close()
	ln, _ := startProxy(t, testConfig(m.ln.Addr().String()))
	defer ln.Close()
	c := clientLogin(t, ln.Addr().String(), "x")
	got := m.next(t)
	var want bytes.Buffer
	_ = writeVarInt(&want, packetIDLoginStart)
	_ = writeString(&want, "Steve")
	want.Write(make([]byte, 16))
	if !bytes.Equal(got.body, want.Bytes()) {
		t.Fatalf("Login Start modified: %x", got.body)
	}
	if got.hs.ProtocolVersion != 766 {
		t.Fatalf("protocol changed: %d", got.hs.ProtocolVersion)
	}
	readClientPacket(t, c)
}

type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) { return len(p) - 1, nil }
func TestFramingRejectsShortWrite(t *testing.T) {
	if err := writePacket(shortWriter{}, []byte{0, 1, 2}); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short write lost: %v", err)
	}
}

func TestWritePacketPairPreservesFrameBoundaries(t *testing.T) {
	first := []byte{packetIDHandshake, 0x01, 0x02, 0x03}
	second := []byte{packetIDLoginStart, 0x04, 0x05, 0x06, 0x07}
	var got bytes.Buffer
	if err := writePacketPair(&got, first, second); err != nil {
		t.Fatal(err)
	}
	firstGot, err := readPacket(&got)
	if err != nil {
		t.Fatalf("read first frame: %v", err)
	}
	secondGot, err := readPacket(&got)
	if err != nil {
		t.Fatalf("read second frame: %v", err)
	}
	if !bytes.Equal(firstGot, first) || !bytes.Equal(secondGot, second) || got.Len() != 0 {
		t.Fatalf("frame stream changed: first=%x second=%x remaining=%d", firstGot, secondGot, got.Len())
	}
}

func TestWritePacketPairRejectsShortWrite(t *testing.T) {
	if err := writePacketPair(shortWriter{}, []byte{0, 1}, []byte{0, 2}); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short write lost: %v", err)
	}
}

func TestMalformedProtocolFields(t *testing.T) {
	if _, err := readString(bytes.NewReader([]byte{1, 0xff})); err == nil {
		t.Fatal("invalid UTF-8 accepted")
	}
	hs, _ := buildHandshake(47, "x", 25565, stateLogin)
	if _, err := parseHandshake(append(hs, 0)); err == nil {
		t.Fatal("trailing handshake bytes accepted")
	}
	for _, name := range []string{"", "abcdefghijklmnopq", "bad\nname", "bad.name"} {
		var b bytes.Buffer
		_ = writeVarInt(&b, 0)
		_ = writeString(&b, name)
		if _, err := loginStartUsername(b.Bytes()); err == nil {
			t.Fatalf("invalid name accepted: %q", name)
		}
	}
}
