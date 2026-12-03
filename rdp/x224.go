// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package rdp

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
)

// Security protocol flags from RDP_NEG_REQ/RDP_NEG_RSP ([MS-RDPBCGR] 2.2.1.1.1).
const (
	protocolRDP      = 0x0
	protocolSSL      = 0x1
	protocolHybrid   = 0x2
	protocolRDSTLS   = 0x4
	protocolHybridEx = 0x8
)

// RDP_NEG_FAILURE codes.
const (
	negFailSSLRequired   = 0x1
	negFailSSLNotAllowed = 0x2
	negFailHybridReqd    = 0x5
)

// readTPKT reads one TPKT-framed packet ([T.123] section 8) and returns
// its payload (without the 4-byte header).
func readTPKT(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	if hdr[0] != 3 {
		return nil, fmt.Errorf("rdp: bad TPKT version %d", hdr[0])
	}
	n := int(binary.BigEndian.Uint16(hdr[2:]))
	if n < 4 {
		return nil, fmt.Errorf("rdp: bad TPKT length %d", n)
	}
	buf := make([]byte, n-4)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// tpkt wraps payload in a TPKT header.
func tpkt(payload []byte) []byte {
	b := make([]byte, 4, 4+len(payload))
	b[0] = 3
	binary.BigEndian.PutUint16(b[2:], uint16(4+len(payload)))
	return append(b, payload...)
}

// x224Data wraps payload in an X.224 Data TPDU and a TPKT header.
func x224Data(payload []byte) []byte {
	b := make([]byte, 0, 7+len(payload))
	b = append(b, 3, 0, 0, 0, 2, 0xF0, 0x80)
	b = append(b, payload...)
	binary.BigEndian.PutUint16(b[2:], uint16(len(b)))
	return b
}

// parseX224Data strips the X.224 Data TPDU header from a TPKT payload.
func parseX224Data(p []byte) ([]byte, error) {
	if len(p) < 3 || p[1] != 0xF0 {
		return nil, fmt.Errorf("rdp: not an X.224 data TPDU")
	}
	li := int(p[0])
	if li+1 > len(p) {
		return nil, errShort
	}
	return p[li+1:], nil
}

// connectionRequest is the parsed X.224 Connection Request.
type connectionRequest struct {
	cookie    string // routing token or "Cookie: mstshash=..." line, if any
	hasNegReq bool
	negFlags  uint8
	protocols uint32 // requestedProtocols
}

func parseConnectionRequest(p []byte) (*connectionRequest, error) {
	// X.224 CR TPDU: LI, CR|CDT (0xE0), DST-REF(2), SRC-REF(2), class(1).
	if len(p) < 7 || p[1]&0xF0 != 0xE0 {
		return nil, fmt.Errorf("rdp: not an X.224 connection request")
	}
	li := int(p[0])
	if li+1 > len(p) || li < 6 {
		return nil, errShort
	}
	rest := p[7 : li+1]
	cr := &connectionRequest{}
	// An optional routing token or cookie line precedes the RDP_NEG_REQ.
	if i := bytes.Index(rest, []byte("\r\n")); i >= 0 && (bytes.HasPrefix(rest, []byte("Cookie:")) || bytes.HasPrefix(rest, []byte("tsv:"))) {
		cr.cookie = string(rest[:i])
		rest = rest[i+2:]
	}
	if len(rest) >= 8 && rest[0] == 0x01 {
		cr.hasNegReq = true
		cr.negFlags = rest[1]
		cr.protocols = binary.LittleEndian.Uint32(rest[4:])
	}
	return cr, nil
}

// connectionConfirm builds the X.224 Connection Confirm carrying an
// RDP_NEG_RSP that selects protocol.
func connectionConfirm(protocol uint32) []byte {
	w := &writer{}
	w.u8(14)   // LI
	w.u8(0xD0) // CC
	w.u16be(0) // DST-REF
	w.u16be(0x1234)
	w.u8(0) // class 0
	w.u8(0x02)
	// Flags: EXTENDED_CLIENT_DATA_SUPPORTED (0x01).
	w.u8(0x01)
	w.u16(8)
	w.u32(protocol)
	return tpkt(w.b)
}

// connectionFailure builds an X.224 Connection Confirm carrying an
// RDP_NEG_FAILURE.
func connectionFailure(code uint32) []byte {
	w := &writer{}
	w.u8(14)
	w.u8(0xD0)
	w.u16be(0)
	w.u16be(0x1234)
	w.u8(0)
	w.u8(0x03)
	w.u8(0)
	w.u16(8)
	w.u32(code)
	return tpkt(w.b)
}
