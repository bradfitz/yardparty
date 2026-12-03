// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

// Package kwindesk implements rdp.Desktop for KDE Plasma using KWin's own
// Wayland protocols, without the xdg-desktop-portal and its consent
// dialog: zkde_screencast_unstable_v1 for capture (frames arrive over
// PipeWire), org_kde_kwin_fake_input for input and data-control for the
// clipboard.
//
// KWin before Plasma 6.8 only offers the screencast and fake input
// protocols to programs that a .desktop file vouches for (see package
// kdetrust); Plasma 6.8 and later offer them to any unsandboxed program.
package kwindesk

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/bradfitz/yardparty/evdev"
	"github.com/bradfitz/yardparty/rdp"
	"github.com/bradfitz/yardparty/screencast"
	"github.com/bradfitz/yardparty/wlclient"
)

// Options configures New.
type Options struct {
	// Output is the name of the output (monitor) to share, such as
	// "HDMI-A-1". If empty, the first output is used.
	Output string
}

// Interface versions this package implements.
const (
	verOutput      = 4
	verSeat        = 1
	verScreencast  = 5 // version 6 replaces the created event's node ID with an object serial
	verFakeInput   = 6
	verDataControl = 1

	pointerMetadata = 4 // zkde_screencast pointer mode
)

// ErrNotTrusted is returned when KWin doesn't offer its screencast and
// fake input protocols to this program.
var ErrNotTrusted = errors.New("kwindesk: KWin doesn't offer zkde_screencast_unstable_v1 and org_kde_kwin_fake_input to this program; before Plasma 6.8 it needs a .desktop file listing them (see yardparty kde-setup)")

type output struct {
	id         uint32
	name       string
	x, y       int // position in the global (logical) space
	w, h       int // current mode, in pixels
	scale      int
	gotCurrent bool
}

// session is a KWin connection and screencast, shared by all Desktops.
type session struct {
	c         *wlclient.Conn
	cap       *screencast.Capture
	out       *output
	fake      uint32 // org_kde_kwin_fake_input
	fakeVer   uint32
	clip      *wlclient.DataControl
	surr      uint16 // pending UTF-16 high surrogate
	refs      int    // guarded by sessMu
	imu       sync.Mutex
	streamObj uint32
}

var (
	sessMu sync.Mutex
	sess   *session
)

// Desktop is a KWin output.
type Desktop struct {
	*screencast.View
	s *session
}

// New connects to KWin (sharing an existing connection if there is a
// healthy one) and returns a Desktop.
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
	return &Desktop{s: sess, View: sess.cap.NewView()}, nil
}

func newSession(opts Options) (_ *session, err error) {
	c, err := wlclient.Dial()
	if err != nil {
		return nil, fmt.Errorf("kwindesk: connecting to KWin: %w", err)
	}
	s := &session{c: c, cap: screencast.New()}
	defer func() {
		if err != nil {
			s.close()
			if !errors.Is(err, ErrNotTrusted) {
				err = fmt.Errorf("kwindesk: %w", err)
			}
		}
	}()
	registry, globals, err := c.Globals()
	if err != nil {
		return nil, err
	}
	var outputs []*output
	var omu sync.Mutex
	var screencastMgr, seat, dcm uint32
	for _, g := range globals {
		var err error
		switch g.Iface {
		case "wl_output":
			o := &output{scale: 1}
			o.id, _, err = c.Bind(registry, g, verOutput, func(op uint16, a *wlclient.Args) {
				omu.Lock()
				defer omu.Unlock()
				switch op {
				case 0: // geometry
					o.x, o.y = int(a.Int()), int(a.Int())
				case 1: // mode
					flags, w, h := a.Uint(), a.Int(), a.Int()
					if flags&1 != 0 {
						o.w, o.h, o.gotCurrent = int(w), int(h), true
					}
				case 3: // scale
					o.scale = max(1, int(a.Int()))
				case 4: // name
					o.name = a.String()
				}
			})
			outputs = append(outputs, o)
		case "wl_seat":
			if seat == 0 {
				seat, _, err = c.Bind(registry, g, verSeat, nil)
			}
		case "zkde_screencast_unstable_v1":
			screencastMgr, _, err = c.Bind(registry, g, verScreencast, nil)
		case "org_kde_kwin_fake_input":
			s.fake, s.fakeVer, err = c.Bind(registry, g, verFakeInput, nil)
		case "zwlr_data_control_manager_v1", "ext_data_control_manager_v1":
			if dcm == 0 || g.Iface == "ext_data_control_manager_v1" {
				dcm, _, err = c.Bind(registry, g, verDataControl, nil)
			}
		}
		if err != nil {
			return nil, err
		}
	}
	if screencastMgr == 0 || s.fake == 0 {
		return nil, ErrNotTrusted
	}
	if err := c.Roundtrip(); err != nil {
		return nil, err
	}
	omu.Lock()
	for _, o := range outputs {
		if opts.Output == "" || o.name == opts.Output {
			s.out = o
			break
		}
	}
	omu.Unlock()
	if s.out == nil {
		return nil, fmt.Errorf("no output %q", opts.Output)
	}

	// Fake input wants an authenticate request first; KWin approves it.
	if err := c.Send(s.fake, 0, (&wlclient.Msg{}).String("yardparty").String("remote desktop")); err != nil {
		return nil, err
	}
	if dcm != 0 && seat != 0 {
		if s.clip, err = wlclient.NewDataControl(c, dcm, seat); err != nil {
			return nil, err
		}
	}

	// Start the screencast and wait for its PipeWire node.
	type result struct {
		node uint32
		err  error
	}
	res := make(chan result, 1)
	s.streamObj = c.NewID(func(op uint16, a *wlclient.Args) {
		var r result
		switch op {
		case 0: // closed
			r.err = errors.New("screencast closed by KWin")
		case 1: // created
			r.node = a.Uint()
		case 2: // failed
			r.err = fmt.Errorf("screencast failed: %s", a.String())
		default:
			return
		}
		select {
		case res <- r:
		default:
		}
	})
	if err := c.Send(screencastMgr, 0, (&wlclient.Msg{}).Uint(s.streamObj).Uint(s.out.id).Uint(pointerMetadata)); err != nil {
		return nil, err
	}
	var r result
	select {
	case r = <-res:
	case <-c.Done():
		return nil, fmt.Errorf("connection lost: %v", c.Err())
	case <-time.After(10 * time.Second):
		return nil, errors.New("timed out waiting for the screencast")
	}
	if r.err != nil {
		return nil, r.err
	}
	if err := s.cap.Start(r.node); err != nil {
		return nil, fmt.Errorf("PipeWire: %w", err)
	}
	return s, nil
}

func (s *session) failed() error {
	if err := s.c.Err(); err != nil {
		return err
	}
	return s.cap.Err()
}

func (s *session) close() {
	s.cap.Close()
	s.c.Close()
}

// Close releases the Desktop.
func (d *Desktop) Close() error {
	d.View.Close()
	sessMu.Lock()
	defer sessMu.Unlock()
	d.s.refs--
	if d.s.refs == 0 && d.s == sess {
		sess.close()
		sess = nil
	}
	return nil
}

// Pointer implements rdp.PointerSource.
func (d *Desktop) Pointer() (rdp.PointerState, error) {
	return d.s.cap.Pointer(), nil
}

// Fake input request opcodes.
const (
	fiButton         = 2
	fiAxis           = 3
	fiMotionAbsolute = 9
	fiKeyboardKey    = 10
	fiKeyboardKeysym = 12
)

// toGlobal converts frame coordinates to KWin's global logical
// coordinates.
func (s *session) toGlobal(x, y int) (float64, float64) {
	o := s.out
	fw, fh := s.cap.Size()
	lw, lh := float64(o.w)/float64(o.scale), float64(o.h)/float64(o.scale)
	if fw <= 0 || fh <= 0 || lw <= 0 || lh <= 0 {
		return float64(o.x + x), float64(o.y + y)
	}
	return float64(o.x) + float64(x)*lw/float64(fw), float64(o.y) + float64(y)*lh/float64(fh)
}

// Mouse injects a pointer event.
func (d *Desktop) Mouse(e rdp.MouseEvent) {
	s := d.s
	s.imu.Lock()
	defer s.imu.Unlock()
	if !e.NoMove && s.fakeVer >= 3 {
		x, y := s.toGlobal(e.X, e.Y)
		s.c.Send(s.fake, fiMotionAbsolute, (&wlclient.Msg{}).Fixed(x).Fixed(y))
	}
	if btn := evdev.Button(e.Button); btn != 0 {
		state := uint32(0)
		if e.Down {
			state = 1
		}
		s.c.Send(s.fake, fiButton, (&wlclient.Msg{}).Uint(uint32(btn)).Uint(state))
	}
	// RDP wheel deltas are 120 per notch, positive away from the user
	// (up) vertically and right horizontally; KWin's axis values are
	// positive down and right, 15 per notch.
	if e.Wheel != 0 {
		s.c.Send(s.fake, fiAxis, (&wlclient.Msg{}).Uint(0).Fixed(-float64(e.Wheel)/120*15))
	}
	if e.HWheel != 0 {
		s.c.Send(s.fake, fiAxis, (&wlclient.Msg{}).Uint(1).Fixed(float64(e.HWheel)/120*15))
	}
}

// Key injects a keyboard event.
func (d *Desktop) Key(e rdp.KeyEvent) {
	s := d.s
	s.imu.Lock()
	defer s.imu.Unlock()
	state := uint32(0)
	if e.Down {
		state = 1
	}
	if e.IsUnicode {
		if s.fakeVer < 6 {
			return // keyboard_keysym needs Plasma 6
		}
		cp := rune(e.Unicode)
		switch {
		case e.Unicode >= 0xD800 && e.Unicode < 0xDC00:
			if e.Down {
				s.surr = e.Unicode
			}
			return
		case e.Unicode >= 0xDC00 && e.Unicode < 0xE000:
			if s.surr == 0 {
				return
			}
			cp = 0x10000 + (rune(s.surr)-0xD800)<<10 + rune(e.Unicode-0xDC00)
			if !e.Down {
				s.surr = 0
			}
		}
		s.c.Send(s.fake, fiKeyboardKeysym, (&wlclient.Msg{}).Uint(evdev.Keysym(cp)).Uint(state))
		return
	}
	if s.fakeVer < 4 {
		return
	}
	if code := evdev.KeyCode(e.Scancode, e.Extended); code != 0 {
		s.c.Send(s.fake, fiKeyboardKey, (&wlclient.Msg{}).Uint(uint32(code)).Uint(state))
	}
}

// SyncToggles is a no-op; KWin tracks lock state from the keys.
func (d *Desktop) SyncToggles(flags uint32) {}

// ClipboardSequence implements rdp.Clipboard.
func (d *Desktop) ClipboardSequence() uint32 {
	if d.s.clip == nil {
		return 0
	}
	return d.s.clip.Sequence()
}

// ClipboardText implements rdp.Clipboard.
func (d *Desktop) ClipboardText() (string, bool) {
	if d.s.clip == nil {
		return "", false
	}
	return d.s.clip.Text()
}

// SetClipboardText implements rdp.Clipboard.
func (d *Desktop) SetClipboardText(text string) (uint32, error) {
	if d.s.clip == nil {
		return 0, nil
	}
	return d.s.clip.SetText(text)
}
