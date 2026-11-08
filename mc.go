package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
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
		value |= uint32(b&0x7F) << (7 * numRead)
		numRead++
		if b&0x80 == 0 {
			return int32(value), nil
		}
	}
}

func writeVarInt(w io.Writer, v int32) error {
	var buf [5]byte
	uv := uint32(v)
	n := 0
	for {
		if uv&^0x7F == 0 {
			buf[n] = byte(uv)
			n++
			break
		}
		buf[n] = byte(uv&0x7F | 0x80)
		uv >>= 7
		n++
	}
	_, err := w.Write(buf[:n])
	return err
}

// readPacket returns the packet body (packet id + payload), without the
// outer length prefix.
func readPacket(r io.Reader) ([]byte, error) {
	length, err := readVarInt(r)
	if err != nil {
		return nil, err
	}
	if length < 0 || length > maxPacketLength {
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
	if err := writeVarInt(w, int32(len(body))); err != nil {
		return err
	}
	_, err := w.Write(body)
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
	return string(buf), nil
}

func writeString(w io.Writer, s string) error {
	if len(s) > 32767 {
		return fmt.Errorf("string too long: %d", len(s))
	}
	if err := writeVarInt(w, int32(len(s))); err != nil {
		return err
	}
	_, err := io.WriteString(w, s)
	return err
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
	return info, nil
}

// buildHandshake creates a handshake packet body, overwriting the host the
// client asked for with the configured one. This is the "HeaderMod" trick:
// the backend validates the hostname inside the packet, not the TCP target.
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
	return readString(r)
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
