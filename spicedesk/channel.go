// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package spicedesk

import (
	"bufio"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// This file implements SPICE channel connections: the link handshake
// (capabilities and RSA-encrypted ticket) and message framing with the
// mini header, plus the acknowledgment window every channel needs.

// Channel types.
const (
	chanMain    = 1
	chanDisplay = 2
	chanInputs  = 3
	chanCursor  = 4
)

// Common capabilities.
const (
	capAuthSelection = 0
	capAuthSpice     = 1
	capMiniHeader    = 3
)

// Messages every channel has.
const (
	msgSetAck        = 3
	msgPing          = 4
	msgDisconnecting = 6
	msgNotify        = 7

	msgcAckSync = 1
	msgcAck     = 2
	msgcPong    = 3
)

var linkErrors = map[uint32]string{
	1: "error", 2: "invalid magic", 3: "invalid data", 4: "version mismatch",
	5: "need secured", 6: "need unsecured", 7: "permission denied",
	8: "bad connection id", 9: "channel not available",
}

// channel is one SPICE channel connection.
type channel struct {
	typ  uint8
	conn net.Conn
	r    *bufio.Reader

	wmu sync.Mutex

	ackWindow uint32 // send an ack every ackWindow messages (0 = never)
	unacked   uint32
}

func capBits(bits ...int) []uint32 {
	var w []uint32
	for _, b := range bits {
		for len(w) <= b/32 {
			w = append(w, 0)
		}
		w[b/32] |= 1 << (b % 32)
	}
	return w
}

func hasCap(caps []uint32, bit int) bool {
	return bit/32 < len(caps) && caps[bit/32]&(1<<(bit%32)) != 0
}

// dialChannel connects and links a channel. connID is 0 for the main
// channel and the session ID for the others.
func dialChannel(addr, password string, connID uint32, typ, id uint8, channelCaps []uint32) (*channel, error) {
	conn, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		return nil, err
	}
	c := &channel{typ: typ, conn: conn, r: bufio.NewReaderSize(conn, 256<<10)}
	if err := c.link(password, connID, id, channelCaps); err != nil {
		conn.Close()
		return nil, fmt.Errorf("spice: linking channel %d: %w", typ, err)
	}
	return c, nil
}

func (c *channel) link(password string, connID uint32, id uint8, channelCaps []uint32) error {
	c.conn.SetDeadline(time.Now().Add(15 * time.Second))
	defer c.conn.SetDeadline(time.Time{})
	common := capBits(capAuthSelection, capAuthSpice, capMiniHeader)

	// SpiceLinkHeader + SpiceLinkMess + caps.
	body := binary.LittleEndian.AppendUint32(nil, connID)
	body = append(body, c.typ, id)
	body = binary.LittleEndian.AppendUint32(body, uint32(len(common)))
	body = binary.LittleEndian.AppendUint32(body, uint32(len(channelCaps)))
	body = binary.LittleEndian.AppendUint32(body, 18) // caps offset: sizeof(SpiceLinkMess)
	for _, w := range append(common, channelCaps...) {
		body = binary.LittleEndian.AppendUint32(body, w)
	}
	msg := append([]byte("REDQ"), le32(2)...)
	msg = append(msg, le32(2)...)
	msg = append(msg, le32(uint32(len(body)))...)
	msg = append(msg, body...)
	if _, err := c.conn.Write(msg); err != nil {
		return err
	}

	// Reply.
	var hdr [16]byte
	if _, err := io.ReadFull(c.r, hdr[:]); err != nil {
		return err
	}
	if string(hdr[:4]) != "REDQ" {
		return errors.New("not a SPICE server")
	}
	if major := binary.LittleEndian.Uint32(hdr[4:]); major != 2 {
		return fmt.Errorf("unsupported protocol version %d", major)
	}
	reply := make([]byte, binary.LittleEndian.Uint32(hdr[12:]))
	if len(reply) < 4+162+12 || len(reply) > 1<<16 {
		return errors.New("bad link reply size")
	}
	if _, err := io.ReadFull(c.r, reply); err != nil {
		return err
	}
	if code := binary.LittleEndian.Uint32(reply); code != 0 {
		return fmt.Errorf("server refused link: %s", linkErrors[code])
	}
	pubDER := reply[4 : 4+162]
	nCommon := binary.LittleEndian.Uint32(reply[166:])
	off := binary.LittleEndian.Uint32(reply[174:])
	var serverCommon []uint32
	for i := range nCommon {
		p := int(off) + int(i)*4
		if p+4 <= len(reply) {
			serverCommon = append(serverCommon, binary.LittleEndian.Uint32(reply[p:]))
		}
	}
	if !hasCap(serverCommon, capMiniHeader) {
		return errors.New("server lacks the mini header capability")
	}
	if hasCap(serverCommon, capAuthSelection) {
		if _, err := c.conn.Write(le32(capAuthSpice)); err != nil {
			return err
		}
	}

	// The ticket: the NUL-terminated password, RSA-OAEP encrypted with
	// the server's key (sent even when the server ignores it).
	pub, err := x509.ParsePKIXPublicKey(pubDER)
	if err != nil {
		return fmt.Errorf("parsing server key: %w", err)
	}
	rsaPub, ok := pub.(*rsa.PublicKey)
	if !ok {
		return errors.New("server key is not RSA")
	}
	ticket, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, rsaPub, append([]byte(password), 0), nil)
	if err != nil {
		return err
	}
	if _, err := c.conn.Write(ticket); err != nil {
		return err
	}
	var res [4]byte
	if _, err := io.ReadFull(c.r, res[:]); err != nil {
		return err
	}
	if code := binary.LittleEndian.Uint32(res[:]); code != 0 {
		return fmt.Errorf("authentication failed: %s", linkErrors[code])
	}
	return nil
}

func le32(v uint32) []byte { return binary.LittleEndian.AppendUint32(nil, v) }

// send sends a message.
func (c *channel) send(typ uint16, body []byte) error {
	b := make([]byte, 6, 6+len(body))
	binary.LittleEndian.PutUint16(b, typ)
	binary.LittleEndian.PutUint32(b[2:], uint32(len(body)))
	b = append(b, body...)
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err := c.conn.Write(b)
	return err
}

// read reads the next message, handling the messages common to all
// channels (acks, pings) itself. The returned body is only valid until
// the next read.
func (c *channel) read(buf []byte) (typ uint16, body []byte, err error) {
	for {
		var hdr [6]byte
		if _, err := io.ReadFull(c.r, hdr[:]); err != nil {
			return 0, nil, err
		}
		typ = binary.LittleEndian.Uint16(hdr[:])
		size := int(binary.LittleEndian.Uint32(hdr[2:]))
		if size > 256<<20 {
			return 0, nil, fmt.Errorf("spice: message of %d bytes", size)
		}
		if cap(buf) < size {
			buf = make([]byte, size)
		}
		body = buf[:size]
		if _, err := io.ReadFull(c.r, body); err != nil {
			return 0, nil, err
		}
		if c.ackWindow > 0 {
			c.unacked++
			if c.unacked >= c.ackWindow {
				c.unacked = 0
				if err := c.send(msgcAck, nil); err != nil {
					return 0, nil, err
				}
			}
		}
		switch typ {
		case msgSetAck:
			if len(body) >= 8 {
				gen := binary.LittleEndian.Uint32(body)
				c.ackWindow = binary.LittleEndian.Uint32(body[4:])
				c.unacked = 0
				if err := c.send(msgcAckSync, le32(gen)); err != nil {
					return 0, nil, err
				}
			}
			continue
		case msgPing:
			if len(body) >= 12 {
				if err := c.send(msgcPong, body[:12]); err != nil {
					return 0, nil, err
				}
			}
			continue
		case msgDisconnecting:
			return 0, nil, errors.New("spice: server disconnecting")
		case msgNotify:
			continue
		}
		return typ, body, nil
	}
}

func (c *channel) close() { c.conn.Close() }
