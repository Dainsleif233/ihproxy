package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"unicode/utf8"
)

// Minecraft Java Edition protocol primitives, reimplemented from the
// behaviour observed in ih-accel. Only the pieces the proxy needs are here.

const (
	packetIDHandshake   = 0x00
	packetIDStatusReq   = 0x00
	packetIDStatusRes   = 0x00
	packetIDPing        = 0x01
	packetIDPong        = 0x01
	packetIDLoginStart  = 0x00
	packetIDDisconnect  = 0x00
	maxPacketLength     = 1 << 21 // 2 MiB, generous but bounded
	maxHandshakeAddrLen = 255
	maxHandshakeLength  = 32767 + 16 // includes optional trusted forwarding suffix
	maxLoginStartLength = 1024
	maxStatusLength     = 9 // packet id + int64 ping
	stateStatus         = 1
	stateLogin          = 2
)

var (
	errVarIntTooLong  = errors.New("varint is too long")
	errPacketTooLarge = errors.New("packet length exceeds limit")
	errShortPacket    = errors.New("short packet")
)

// readVarInt reads a Minecraft protocol VarInt (max 5 bytes, 32-bit).
func readVarInt(r io.Reader) (int32, error) {
	var value uint32
	var numRead int
	var buf [1]byte
	for {
		if numRead >= 5 {
			return 0, errVarIntTooLong
		}
		if _, err := io.ReadFull(r, buf[:]); err != nil {
			return 0, err
		}
		b := buf[0]
		if numRead == 4 && b > 0x0f {
			return 0, errVarIntTooLong
		}
		value |= uint32(b&0x7F) << (7 * numRead)
		numRead++
		if b&0x80 == 0 {
			return int32(value), nil
		}
	}
}

func writeVarInt(w io.Writer, v int32) error {
	var buf [5]byte
	n := putVarInt(buf[:], v)
	return writeFull(w, buf[:n])
}

func putVarInt(buf []byte, v int32) int {
	uv := uint32(v)
	n := 0
	for {
		if uv&^0x7F == 0 {
			buf[n] = byte(uv)
			return n + 1
		}
		buf[n] = byte(uv&0x7F | 0x80)
		uv >>= 7
		n++
	}
}

// readPacket returns the packet body (packet id + payload), without the
// outer length prefix.
func readPacket(r io.Reader) ([]byte, error) {
	return readPacketLimit(r, maxPacketLength)
}

func readPacketLimit(r io.Reader, limit int32) ([]byte, error) {
	length, err := readVarInt(r)
	if err != nil {
		return nil, err
	}
	if length < 0 || length > limit {
		return nil, errPacketTooLarge
	}
	if length == 0 {
		return nil, errShortPacket
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	return body, nil
}

// writePacket frames body with its length prefix.
func writePacket(w io.Writer, body []byte) error {
	if len(body) == 0 || len(body) > maxPacketLength {
		return errPacketTooLarge
	}
	if err := writeVarInt(w, int32(len(body))); err != nil {
		return err
	}
	return writeFull(w, body)
}

// writePacketPair batches two complete protocol frames while preserving their
// independent length prefixes and opaque bodies.
func writePacketPair(w io.Writer, first, second []byte) error {
	if len(first) == 0 || len(first) > maxPacketLength || len(second) == 0 || len(second) > maxPacketLength {
		return errPacketTooLarge
	}
	var firstPrefix, secondPrefix [5]byte
	firstPrefixLen := putVarInt(firstPrefix[:], int32(len(first)))
	secondPrefixLen := putVarInt(secondPrefix[:], int32(len(second)))
	buffers := net.Buffers{firstPrefix[:firstPrefixLen], first, secondPrefix[:secondPrefixLen], second}
	expected := int64(firstPrefixLen + len(first) + secondPrefixLen + len(second))
	written, err := buffers.WriteTo(w)
	if err != nil {
		return err
	}
	if written != expected {
		return io.ErrShortWrite
	}
	return nil
}

func writeFull(w io.Writer, p []byte) error {
	n, err := w.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	return err
}

// readString reads a VarInt-prefixed UTF-8 string.
func readString(r io.Reader) (string, error) {
	n, err := readVarInt(r)
	if err != nil {
		return "", err
	}
	if n < 0 || n > 32767 {
		return "", fmt.Errorf("invalid string length %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return "", err
	}
	if !utf8.Valid(buf) {
		return "", fmt.Errorf("invalid UTF-8 string")
	}
	return string(buf), nil
}

func writeString(w io.Writer, s string) error {
	if len(s) > 32767 {
		return fmt.Errorf("string too long: %d", len(s))
	}
	if err := writeVarInt(w, int32(len(s))); err != nil {
		return err
	}
	return writeFull(w, []byte(s))
}

type handshakeInfo struct {
	ProtocolVersion int32
	ServerAddress   string
	ServerPort      uint16
	NextState       int32
}

// parseHandshake decodes a handshake packet body (id + fields).
func parseHandshake(body []byte) (*handshakeInfo, error) {
	r := bytes.NewReader(body)
	id, err := readVarInt(r)
	if err != nil {
		return nil, err
	}
	if id != packetIDHandshake {
		return nil, fmt.Errorf("unexpected handshake packet id %#x", id)
	}
	info := &handshakeInfo{}
	if info.ProtocolVersion, err = readVarInt(r); err != nil {
		return nil, err
	}
	if info.ServerAddress, err = readString(r); err != nil {
		return nil, err
	}
	if r.Len() < 2 {
		return nil, errShortPacket
	}
	var portBuf [2]byte
	if _, err := io.ReadFull(r, portBuf[:]); err != nil {
		return nil, err
	}
	info.ServerPort = binary.BigEndian.Uint16(portBuf[:])
	if info.NextState, err = readVarInt(r); err != nil {
		return nil, err
	}
	if r.Len() != 0 {
		return nil, fmt.Errorf("trailing handshake data")
	}
	return info, nil
}

// buildHandshake creates a handshake packet body, overwriting the host the
// client asked for with the configured one. This is the "HeaderMod" trick:
// backend virtual-host routing can use the hostname inside this packet.
func buildHandshake(protocolVersion int32, host string, port uint16, nextState int32) ([]byte, error) {
	var buf bytes.Buffer
	_ = writeVarInt(&buf, packetIDHandshake)
	_ = writeVarInt(&buf, protocolVersion)
	if err := writeString(&buf, host); err != nil {
		return nil, err
	}
	var portBuf [2]byte
	binary.BigEndian.PutUint16(portBuf[:], port)
	buf.Write(portBuf[:])
	_ = writeVarInt(&buf, nextState)
	return buf.Bytes(), nil
}

// loginStartUsername extracts the username from a Login Start packet body.
func loginStartUsername(body []byte) (string, error) {
	r := bytes.NewReader(body)
	id, err := readVarInt(r)
	if err != nil {
		return "", err
	}
	if id != packetIDLoginStart {
		return "", fmt.Errorf("unexpected login packet id %#x", id)
	}
	name, err := readString(r)
	if err != nil {
		return "", err
	}
	if len(name) == 0 || len(name) > 16 {
		return "", fmt.Errorf("invalid username length")
	}
	for _, c := range []byte(name) {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
			return "", fmt.Errorf("invalid username")
		}
	}
	return name, nil
}

// buildDisconnectPacket builds a login-state disconnect with a plain chat
// message ({"text": reason}).
func buildDisconnectPacket(reason string) ([]byte, error) {
	payload := "{\"text\":" + jsonString(reason) + "}"
	var buf bytes.Buffer
	_ = writeVarInt(&buf, packetIDDisconnect)
	if err := writeString(&buf, payload); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
