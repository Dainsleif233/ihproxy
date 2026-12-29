package bedrock

import (
	"encoding/binary"
	"errors"
	"strings"
)

const (
	stunHeaderSize     = 20
	stunMagicCookie    = 0x2112A442
	stunBindingRequest = 0x0001
	stunAttrUsername   = 0x0006
	stunAttrIntegrity  = 0x0008
)

var errNotBinding = errors.New("not a STUN Binding Request with a USERNAME")

// bindingUsername returns the two halves of the USERNAME of a STUN Binding
// Request. In an ICE connectivity check from the client (RFC 8445 §7.2.2) it
// is "<answer ufrag>:<offer ufrag>", so the first half names the session.
// Message integrity is not checked: the relay has no ICE password and the
// backend verifies it.
func bindingUsername(b []byte) (serverUfrag, clientUfrag string, err error) {
	if len(b) < stunHeaderSize || b[0]&0xC0 != 0 {
		return "", "", errNotBinding
	}
	if binary.BigEndian.Uint16(b[0:2]) != stunBindingRequest || binary.BigEndian.Uint32(b[4:8]) != stunMagicCookie {
		return "", "", errNotBinding
	}
	length := int(binary.BigEndian.Uint16(b[2:4]))
	if length%4 != 0 || stunHeaderSize+length != len(b) {
		return "", "", errNotBinding
	}
	attrs := b[stunHeaderSize:]
	for len(attrs) >= 4 {
		typ := binary.BigEndian.Uint16(attrs[0:2])
		alen := int(binary.BigEndian.Uint16(attrs[2:4]))
		padded := (alen + 3) &^ 3
		if 4+padded > len(attrs) {
			return "", "", errNotBinding
		}
		value := attrs[4 : 4+alen]
		switch typ {
		case stunAttrUsername:
			server, client, ok := strings.Cut(string(value), ":")
			if !ok || !validUfrag(server) || !validUfrag(client) {
				return "", "", errNotBinding
			}
			return server, client, nil
		case stunAttrIntegrity:
			// Attributes after MESSAGE-INTEGRITY are not covered by it.
			return "", "", errNotBinding
		}
		attrs = attrs[4+padded:]
	}
	return "", "", errNotBinding
}
