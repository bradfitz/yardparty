// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package rdp

import (
	"encoding/binary"
	"fmt"
)

// Static virtual channel support ([MS-RDPBCGR] 2.2.6, 3.1.5.2).

// Channel PDU header flags.
const (
	channelFlagFirst        = 0x00000001
	channelFlagLast         = 0x00000002
	channelFlagShowProtocol = 0x00000010
	channelPacketCompressed = 0x00200000

	channelOptionShowProtocol = 0x00200000
)

// vcChunkSize is the virtual channel chunk size advertised in our
// Virtual Channel capability set, and used for sending.
const vcChunkSize = 1600

// maxVChannelMessage bounds reassembled virtual channel messages.
const maxVChannelMessage = 32 << 20

// vchannel is one static virtual channel.
type vchannel struct {
	name    string
	id      uint16
	options uint32

	// Reassembly of the message currently arriving from the client.
	buf   []byte
	total int

	// handler, if non-nil, receives each complete message from the
	// client.
	handler func(msg []byte) error
}

// receive handles one chunk (with its CHANNEL_PDU_HEADER) from the
// client, calling the channel's handler when a message is complete.
func (vc *vchannel) receive(chunk []byte) error {
	r := &reader{b: chunk}
	total := int(r.u32())
	flags := r.u32()
	if r.err != nil {
		return r.err
	}
	if flags&channelPacketCompressed != 0 {
		return fmt.Errorf("rdp: compressed data on virtual channel %q", vc.name)
	}
	if flags&channelFlagFirst != 0 {
		if total > maxVChannelMessage {
			return fmt.Errorf("rdp: %d byte message on virtual channel %q is too large", total, vc.name)
		}
		vc.buf = make([]byte, 0, total)
		vc.total = total
	} else if vc.buf == nil {
		return nil // continuation without a start; ignore
	}
	vc.buf = append(vc.buf, r.b...)
	if len(vc.buf) > vc.total {
		vc.buf = nil
		return fmt.Errorf("rdp: virtual channel %q message overflows its declared length", vc.name)
	}
	if flags&channelFlagLast == 0 {
		return nil
	}
	msg := vc.buf
	vc.buf = nil
	if vc.handler == nil {
		return nil
	}
	return vc.handler(msg)
}

// chunks splits msg into virtual channel chunks, each with its
// CHANNEL_PDU_HEADER, ready to be wrapped in an MCS SendDataIndication.
func (vc *vchannel) chunks(msg []byte) [][]byte {
	var out [][]byte
	for off := 0; off == 0 || off < len(msg); off += vcChunkSize {
		end := min(off+vcChunkSize, len(msg))
		var flags uint32
		if off == 0 {
			flags |= channelFlagFirst
		}
		if end == len(msg) {
			flags |= channelFlagLast
		}
		if vc.options&channelOptionShowProtocol != 0 {
			flags |= channelFlagShowProtocol
		}
		b := make([]byte, 8, 8+end-off)
		binary.LittleEndian.PutUint32(b, uint32(len(msg)))
		binary.LittleEndian.PutUint32(b[4:], flags)
		out = append(out, append(b, msg[off:end]...))
		if end == len(msg) {
			break
		}
	}
	return out
}
