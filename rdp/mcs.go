// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package rdp

import (
	"bytes"
	"encoding/binary"
	"fmt"
)

// MCS channel IDs used by the server.
const (
	ioChannelID     = 1003
	serverChannelID = 1002 // pduSource for server-originated share PDUs
	firstVChannelID = 1004
)

// DomainMCSPDU choice values ([T.125]).
const (
	mcsErectDomainRequest    = 1
	mcsDisconnectProviderUlt = 8
	mcsAttachUserRequest     = 10
	mcsAttachUserConfirm     = 11
	mcsChannelJoinRequest    = 14
	mcsChannelJoinConfirm    = 15
	mcsSendDataRequest       = 25
	mcsSendDataIndication    = 26
)

// berTLV reads one BER tag-length-value from r. It supports the
// single-byte and two-byte (high tag number) tag forms that MCS uses.
func berTLV(r *reader) (tag uint16, val []byte) {
	t := uint16(r.u8())
	if t&0x1F == 0x1F {
		t = t<<8 | uint16(r.u8())
	}
	n := int(r.u8())
	if n&0x80 != 0 {
		nb := n & 0x7F
		if nb > 3 {
			r.err = fmt.Errorf("rdp: BER length too long")
			return 0, nil
		}
		n = 0
		for range nb {
			n = n<<8 | int(r.u8())
		}
	}
	return t, r.take(n)
}

func berAppendLen(b []byte, n int) []byte {
	switch {
	case n < 0x80:
		return append(b, byte(n))
	case n < 0x100:
		return append(b, 0x81, byte(n))
	default:
		return append(b, 0x82, byte(n>>8), byte(n))
	}
}

func berAppendTLV(b []byte, tag []byte, val []byte) []byte {
	b = append(b, tag...)
	b = berAppendLen(b, len(val))
	return append(b, val...)
}

func berInt(v uint32) []byte {
	switch {
	case v < 0x80:
		return []byte{0x02, 1, byte(v)}
	case v < 0x8000:
		return []byte{0x02, 2, byte(v >> 8), byte(v)}
	default:
		return []byte{0x02, 3, byte(v >> 16), byte(v >> 8), byte(v)}
	}
}

// parseConnectInitial parses an MCS Connect-Initial PDU and returns the
// GCC client data blocks it carries.
func parseConnectInitial(p []byte) ([]byte, error) {
	r := &reader{b: p}
	tag, body := berTLV(r)
	if r.err != nil {
		return nil, r.err
	}
	if tag != 0x7F65 {
		return nil, fmt.Errorf("rdp: expected MCS Connect-Initial, got tag %#x", tag)
	}
	r = &reader{b: body}
	berTLV(r) // callingDomainSelector
	berTLV(r) // calledDomainSelector
	berTLV(r) // upwardFlag
	berTLV(r) // targetParameters
	berTLV(r) // minimumParameters
	berTLV(r) // maximumParameters
	tag, ud := berTLV(r)
	if r.err != nil {
		return nil, r.err
	}
	if tag != 0x04 {
		return nil, fmt.Errorf("rdp: expected userData octet string, got tag %#x", tag)
	}
	// The user data is a T.124 GCC Conference Create Request. Rather than
	// fully decode its PER encoding, find the H.221 non-standard key
	// "Duca" that immediately precedes the client data blocks.
	i := bytes.Index(ud, []byte("Duca"))
	if i < 0 {
		return nil, fmt.Errorf("rdp: no client data in GCC conference create request")
	}
	r = &reader{b: ud[i+4:]}
	n := perLen(r)
	blocks := r.take(n)
	if r.err != nil {
		return nil, r.err
	}
	return blocks, nil
}

func perLen(r *reader) int {
	b := int(r.u8())
	if b&0x80 != 0 {
		return (b&0x7F)<<8 | int(r.u8())
	}
	return b
}

func perAppendLen(b []byte, n int) []byte {
	if n < 0x80 {
		return append(b, byte(n))
	}
	return append(b, byte(0x80|n>>8), byte(n))
}

// connectResponse builds the MCS Connect-Response wrapping a GCC Conference
// Create Response that carries serverData.
func connectResponse(serverData []byte) []byte {
	// GCC Conference Create Response, PER encoded ([T.124]).
	var inner []byte
	inner = append(inner, 0x14)       // ConnectGCCPDU: conferenceCreateResponse
	inner = append(inner, 0x76, 0x0A) // nodeID (0x79F3 - 1001)
	inner = append(inner, 0x01, 0x01) // tag = 1
	inner = append(inner, 0x00)       // result = success
	inner = append(inner, 0x01)       // number of userData sets
	inner = append(inner, 0xC0)       // h221NonStandard key choice
	inner = append(inner, 0x00)       // key length (4 - 4)
	inner = append(inner, "McDn"...)
	inner = perAppendLen(inner, len(serverData))
	inner = append(inner, serverData...)

	var gcc []byte
	gcc = append(gcc, 0x00)                               // ConnectData.key: object
	gcc = append(gcc, 0x05, 0x00, 0x14, 0x7C, 0x00, 0x01) // T.124 OID
	gcc = perAppendLen(gcc, len(inner))
	gcc = append(gcc, inner...)

	var dp []byte
	for _, v := range []uint32{34, 3, 0, 1, 0, 1, 0xFFF8, 2} {
		dp = append(dp, berInt(v)...)
	}

	var body []byte
	body = append(body, 0x0A, 0x01, 0x00) // result: rt-successful
	body = append(body, 0x02, 0x01, 0x00) // calledConnectId
	body = berAppendTLV(body, []byte{0x30}, dp)
	body = berAppendTLV(body, []byte{0x04}, gcc)
	return berAppendTLV(nil, []byte{0x7F, 0x66}, body)
}

// clientData holds the fields of the GCC client data blocks that the
// server uses.
type clientData struct {
	version              uint32
	width, height        int
	colorDepth           uint16
	keyboardLayout       uint32
	clientBuild          uint32
	clientName           string
	keyboardType         uint32
	highColorDepth       uint16
	supportedColorDepths uint16
	earlyCapabilityFlags uint16
	selectedProtocol     uint32
	channels             []string
	channelOpts          []uint32
}

const (
	rnsUD24BPPSupport = 0x0001
	rnsUD16BPPSupport = 0x0002
	rnsUD32BPPSupport = 0x0008

	rnsUDCSWant32BPPSession = 0x0002
)

func parseClientData(blocks []byte) (*clientData, error) {
	cd := &clientData{}
	r := &reader{b: blocks}
	for r.len() >= 4 && r.err == nil {
		typ := r.u16()
		n := int(r.u16())
		if n < 4 {
			return nil, fmt.Errorf("rdp: bad client data block length %d", n)
		}
		b := &reader{b: r.take(n - 4)}
		switch typ {
		case 0xC001: // CS_CORE
			cd.version = b.u32()
			cd.width = int(b.u16())
			cd.height = int(b.u16())
			cd.colorDepth = b.u16()
			b.u16() // SASSequence
			cd.keyboardLayout = b.u32()
			cd.clientBuild = b.u32()
			cd.clientName = utf16String(b.take(32))
			cd.keyboardType = b.u32()
			b.u32() // keyboardSubType
			b.u32() // keyboardFunctionKey
			b.take(64)
			if b.err != nil {
				return nil, fmt.Errorf("rdp: short CS_CORE: %w", b.err)
			}
			// The remaining fields are optional; stop at the first missing one.
			if b.len() < 2 {
				break
			}
			b.u16() // postBeta2ColorDepth
			if b.len() < 2 {
				break
			}
			b.u16() // clientProductId
			if b.len() < 4 {
				break
			}
			b.u32() // serialNumber
			if b.len() < 2 {
				break
			}
			cd.highColorDepth = b.u16()
			if b.len() < 2 {
				break
			}
			cd.supportedColorDepths = b.u16()
			if b.len() < 2 {
				break
			}
			cd.earlyCapabilityFlags = b.u16()
			if b.len() < 64 {
				break
			}
			b.take(64) // clientDigProductId
			if b.len() < 2 {
				break
			}
			b.u8() // connectionType
			b.u8() // pad
			if b.len() < 4 {
				break
			}
			cd.selectedProtocol = b.u32()
		case 0xC003: // CS_NET
			count := int(b.u32())
			if count > 31 {
				return nil, fmt.Errorf("rdp: too many channels (%d)", count)
			}
			for range count {
				name := b.take(8)
				opts := b.u32()
				if b.err != nil {
					return nil, fmt.Errorf("rdp: short CS_NET: %w", b.err)
				}
				cd.channels = append(cd.channels, string(bytes.TrimRight(name, "\x00")))
				cd.channelOpts = append(cd.channelOpts, opts)
			}
		}
	}
	if r.err != nil {
		return nil, r.err
	}
	return cd, nil
}

// serverData builds the GCC server data blocks.
func serverData(requestedProtocols uint32, numChannels int) []byte {
	w := &writer{}
	// SC_CORE.
	w.u16(0x0C01)
	w.u16(16)
	w.u32(0x00080004) // RDP 5.0+
	w.u32(requestedProtocols)
	w.u32(0) // earlyCapabilityFlags

	// SC_NET.
	pad := numChannels%2 == 1
	n := 8 + 2*numChannels
	if pad {
		n += 2
	}
	w.u16(0x0C03)
	w.u16(uint16(n))
	w.u16(ioChannelID)
	w.u16(uint16(numChannels))
	for i := range numChannels {
		w.u16(uint16(firstVChannelID + i))
	}
	if pad {
		w.u16(0)
	}

	// SC_SECURITY: no Standard RDP Security; TLS provides it.
	w.u16(0x0C02)
	w.u16(12)
	w.u32(0) // encryptionMethod
	w.u32(0) // encryptionLevel
	return w.b
}

// domainPDU is a decoded DomainMCSPDU sent by the client after the
// connect phase.
type domainPDU struct {
	choice    int
	initiator uint16 // user ID (already offset by 1001)
	channelID uint16
	data      []byte // for SendDataRequest
}

func parseDomainPDU(p []byte) (*domainPDU, error) {
	r := &reader{b: p}
	d := &domainPDU{choice: int(r.u8() >> 2)}
	switch d.choice {
	case mcsSendDataRequest:
		d.initiator = r.u16be() + 1001
		d.channelID = r.u16be()
		r.u8() // dataPriority and segmentation
		n := perLen(r)
		d.data = r.take(n)
	case mcsChannelJoinRequest:
		d.initiator = r.u16be() + 1001
		d.channelID = r.u16be()
	case mcsErectDomainRequest, mcsAttachUserRequest, mcsDisconnectProviderUlt:
		// No fields the server needs.
	default:
		return nil, fmt.Errorf("rdp: unsupported MCS PDU choice %d", d.choice)
	}
	if r.err != nil {
		return nil, r.err
	}
	return d, nil
}

func attachUserConfirm(userID uint16) []byte {
	return []byte{mcsAttachUserConfirm<<2 | 2, 0, byte((userID - 1001) >> 8), byte(userID - 1001)}
}

func channelJoinConfirm(userID, channelID uint16) []byte {
	b := []byte{mcsChannelJoinConfirm<<2 | 2, 0}
	b = binary.BigEndian.AppendUint16(b, userID-1001)
	b = binary.BigEndian.AppendUint16(b, channelID)
	b = binary.BigEndian.AppendUint16(b, channelID)
	return b
}

// sendDataIndication wraps data in an MCS SendDataIndication on channelID.
func sendDataIndication(channelID uint16, data []byte) []byte {
	b := make([]byte, 0, 8+len(data))
	b = append(b, mcsSendDataIndication<<2)
	b = binary.BigEndian.AppendUint16(b, serverChannelID-1001)
	b = binary.BigEndian.AppendUint16(b, channelID)
	b = append(b, 0x70) // dataPriority high, segmentation begin|end
	b = perAppendLen(b, len(data))
	return append(b, data...)
}

// disconnectProviderUltimatum builds an MCS DPUm with reason
// rn-user-requested.
func disconnectProviderUltimatum() []byte {
	return []byte{mcsDisconnectProviderUlt<<2 | 1, 0x80}
}
