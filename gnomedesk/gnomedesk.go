// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

// Package gnomedesk implements rdp.Desktop for GNOME (Mutter) sessions,
// using Mutter's RemoteDesktop and ScreenCast D-Bus APIs (the ones
// gnome-remote-desktop uses) for input, clipboard and screen capture,
// with frames delivered over PipeWire. It needs no user consent
// dialog, but must run inside the user's session (with access to its
// D-Bus session bus and PipeWire socket).
package gnomedesk

import (
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/bradfitz/yardparty/evdev"
	"github.com/bradfitz/yardparty/fanout"
	"github.com/bradfitz/yardparty/rdp"
	"github.com/godbus/dbus/v5"
)

const (
	rdBus      = "org.gnome.Mutter.RemoteDesktop"
	rdPath     = "/org/gnome/Mutter/RemoteDesktop"
	rdSession  = "org.gnome.Mutter.RemoteDesktop.Session"
	scBus      = "org.gnome.Mutter.ScreenCast"
	scPath     = "/org/gnome/Mutter/ScreenCast"
	scSession  = "org.gnome.Mutter.ScreenCast.Session"
	scStream   = "org.gnome.Mutter.ScreenCast.Stream"
	cursorMeta = 2 // ScreenCast cursor-mode: cursor as stream metadata
)

// Options configures New.
type Options struct {
	// Monitor is the connector name of the monitor to share, such as
	// "DP-1". If empty, the primary monitor is used.
	Monitor string
}

// session is a Mutter remote desktop session, shared by all Desktops.
type session struct {
	conn   *dbus.Conn
	rd     dbus.BusObject // RemoteDesktop session
	sc     dbus.BusObject // ScreenCast session
	stream dbus.ObjectPath
	screen *fanout.Screen
	cap    *capture // PipeWire stream, once started

	mu       sync.Mutex
	err      error
	closed   chan struct{}
	pointer  rdp.PointerState
	shapeSeq uint64
	surr     uint16 // pending UTF-16 high surrogate
	clip     clipState
	refs     int // guarded by sessMu
}

var (
	sessMu sync.Mutex
	sess   *session
)

// Desktop is a GNOME monitor.
type Desktop struct {
	s     *session
	view  *fanout.View
	mu    sync.Mutex // serializes Capture
	blank rdp.Frame
}

// New starts (or joins) a Mutter remote desktop session and returns a
// Desktop.
func New(opts Options) (*Desktop, error) {
	sessMu.Lock()
	defer sessMu.Unlock()
	if sess != nil && sess.failed() != nil && sess.refs == 0 {
		sess.close()
		sess = nil
	}
	if sess == nil || sess.failed() != nil {
		s, err := newSession(opts)
		if err != nil {
			return nil, err
		}
		sess = s
	}
	sess.refs++
	return &Desktop{s: sess, view: sess.screen.NewView()}, nil
}

func newSession(opts Options) (_ *session, err error) {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return nil, fmt.Errorf("gnomedesk: connecting to the session bus: %w", err)
	}
	s := &session{conn: conn, screen: fanout.NewScreen(), closed: make(chan struct{})}
	defer func() {
		if err != nil {
			s.close()
			err = fmt.Errorf("gnomedesk: %w", err)
		}
	}()
	var rdp dbus.ObjectPath
	if err := conn.Object(rdBus, rdPath).Call("org.gnome.Mutter.RemoteDesktop.CreateSession", 0).Store(&rdp); err != nil {
		return nil, fmt.Errorf("creating remote desktop session (is this a GNOME session?): %w", err)
	}
	s.rd = conn.Object(rdBus, rdp)
	sid, err := s.rd.GetProperty(rdSession + ".SessionId")
	if err != nil {
		return nil, err
	}
	var scp dbus.ObjectPath
	if err := conn.Object(scBus, scPath).Call("org.gnome.Mutter.ScreenCast.CreateSession", 0,
		map[string]dbus.Variant{"remote-desktop-session-id": sid}).Store(&scp); err != nil {
		return nil, fmt.Errorf("creating screencast session: %w", err)
	}
	s.sc = conn.Object(scBus, scp)
	props := map[string]dbus.Variant{"cursor-mode": dbus.MakeVariant(uint32(cursorMeta))}
	if err := s.sc.Call(scSession+".RecordMonitor", 0, opts.Monitor, props).Store(&s.stream); err != nil {
		return nil, fmt.Errorf("recording monitor %q: %w", opts.Monitor, err)
	}

	signals := make(chan *dbus.Signal, 64)
	conn.Signal(signals)
	for _, m := range [][]dbus.MatchOption{
		{dbus.WithMatchObjectPath(s.stream), dbus.WithMatchInterface(scStream)},
		{dbus.WithMatchObjectPath(rdp), dbus.WithMatchInterface(rdSession)},
		{dbus.WithMatchObjectPath(scp), dbus.WithMatchInterface(scSession)},
	} {
		if err := conn.AddMatchSignal(m...); err != nil {
			return nil, err
		}
	}
	if err := s.rd.Call(rdSession+".Start", 0).Err; err != nil {
		return nil, fmt.Errorf("starting session: %w", err)
	}
	// Wait for the PipeWire node.
	var node uint32
	timeout := time.After(10 * time.Second)
wait:
	for {
		select {
		case sig := <-signals:
			if sig.Path == s.stream && sig.Name == scStream+".PipeWireStreamAdded" && len(sig.Body) == 1 {
				node, _ = sig.Body[0].(uint32)
				break wait
			}
			if sig.Name == rdSession+".Closed" || sig.Name == scSession+".Closed" {
				return nil, errors.New("session closed by the compositor")
			}
		case <-timeout:
			return nil, errors.New("timed out waiting for the PipeWire stream")
		}
	}
	if err := s.initClipboard(); err != nil {
		log.Printf("gnomedesk: clipboard disabled: %v", err)
	}
	go s.handleSignals(signals)
	if s.cap, err = startCapture(s, node); err != nil {
		return nil, fmt.Errorf("PipeWire: %w", err)
	}
	return s, nil
}

func (s *session) handleSignals(signals chan *dbus.Signal) {
	for sig := range signals {
		switch sig.Name {
		case rdSession + ".Closed", scSession + ".Closed":
			s.fail(errors.New("session closed by the compositor"))
		case rdSession + ".SelectionOwnerChanged":
			if len(sig.Body) == 1 {
				if opts, ok := sig.Body[0].(map[string]dbus.Variant); ok {
					s.selectionOwnerChanged(opts)
				}
			}
		case rdSession + ".SelectionTransfer":
			if len(sig.Body) == 2 {
				mime, _ := sig.Body[0].(string)
				serial, _ := sig.Body[1].(uint32)
				go s.selectionTransfer(mime, serial)
			}
		}
	}
}

func (s *session) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		s.err = err
		close(s.closed)
	}
}

func (s *session) failed() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *session) close() {
	s.fail(errors.New("closed"))
	if s.cap != nil {
		s.cap.close()
	}
	if s.rd != nil {
		s.rd.Call(rdSession+".Stop", 0)
	}
	s.conn.Close()
}

// Capture returns the monitor's latest contents and what changed since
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
			return nil, fmt.Errorf("gnomedesk: %w", err)
		}
		if d.blank.Pix == nil {
			d.blank = rdp.Frame{Width: 64, Height: 64, Stride: 256, Pix: make([]byte, 64*256)}
		}
		d.blank.DirtyValid, d.blank.Dirty = true, nil
		return &d.blank, nil
	}
	return f, nil
}

// Close releases the Desktop.
func (d *Desktop) Close() error {
	d.view.Close()
	sessMu.Lock()
	defer sessMu.Unlock()
	d.s.refs--
	if d.s.refs == 0 && d.s == sess {
		sess.close()
		sess = nil
	}
	return nil
}

// notify calls a RemoteDesktop session input method without waiting
// for a reply.
func (s *session) notify(method string, args ...any) {
	s.rd.Go(rdSession+"."+method, dbus.FlagNoReplyExpected, nil, args...)
}

// Key injects a keyboard event.
func (d *Desktop) Key(e rdp.KeyEvent) {
	s := d.s
	if e.IsUnicode {
		cp := rune(e.Unicode)
		s.mu.Lock()
		switch {
		case e.Unicode >= 0xD800 && e.Unicode < 0xDC00:
			if e.Down {
				s.surr = e.Unicode
			}
			s.mu.Unlock()
			return
		case e.Unicode >= 0xDC00 && e.Unicode < 0xE000:
			if s.surr == 0 {
				s.mu.Unlock()
				return
			}
			cp = 0x10000 + (rune(s.surr)-0xD800)<<10 + rune(e.Unicode-0xDC00)
			if !e.Down {
				s.surr = 0
			}
		}
		s.mu.Unlock()
		s.notify("NotifyKeyboardKeysym", keysym(cp), e.Down)
		return
	}
	if code := evdev.KeyCode(e.Scancode, e.Extended); code != 0 {
		s.notify("NotifyKeyboardKeycode", uint32(code), e.Down)
	}
}

// keysym returns the X keysym for a Unicode code point.
func keysym(cp rune) uint32 {
	if cp >= 0x20 && cp <= 0x7E || cp >= 0xA0 && cp <= 0xFF {
		return uint32(cp) // Latin-1 keysyms equal their code points
	}
	switch cp {
	case '\b':
		return 0xFF08 // BackSpace
	case '\t':
		return 0xFF09 // Tab
	case '\r', '\n':
		return 0xFF0D // Return
	case 0x1B:
		return 0xFF1B // Escape
	}
	return 0x01000000 | uint32(cp)
}

// Mouse injects a pointer event.
func (d *Desktop) Mouse(e rdp.MouseEvent) {
	s := d.s
	if !e.NoMove {
		s.notify("NotifyPointerMotionAbsolute", string(s.stream), float64(e.X), float64(e.Y))
	}
	if btn := evdev.Button(e.Button); btn != 0 {
		s.notify("NotifyPointerButton", int32(btn), e.Down)
	}
	// RDP wheel deltas are 120 per notch, positive away from the user
	// (up) vertically and right horizontally; Mutter's steps are
	// positive down and right.
	if e.Wheel != 0 {
		s.scroll(0, -e.Wheel)
	}
	if e.HWheel != 0 {
		s.scroll(1, e.HWheel)
	}
}

func (s *session) scroll(axis uint32, delta int) {
	if delta%120 == 0 {
		s.notify("NotifyPointerAxisDiscrete", axis, int32(delta/120))
		return
	}
	// Smooth scrolling: 10 pixels per notch, with the wheel source and
	// finish flags.
	const flagFinish, flagWheel = 1, 2
	v := float64(delta) / 120 * 10
	dx, dy := 0.0, v
	if axis == 1 {
		dx, dy = v, 0
	}
	s.notify("NotifyPointerAxis", dx, dy, uint32(flagFinish|flagWheel))
}

// SyncToggles matches the Caps Lock and Num Lock state to the client's
// by pressing the keys as needed.
func (d *Desktop) SyncToggles(flags uint32) {
	s := d.s
	for _, k := range []struct {
		prop string
		want bool
		code uint32
	}{
		{"CapsLockState", flags&rdp.ToggleCapsLock != 0, 58},
		{"NumLockState", flags&rdp.ToggleNumLock != 0, 69},
	} {
		v, err := s.rd.GetProperty(rdSession + "." + k.prop)
		if err != nil {
			continue
		}
		if on, ok := v.Value().(bool); ok && on != k.want {
			s.notify("NotifyKeyboardKeycode", k.code, true)
			s.notify("NotifyKeyboardKeycode", k.code, false)
		}
	}
}
