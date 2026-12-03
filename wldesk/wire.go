// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package wldesk

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
)

// This file implements the Wayland wire protocol: each message is an
// object ID, a 16-bit size and opcode, and 32-bit aligned arguments;
// file descriptors travel alongside as SCM_RIGHTS ancillary data.

// handler handles an event for an object.
type handler func(op uint16, a *args)

// wlConn is a Wayland client connection.
type wlConn struct {
	uc *net.UnixConn

	wmu sync.Mutex // serializes writes

	mu       sync.Mutex
	nextID   uint32
	handlers map[uint32]handler
	err      error         // first fatal error
	done     chan struct{} // closed when the read loop exits
}

const wlDisplayID = 1

func dialWayland() (*wlConn, error) {
	name := os.Getenv("WAYLAND_DISPLAY")
	if name == "" {
		name = "wayland-0"
	}
	path := name
	if !filepath.IsAbs(path) {
		dir := os.Getenv("XDG_RUNTIME_DIR")
		if dir == "" {
			return nil, errors.New("XDG_RUNTIME_DIR is not set")
		}
		path = filepath.Join(dir, name)
	}
	uc, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	c := &wlConn{uc: uc, nextID: 2, handlers: map[uint32]handler{}, done: make(chan struct{})}
	c.handlers[wlDisplayID] = func(op uint16, a *args) {
		switch op {
		case 0: // error
			obj, code, msg := a.uint(), a.uint(), a.string()
			c.fail(fmt.Errorf("wayland error on object %d: code %d: %s", obj, code, msg))
		case 1: // delete_id
			id := a.uint()
			c.mu.Lock()
			delete(c.handlers, id)
			c.mu.Unlock()
		}
	}
	go c.readLoop()
	return c, nil
}

func (c *wlConn) fail(err error) {
	c.mu.Lock()
	if c.err == nil {
		c.err = err
	}
	c.mu.Unlock()
	c.uc.Close()
}

// Err returns the connection's fatal error, if any.
func (c *wlConn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *wlConn) close() {
	c.fail(errors.New("closed"))
	<-c.done
}

// newID allocates an object ID with handler h (which may be nil).
func (c *wlConn) newID(h handler) uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := c.nextID
	c.nextID++
	if h != nil {
		c.handlers[id] = h
	}
	return id
}

// msg builds a request.
type msg struct {
	b   []byte
	fds []int
}

func (m *msg) uint(v uint32) *msg { m.b = binary.LittleEndian.AppendUint32(m.b, v); return m }
func (m *msg) int(v int32) *msg   { return m.uint(uint32(v)) }

// fixed appends a 24.8 fixed-point number.
func (m *msg) fixed(v float64) *msg { return m.int(int32(v * 256)) }

func (m *msg) string(s string) *msg {
	m.uint(uint32(len(s) + 1))
	m.b = append(m.b, s...)
	m.b = append(m.b, 0)
	for len(m.b)%4 != 0 {
		m.b = append(m.b, 0)
	}
	return m
}

func (m *msg) fd(fd int) *msg { m.fds = append(m.fds, fd); return m }

// send sends request op to object id.
func (c *wlConn) send(id uint32, op uint16, m *msg) error {
	if m == nil {
		m = &msg{}
	}
	hdr := make([]byte, 8, 8+len(m.b))
	binary.LittleEndian.PutUint32(hdr, id)
	binary.LittleEndian.PutUint32(hdr[4:], uint32(8+len(m.b))<<16|uint32(op))
	b := append(hdr, m.b...)
	var oob []byte
	if len(m.fds) > 0 {
		oob = unix.UnixRights(m.fds...)
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if _, _, err := c.uc.WriteMsgUnix(b, oob, nil); err != nil {
		return err
	}
	return nil
}

// args decodes event arguments.
type args struct {
	b   []byte
	fds *[]int // the connection's received file descriptor queue
	err bool
}

// fd takes the next received file descriptor, which the caller must
// close. It returns -1 if there is none.
func (a *args) fd() int {
	if a.fds == nil || len(*a.fds) == 0 {
		a.err = true
		return -1
	}
	fd := (*a.fds)[0]
	*a.fds = (*a.fds)[1:]
	return fd
}

func (a *args) uint() uint32 {
	if len(a.b) < 4 {
		a.err = true
		return 0
	}
	v := binary.LittleEndian.Uint32(a.b)
	a.b = a.b[4:]
	return v
}

func (a *args) int() int32 { return int32(a.uint()) }

func (a *args) string() string {
	n := int(a.uint())
	padded := (n + 3) &^ 3
	if n == 0 || len(a.b) < padded {
		a.err = n != 0
		return ""
	}
	s := string(a.b[:n-1])
	a.b = a.b[padded:]
	return s
}

func (c *wlConn) readLoop() {
	defer close(c.done)
	var buf []byte
	var fdq []int // received file descriptors not yet consumed
	defer func() {
		for _, fd := range fdq {
			unix.Close(fd)
		}
	}()
	rb := make([]byte, 64<<10)
	oob := make([]byte, unix.CmsgSpace(4*28))
	for {
		n, oobn, _, _, err := c.uc.ReadMsgUnix(rb, oob)
		if err != nil {
			c.fail(fmt.Errorf("wayland read: %w", err))
			return
		}
		// Queue received file descriptors for the events that carry
		// them, in order.
		if oobn > 0 {
			if cms, err := unix.ParseSocketControlMessage(oob[:oobn]); err == nil {
				for _, cm := range cms {
					if fds, err := unix.ParseUnixRights(&cm); err == nil {
						fdq = append(fdq, fds...)
					}
				}
			}
		}
		buf = append(buf, rb[:n]...)
		for len(buf) >= 8 {
			id := binary.LittleEndian.Uint32(buf)
			so := binary.LittleEndian.Uint32(buf[4:])
			size, op := int(so>>16), uint16(so)
			if size < 8 {
				c.fail(fmt.Errorf("wayland: bad message size %d", size))
				return
			}
			if len(buf) < size {
				break
			}
			c.mu.Lock()
			h := c.handlers[id]
			c.mu.Unlock()
			if h != nil {
				h(op, &args{b: buf[8:size], fds: &fdq})
			}
			buf = buf[size:]
		}
		buf = append(buf[:0:0], buf...)
	}
}

// roundtrip waits until the compositor has processed all previous
// requests (and sent their events).
func (c *wlConn) roundtrip() error {
	done := make(chan struct{})
	var once sync.Once
	id := c.newID(func(op uint16, a *args) { once.Do(func() { close(done) }) })
	if err := c.send(wlDisplayID, 0, (&msg{}).uint(id)); err != nil {
		return err
	}
	select {
	case <-done:
		return nil
	case <-c.done:
		if err := c.Err(); err != nil {
			return err
		}
		return errors.New("wayland connection closed")
	}
}

// global is an object advertised by the registry.
type global struct {
	name    uint32
	iface   string
	version uint32
}

// bind binds global g at version min(g.version, max), with handler h.
func (c *wlConn) bind(registry uint32, g global, max uint32, h handler) (id, version uint32, err error) {
	version = min(g.version, max)
	id = c.newID(h)
	err = c.send(registry, 0, (&msg{}).uint(g.name).string(g.iface).uint(version).uint(id))
	return id, version, err
}
