// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

// Package spicedesk implements rdp.Desktop as a SPICE client, so the
// desktop can be a virtual machine's console, such as a QEMU VM started
// with -spice. Because QEMU emulates the display hardware, this shows
// everything from the firmware (BIOS/UEFI) screens on, with no software
// in the guest.
//
// For best results start QEMU with a USB tablet (for absolute mouse
// positioning) and without lossy image compression:
//
//	qemu-system-x86_64 ... -device qemu-xhci -device usb-tablet \
//	    -spice port=5930,addr=127.0.0.1,disable-ticketing=on
//
// The client asks for uncompressed images; if the server sends QUIC or
// LZ compressed ones anyway, add image-compression=off to -spice.
package spicedesk

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/bradfitz/yardparty/fanout"
	"github.com/bradfitz/yardparty/rdp"
)

// Options configures New.
type Options struct {
	// Addr is the SPICE server's host:port, such as "127.0.0.1:5930".
	Addr string

	// Password is the SPICE ticket, if the server requires one.
	Password string
}

// Main and inputs channel messages.
const (
	msgMainInit      = 103
	msgMainMouseMode = 105

	msgcMainAttachChannels   = 104
	msgcMainMouseModeRequest = 105

	msgInputsInit           = 101
	msgInputsMotionAck      = 111
	msgcInputsKeyDown       = 101
	msgcInputsKeyUp         = 102
	msgcInputsKeyModifiers  = 103
	msgcInputsMouseMotion   = 111
	msgcInputsMousePosition = 112
	msgcInputsMousePress    = 113
	msgcInputsMouseRelease  = 114

	mouseModeServer = 1
	mouseModeClient = 2

	motionAckBunch = 4
)

// session is a connection to a SPICE server, shared by all Desktops
// for the same address.
type session struct {
	opts   Options
	screen *fanout.Screen

	main, display, inputs, cursor *channel

	mu        sync.Mutex
	err       error
	mouseMode uint16
	buttons   uint16 // pressed SPICE mouse buttons (mask)
	lastX     int
	lastY     int
	pending   int  // unacknowledged mouse motion messages
	queuedPos bool // a position update waits for an ack
	pointer   rdp.PointerState
	cursors   map[uint64]*rdp.PointerShape
	refs      int // guarded by sessMu
}

var (
	sessMu   sync.Mutex
	sessions = map[string]*session{}
)

// Desktop is a SPICE display.
type Desktop struct {
	s     *session
	view  *fanout.View
	mu    sync.Mutex
	blank rdp.Frame
}

// New connects to the SPICE server (sharing an existing healthy
// connection to the same address) and returns a Desktop.
func New(opts Options) (*Desktop, error) {
	sessMu.Lock()
	defer sessMu.Unlock()
	s := sessions[opts.Addr]
	if s != nil && s.failed() != nil {
		if s.refs == 0 {
			s.close()
		}
		s = nil
	}
	if s == nil {
		var err error
		if s, err = newSession(opts); err != nil {
			return nil, err
		}
		sessions[opts.Addr] = s
	}
	s.refs++
	return &Desktop{s: s, view: s.screen.NewView()}, nil
}

func newSession(opts Options) (_ *session, err error) {
	s := &session{opts: opts, screen: fanout.NewScreen(), cursors: map[uint64]*rdp.PointerShape{}}
	defer func() {
		if err != nil {
			s.close()
		}
	}()
	s.main, err = dialChannel(opts.Addr, opts.Password, 0, chanMain, 0, nil)
	if err != nil {
		return nil, err
	}
	// Wait for the main channel's init, which carries the session ID.
	var sessionID uint32
	buf := make([]byte, 4096)
	s.main.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		typ, body, err := s.main.read(buf)
		if err != nil {
			return nil, fmt.Errorf("spice: reading main channel: %w", err)
		}
		if typ == msgMainInit && len(body) >= 16 {
			sessionID = binary.LittleEndian.Uint32(body)
			s.setMouseModes(uint16(binary.LittleEndian.Uint32(body[8:])), uint16(binary.LittleEndian.Uint32(body[12:])))
			break
		}
	}
	s.main.conn.SetReadDeadline(time.Time{})
	if err := s.main.send(msgcMainAttachChannels, nil); err != nil {
		return nil, err
	}

	displayCaps := capBits(capDisplaySizedStream, capDisplayMonitorsConfig, capDisplayPrefCompression, capDisplayMultiCodec, capDisplayCodecMJPEG)
	if s.display, err = dialChannel(opts.Addr, opts.Password, sessionID, chanDisplay, 0, displayCaps); err != nil {
		return nil, err
	}
	init := []byte{1}                                     // pixmap cache ID
	init = binary.LittleEndian.AppendUint64(init, 32<<20) // pixmap cache size, in pixels
	init = append(init, 1)                                // GLZ dictionary ID
	init = binary.LittleEndian.AppendUint32(init, 8<<20)  // GLZ window, in pixels
	if err := s.display.send(msgcDisplayInit, init); err != nil {
		return nil, err
	}
	if err := s.display.send(msgcDisplayPreferredCompression, []byte{1}); err != nil { // OFF
		return nil, err
	}
	if s.inputs, err = dialChannel(opts.Addr, opts.Password, sessionID, chanInputs, 0, capBits(0)); err != nil {
		return nil, err
	}
	// The cursor channel only exists with some display devices.
	if s.cursor, err = dialChannel(opts.Addr, opts.Password, sessionID, chanCursor, 0, nil); err != nil {
		log.Printf("spicedesk: no cursor channel: %v", err)
		s.cursor, err = nil, nil
	}

	go s.loop(s.main, s.handleMain)
	dp := &display{s: s, surfaces: map[uint32]*canvas{}, cache: map[uint64]*canvas{},
		palettes: map[uint64][]uint32{}, streams: map[uint32]*stream{}, warned: map[string]bool{}}
	go s.loop(s.display, dp.handle)
	go s.loop(s.inputs, s.handleInputs)
	if s.cursor != nil {
		go s.loop(s.cursor, s.handleCursor)
	}
	return s, nil
}

func (s *session) loop(c *channel, handle func(uint16, []byte) error) {
	buf := make([]byte, 1<<20)
	for {
		typ, body, err := c.read(buf)
		if err == nil {
			if cap(body) > cap(buf) {
				buf = body[:0]
			}
			err = handle(typ, body)
		}
		if err != nil {
			s.fail(fmt.Errorf("spice channel %d: %w", c.typ, err))
			return
		}
	}
}

func (s *session) fail(err error) {
	s.mu.Lock()
	first := s.err == nil
	if first {
		s.err = err
	}
	s.mu.Unlock()
	if first {
		log.Printf("spicedesk: %v", err)
		s.close()
	}
}

func (s *session) failed() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *session) close() {
	for _, c := range []*channel{s.main, s.display, s.inputs, s.cursor} {
		if c != nil {
			c.close()
		}
	}
}

func (s *session) setMouseModes(supported, current uint16) {
	s.mu.Lock()
	s.mouseMode = current
	s.mu.Unlock()
	if supported&mouseModeClient != 0 && current != mouseModeClient {
		s.main.send(msgcMainMouseModeRequest, binary.LittleEndian.AppendUint16(nil, mouseModeClient))
	}
}

func (s *session) handleMain(typ uint16, body []byte) error {
	if typ == msgMainMouseMode && len(body) >= 4 {
		s.setMouseModes(binary.LittleEndian.Uint16(body), binary.LittleEndian.Uint16(body[2:]))
	}
	return nil
}

func (s *session) handleInputs(typ uint16, body []byte) error {
	if typ == msgInputsMotionAck {
		s.mu.Lock()
		s.pending = max(0, s.pending-motionAckBunch)
		resend := s.queuedPos
		s.queuedPos = false
		s.mu.Unlock()
		if resend {
			s.sendMotion()
		}
	}
	return nil
}

// Capture returns the display's latest contents and what changed since
// this Desktop's previous Capture.
func (d *Desktop) Capture() (*rdp.Frame, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f := d.view.Capture()
	if f == nil {
		timeout := make(chan struct{})
		t := time.AfterFunc(3*time.Second, func() { close(timeout) })
		d.s.screen.WaitFirst(timeout)
		t.Stop()
		f = d.view.Capture()
	}
	if f == nil {
		if err := d.s.failed(); err != nil {
			return nil, err
		}
		if d.blank.Pix == nil {
			d.blank = rdp.Frame{Width: 640, Height: 480, Stride: 640 * 4, Pix: make([]byte, 640*480*4)}
		}
		d.blank.DirtyValid, d.blank.Dirty = true, nil
		return &d.blank, nil
	}
	if err := d.s.failed(); err != nil {
		return nil, err
	}
	return f, nil
}

// Close releases the Desktop.
func (d *Desktop) Close() error {
	d.view.Close()
	sessMu.Lock()
	defer sessMu.Unlock()
	d.s.refs--
	if d.s.refs == 0 {
		d.s.close()
		if sessions[d.s.opts.Addr] == d.s {
			delete(sessions, d.s.opts.Addr)
		}
	}
	return nil
}

// Key injects a keyboard event. SPICE takes PC/AT set 1 scancodes, as
// RDP clients send; Unicode input isn't supported.
func (d *Desktop) Key(e rdp.KeyEvent) {
	if e.IsUnicode {
		return
	}
	var code uint32
	switch {
	case e.Extended1: // Pause: E1 1D 45 / E1 9D C5
		code = 0x451DE1
		if !e.Down {
			code = 0xC59DE1
		}
	case e.Extended:
		sc := uint32(e.Scancode)
		if !e.Down {
			sc |= 0x80
		}
		code = sc<<8 | 0xE0
	default:
		code = uint32(e.Scancode)
		if !e.Down {
			code |= 0x80
		}
	}
	typ := uint16(msgcInputsKeyDown)
	if !e.Down {
		typ = msgcInputsKeyUp
	}
	d.s.inputs.send(typ, binary.LittleEndian.AppendUint32(nil, code))
}

// spiceButton maps an RDP button to a SPICE button number.
func spiceButton(b rdp.MouseButton) uint8 {
	switch b {
	case rdp.ButtonLeft:
		return 1
	case rdp.ButtonMiddle:
		return 2
	case rdp.ButtonRight:
		return 3
	case rdp.ButtonX1:
		return 6
	case rdp.ButtonX2:
		return 7
	}
	return 0
}

// Mouse injects a pointer event.
func (d *Desktop) Mouse(e rdp.MouseEvent) {
	s := d.s
	if !e.NoMove {
		s.mu.Lock()
		dx, dy := e.X-s.lastX, e.Y-s.lastY
		s.lastX, s.lastY = e.X, e.Y
		s.mu.Unlock()
		s.motion(dx, dy)
	}
	if b := spiceButton(e.Button); b != 0 {
		s.button(b, e.Down)
	}
	// One SPICE wheel click per RDP notch: UP (4) away from the user.
	for n := e.Wheel; n >= 120; n -= 120 {
		s.button(4, true)
		s.button(4, false)
	}
	for n := e.Wheel; n <= -120; n += 120 {
		s.button(5, true)
		s.button(5, false)
	}
}

func (s *session) button(b uint8, down bool) {
	s.mu.Lock()
	if b < 4 || b > 5 { // the wheel "buttons" don't stay pressed
		if down {
			s.buttons |= 1 << (b - 1)
		} else {
			s.buttons &^= 1 << (b - 1)
		}
	}
	mask := s.buttons
	s.mu.Unlock()
	typ := uint16(msgcInputsMousePress)
	if !down {
		typ = msgcInputsMouseRelease
	}
	s.inputs.send(typ, binary.LittleEndian.AppendUint16([]byte{b}, mask))
}

// motion reports pointer motion: the absolute position in client mouse
// mode, a relative move in server mode. Like spice-gtk, it holds back
// position updates while too many are unacknowledged.
func (s *session) motion(dx, dy int) {
	s.mu.Lock()
	if s.mouseMode == mouseModeClient && s.pending >= 2*motionAckBunch {
		s.queuedPos = true
		s.mu.Unlock()
		return
	}
	mode := s.mouseMode
	s.mu.Unlock()
	if mode == mouseModeClient {
		s.sendMotion()
		return
	}
	s.mu.Lock()
	s.pending++
	mask := s.buttons
	s.mu.Unlock()
	b := binary.LittleEndian.AppendUint32(nil, uint32(int32(dx)))
	b = binary.LittleEndian.AppendUint32(b, uint32(int32(dy)))
	s.inputs.send(msgcInputsMouseMotion, binary.LittleEndian.AppendUint16(b, mask))
}

func (s *session) sendMotion() {
	s.mu.Lock()
	s.pending++
	x, y, mask := s.lastX, s.lastY, s.buttons
	s.mu.Unlock()
	b := binary.LittleEndian.AppendUint32(nil, uint32(max(x, 0)))
	b = binary.LittleEndian.AppendUint32(b, uint32(max(y, 0)))
	b = binary.LittleEndian.AppendUint16(b, mask)
	s.inputs.send(msgcInputsMousePosition, append(b, 0)) // display 0
}

// SyncToggles sets the guest's lock key state; RDP's toggle flags have
// the same bits as SPICE's keyboard modifiers.
func (d *Desktop) SyncToggles(flags uint32) {
	d.s.inputs.send(msgcInputsKeyModifiers, binary.LittleEndian.AppendUint16(nil, uint16(flags&7)))
}

// Pointer implements rdp.PointerSource, from the cursor channel. Without
// one (as with a plain VGA device) the guest draws its own cursor.
func (d *Desktop) Pointer() (rdp.PointerState, error) {
	s := d.s
	if s.cursor == nil {
		return rdp.PointerState{}, errors.New("no cursor channel")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pointer, nil
}
