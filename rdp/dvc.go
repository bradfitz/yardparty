// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package rdp

import (
	"fmt"
	"sync"
)

// This file implements dynamic virtual channels ([MS-RDPEDYC]), which
// are multiplexed over the "drdynvc" static virtual channel. Display
// Control and the graphics pipeline run over them.

// DVC PDU commands (the high nibble of the header byte).
const (
	dvcCmdCreate    = 0x01
	dvcCmdDataFirst = 0x02
	dvcCmdData      = 0x03
	dvcCmdClose     = 0x04
	dvcCmdCaps      = 0x05
)

// dvcMaxPDU is the largest DVC PDU sent in one static channel chunk.
const dvcMaxPDU = vcChunkSize

// dvcHandler handles one dynamic channel's traffic.
type dvcHandler interface {
	// opened is called when the client accepts the channel.
	opened(ch *dvChannel) error
	// data is called with each complete message from the client.
	data(ch *dvChannel, msg []byte) error
}

// dvChannel is one dynamic virtual channel.
type dvChannel struct {
	m       *dvcManager
	id      uint32
	name    string
	handler dvcHandler

	// Reassembly of a fragmented message from the client.
	buf   []byte
	total int
}

// send sends msg to the client on the channel, fragmenting it as needed.
func (ch *dvChannel) send(msg []byte) error {
	return ch.m.sendData(ch.id, msg)
}

// dvcManager runs the drdynvc static channel for a connection.
type dvcManager struct {
	c  *conn
	vc *vchannel

	mu      sync.Mutex
	version uint16
	ready   bool
	nextID  uint32
	chans   map[uint32]*dvChannel
	pending []*dvChannel // to create once capabilities are exchanged
}

func newDVCManager(c *conn, vc *vchannel) *dvcManager {
	m := &dvcManager{c: c, vc: vc, nextID: 1, chans: make(map[uint32]*dvChannel)}
	vc.handler = m.handle
	return m
}

// start sends the capabilities request.
func (m *dvcManager) start() error {
	w := &writer{}
	w.u8(dvcCmdCaps << 4)
	w.u8(0)  // pad
	w.u16(2) // version 2: priority charges, no compression
	for _, charge := range []uint16{936, 3276, 9362, 18724} {
		w.u16(charge)
	}
	return m.c.writeVChannel(m.vc, w.b)
}

// open asks the client to create a dynamic channel named name. Channels
// requested before the capabilities exchange completes are created
// afterwards.
func (m *dvcManager) open(name string, h dvcHandler) {
	m.mu.Lock()
	ch := &dvChannel{m: m, id: m.nextID, name: name, handler: h}
	m.nextID++
	m.chans[ch.id] = ch
	ready := m.ready
	if !ready {
		m.pending = append(m.pending, ch)
	}
	m.mu.Unlock()
	if ready {
		m.sendCreate(ch)
	}
}

func (m *dvcManager) sendCreate(ch *dvChannel) error {
	w := &writer{}
	w.u8(dvcCmdCreate<<4 | idSizeCode(ch.id))
	putID(w, ch.id)
	w.bytes([]byte(ch.name))
	w.u8(0)
	m.c.vlogf("drdynvc: creating channel %d %q", ch.id, ch.name)
	return m.c.writeVChannel(m.vc, w.b)
}

func idSizeCode(id uint32) uint8 {
	switch {
	case id <= 0xFF:
		return 0
	case id <= 0xFFFF:
		return 1
	default:
		return 2
	}
}

func putID(w *writer, id uint32) {
	switch idSizeCode(id) {
	case 0:
		w.u8(uint8(id))
	case 1:
		w.u16(uint16(id))
	default:
		w.u32(id)
	}
}

func readVar(r *reader, code uint8) uint32 {
	switch code {
	case 0:
		return uint32(r.u8())
	case 1:
		return uint32(r.u16())
	default:
		return r.u32()
	}
}

func (m *dvcManager) sendData(id uint32, msg []byte) error {
	hdr := 1 + map[uint8]int{0: 1, 1: 2, 2: 4}[idSizeCode(id)]
	if hdr+len(msg) <= dvcMaxPDU {
		w := &writer{}
		w.u8(dvcCmdData<<4 | idSizeCode(id))
		putID(w, id)
		w.bytes(msg)
		return m.c.writeVChannel(m.vc, w.b)
	}
	// DATA_FIRST carries the total length (here as 4 bytes, Len=2),
	// followed by DATA PDUs with the rest.
	off := 0
	for off < len(msg) {
		w := &writer{}
		if off == 0 {
			w.u8(dvcCmdDataFirst<<4 | 2<<2 | idSizeCode(id))
			putID(w, id)
			w.u32(uint32(len(msg)))
		} else {
			w.u8(dvcCmdData<<4 | idSizeCode(id))
			putID(w, id)
		}
		n := min(dvcMaxPDU-w.len(), len(msg)-off)
		w.bytes(msg[off : off+n])
		off += n
		if err := m.c.writeVChannel(m.vc, w.b); err != nil {
			return err
		}
	}
	return nil
}

// handle processes one drdynvc message from the client.
func (m *dvcManager) handle(msg []byte) error {
	r := &reader{b: msg}
	hdr := r.u8()
	cmd, sp, cbID := hdr>>4, (hdr>>2)&3, hdr&3
	switch cmd {
	case dvcCmdCaps:
		r.u8() // pad
		v := r.u16()
		if r.err != nil {
			return fmt.Errorf("drdynvc: short caps response")
		}
		m.mu.Lock()
		m.version, m.ready = v, true
		pending := m.pending
		m.pending = nil
		m.mu.Unlock()
		m.c.vlogf("drdynvc: client version %d", v)
		for _, ch := range pending {
			if err := m.sendCreate(ch); err != nil {
				return err
			}
		}
	case dvcCmdCreate:
		id := readVar(r, cbID)
		status := int32(r.u32())
		ch := m.channel(id)
		if r.err != nil || ch == nil {
			return nil
		}
		if status < 0 {
			m.c.vlogf("drdynvc: client refused channel %q: %#x", ch.name, uint32(status))
			m.drop(id)
			return nil
		}
		m.c.vlogf("drdynvc: channel %d %q open", id, ch.name)
		return ch.handler.opened(ch)
	case dvcCmdDataFirst:
		id := readVar(r, cbID)
		total := int(readVar(r, sp))
		ch := m.channel(id)
		if r.err != nil || ch == nil {
			return nil
		}
		if total > maxVChannelMessage {
			return fmt.Errorf("drdynvc: %d byte message too large", total)
		}
		ch.buf, ch.total = append(make([]byte, 0, total), r.b...), total
		return m.maybeDeliver(ch)
	case dvcCmdData:
		id := readVar(r, cbID)
		ch := m.channel(id)
		if r.err != nil || ch == nil {
			return nil
		}
		if ch.buf == nil {
			return ch.handler.data(ch, r.b)
		}
		ch.buf = append(ch.buf, r.b...)
		return m.maybeDeliver(ch)
	case dvcCmdClose:
		m.drop(readVar(r, cbID))
	default:
		m.c.vlogf("drdynvc: ignoring command %d", cmd)
	}
	return nil
}

func (m *dvcManager) maybeDeliver(ch *dvChannel) error {
	if len(ch.buf) > ch.total {
		ch.buf = nil
		return fmt.Errorf("drdynvc: message on %q overflows its length", ch.name)
	}
	if len(ch.buf) < ch.total {
		return nil
	}
	msg := ch.buf
	ch.buf = nil
	return ch.handler.data(ch, msg)
}

func (m *dvcManager) channel(id uint32) *dvChannel {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.chans[id]
}

func (m *dvcManager) drop(id uint32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.chans, id)
}
