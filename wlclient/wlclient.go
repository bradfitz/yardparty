// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

// Package wlclient is a minimal Wayland client: the wire protocol
// (messages, object IDs, file descriptor passing) and the registry,
// without libwayland. Interfaces are spoken by hand by its users.
package wlclient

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

// Handler handles an event for an object.
type Handler func(op uint16, a *Args)

// Conn is a Wayland client connection.
type Conn struct {
	uc *net.UnixConn

	wmu sync.Mutex // serializes writes

	mu       sync.Mutex
	nextID   uint32
	handlers map[uint32]Handler
	err      error         // first fatal error
	done     chan struct{} // closed when the read loop exits
}

const DisplayID = 1

func Dial() (*Conn, error) {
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
	c := &Conn{uc: uc, nextID: 2, handlers: map[uint32]Handler{}, done: make(chan struct{})}
	c.handlers[DisplayID] = func(op uint16, a *Args) {
		switch op {
		case 0: // error
			obj, code, msg := a.Uint(), a.Uint(), a.String()
			c.Fail(fmt.Errorf("wayland error on object %d: code %d: %s", obj, code, msg))
		case 1: // delete_id
			id := a.Uint()
			c.mu.Lock()
			delete(c.handlers, id)
			c.mu.Unlock()
		}
	}
	go c.readLoop()
	return c, nil
}

func (c *Conn) Fail(err error) {
	c.mu.Lock()
	if c.err == nil {
		c.err = err
	}
	c.mu.Unlock()
	c.uc.Close()
}

// Err returns the connection's fatal error, if any.
func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *Conn) Close() {
	c.Fail(errors.New("closed"))
	<-c.done
}

// NewID allocates an object ID with handler h (which may be nil).
func (c *Conn) NewID(h Handler) uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := c.nextID
	c.nextID++
	if h != nil {
		c.handlers[id] = h
	}
	return id
}

// Msg builds a request.
type Msg struct {
	b   []byte
	fds []int
}

// Uint appends a 32-bit unsigned argument (also used for object IDs).
func (m *Msg) Uint(v uint32) *Msg { m.b = binary.LittleEndian.AppendUint32(m.b, v); return m }

// Int appends a 32-bit signed argument.
func (m *Msg) Int(v int32) *Msg { return m.Uint(uint32(v)) }

// Fixed appends a 24.8 fixed-point number.
func (m *Msg) Fixed(v float64) *Msg { return m.Int(int32(v * 256)) }

// String appends a string argument.
func (m *Msg) String(s string) *Msg {
	m.Uint(uint32(len(s) + 1))
	m.b = append(m.b, s...)
	m.b = append(m.b, 0)
	for len(m.b)%4 != 0 {
		m.b = append(m.b, 0)
	}
	return m
}

// FD attaches a file descriptor argument.
func (m *Msg) FD(fd int) *Msg { m.fds = append(m.fds, fd); return m }

// Send sends request op to object id.
func (c *Conn) Send(id uint32, op uint16, m *Msg) error {
	if m == nil {
		m = &Msg{}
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

// Args decodes event arguments.
type Args struct {
	b   []byte
	fds *[]int // the connection's received file descriptor queue
	err bool
}

// FD takes the next received file descriptor, which the caller must
// close. It returns -1 if there is none.
func (a *Args) FD() int {
	if a.fds == nil || len(*a.fds) == 0 {
		a.err = true
		return -1
	}
	fd := (*a.fds)[0]
	*a.fds = (*a.fds)[1:]
	return fd
}

// Uint decodes a 32-bit unsigned argument.
func (a *Args) Uint() uint32 {
	if len(a.b) < 4 {
		a.err = true
		return 0
	}
	v := binary.LittleEndian.Uint32(a.b)
	a.b = a.b[4:]
	return v
}

// Int decodes a 32-bit signed argument.
func (a *Args) Int() int32 { return int32(a.Uint()) }

// String decodes a string argument.
func (a *Args) String() string {
	n := int(a.Uint())
	padded := (n + 3) &^ 3
	if n == 0 || len(a.b) < padded {
		a.err = n != 0
		return ""
	}
	s := string(a.b[:n-1])
	a.b = a.b[padded:]
	return s
}

func (c *Conn) readLoop() {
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
			c.Fail(fmt.Errorf("wayland read: %w", err))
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
				c.Fail(fmt.Errorf("wayland: bad message size %d", size))
				return
			}
			if len(buf) < size {
				break
			}
			c.mu.Lock()
			h := c.handlers[id]
			c.mu.Unlock()
			if h != nil {
				h(op, &Args{b: buf[8:size], fds: &fdq})
			}
			buf = buf[size:]
		}
		buf = append(buf[:0:0], buf...)
	}
}

// Roundtrip waits until the compositor has processed all previous
// requests (and sent their events).
func (c *Conn) Roundtrip() error {
	done := make(chan struct{})
	var once sync.Once
	id := c.NewID(func(op uint16, a *Args) { once.Do(func() { close(done) }) })
	if err := c.Send(DisplayID, 0, (&Msg{}).Uint(id)); err != nil {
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

// Global is an object advertised by the registry.
type Global struct {
	Name    uint32
	Iface   string
	Version uint32
}

// Bind binds global g at version min(g.version, max), with handler h.
func (c *Conn) Bind(registry uint32, g Global, max uint32, h Handler) (id, version uint32, err error) {
	version = min(g.Version, max)
	id = c.NewID(h)
	err = c.Send(registry, 0, (&Msg{}).Uint(g.Name).String(g.Iface).Uint(version).Uint(id))
	return id, version, err
}

// SetHandler sets the handler for object id, such as one the server
// created (a new_id event argument) or one allocated with NewID(nil).
func (c *Conn) SetHandler(id uint32, h Handler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.handlers[id] = h
}

// Done returns a channel that is closed when the connection's read
// loop exits.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Globals binds the registry and returns its ID and the globals it
// advertises.
func (c *Conn) Globals() (registry uint32, globals []Global, err error) {
	var mu sync.Mutex
	registry = c.NewID(func(op uint16, a *Args) {
		if op == 0 { // global
			g := Global{Name: a.Uint(), Iface: a.String(), Version: a.Uint()}
			mu.Lock()
			globals = append(globals, g)
			mu.Unlock()
		}
	})
	if err := c.Send(DisplayID, 1, (&Msg{}).Uint(registry)); err != nil {
		return 0, nil, err
	}
	if err := c.Roundtrip(); err != nil {
		return 0, nil, err
	}
	mu.Lock()
	defer mu.Unlock()
	return registry, append([]Global(nil), globals...), nil
}
