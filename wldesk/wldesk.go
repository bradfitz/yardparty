// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

// Package wldesk implements rdp.Desktop for Wayland compositors that
// support the wlroots protocols (sway, labwc, Wayfire, Hyprland and
// others, including Raspberry Pi OS's desktop): wlr-screencopy for
// capture and the virtual pointer and keyboard protocols for input. It
// speaks the Wayland wire protocol directly, without libwayland.
//
// GNOME and KDE don't implement these protocols; they need the
// xdg-desktop-portal RemoteDesktop and ScreenCast interfaces instead.
package wldesk

import (
	_ "embed"
	"errors"
	"fmt"
	"image"
	"log"
	"sync"
	"time"

	"github.com/bradfitz/yardparty/evdev"
	"github.com/bradfitz/yardparty/fanout"
	"github.com/bradfitz/yardparty/rdp"
	"github.com/bradfitz/yardparty/wlclient"
	"golang.org/x/sys/unix"
)

// usKeymap is the XKB keymap given to the virtual keyboard. Key codes
// are evdev codes, so the keymap only decides what they mean.
//
//go:embed us.xkb
var usKeymap []byte

// Options configures New.
type Options struct {
	// Output is the name of the output (monitor) to share, such as
	// "HDMI-A-1". If empty, the first output is used.
	Output string
}

// Interface versions this package implements.
const (
	verShm         = 1
	verOutput      = 4
	verSeat        = 1
	verScreencopy  = 3
	verVPointer    = 2
	verVKeyboard   = 1
	verDataControl = 1
	maxFPS         = 30
)

// session is a connection to the compositor, shared by all Desktops
// using the same output.
type session struct {
	c        *wlclient.Conn
	opts     Options
	registry uint32
	screen   *fanout.Screen
	start    time.Time

	shm, seat         uint32
	screencopy, scVer uint32
	output            uint32
	outName           string

	imu      sync.Mutex // guards input state
	pointer  uint32     // zwlr_virtual_pointer_v1, or 0
	keyboard uint32     // zwp_virtual_keyboard_v1, or 0
	outW     int        // output size, for absolute pointer motion
	outH     int
	depMods  uint32 // XKB modifiers held down
	lockMods uint32 // XKB modifiers locked (Caps Lock, Num Lock)

	clip *wlclient.DataControl // nil if the compositor lacks data-control

	refs int // Desktops using the session; guarded by sessMu
}

var (
	sessMu sync.Mutex
	sess   *session
)

// Desktop is a Wayland output.
type Desktop struct {
	s     *session
	view  *fanout.View
	mu    sync.Mutex // serializes Capture
	blank rdp.Frame
}

// New connects to the compositor named by $WAYLAND_DISPLAY (sharing an
// existing connection if there is a healthy one) and returns a Desktop.
func New(opts Options) (*Desktop, error) {
	sessMu.Lock()
	defer sessMu.Unlock()
	if sess != nil && (sess.c.Err() != nil || sess.opts != opts) && sess.refs == 0 {
		sess.c.Close()
		sess = nil
	}
	if sess == nil || sess.c.Err() != nil {
		s, err := newSession(opts)
		if err != nil {
			return nil, err
		}
		sess = s
	}
	sess.refs++
	return &Desktop{s: sess, view: sess.screen.NewView()}, nil
}

func newSession(opts Options) (*session, error) {
	c, err := wlclient.Dial()
	if err != nil {
		return nil, fmt.Errorf("wldesk: connecting to the compositor: %w", err)
	}
	s := &session{c: c, opts: opts, screen: fanout.NewScreen(), start: time.Now()}
	if err := s.init(); err != nil {
		c.Close()
		return nil, fmt.Errorf("wldesk: %w", err)
	}
	go s.captureLoop()
	return s, nil
}

type outputInfo struct {
	id         uint32
	name       string
	w, h       int
	gotCurrent bool
}

func (s *session) init() error {
	c := s.c
	registry, globals, err := c.Globals()
	if err != nil {
		return err
	}
	s.registry = registry
	var outputs []*outputInfo
	var omu sync.Mutex
	var vpm, vpmVer, vkm, dcm uint32
	for _, g := range globals {
		var err error
		switch g.Iface {
		case "wl_shm":
			s.shm, _, err = c.Bind(s.registry, g, verShm, nil)
		case "wl_seat":
			if s.seat == 0 {
				s.seat, _, err = c.Bind(s.registry, g, verSeat, nil)
			}
		case "wl_output":
			o := &outputInfo{}
			o.id, _, err = c.Bind(s.registry, g, verOutput, func(op uint16, a *wlclient.Args) {
				omu.Lock()
				defer omu.Unlock()
				switch op {
				case 1: // mode
					flags, w, h := a.Uint(), a.Int(), a.Int()
					if flags&1 != 0 { // current
						o.w, o.h, o.gotCurrent = int(w), int(h), true
					}
				case 4: // name
					o.name = a.String()
				}
			})
			outputs = append(outputs, o)
		case "zwlr_screencopy_manager_v1":
			s.screencopy, s.scVer, err = c.Bind(s.registry, g, verScreencopy, nil)
		case "zwlr_virtual_pointer_manager_v1":
			vpm, vpmVer, err = c.Bind(s.registry, g, verVPointer, nil)
		case "zwlr_data_control_manager_v1", "ext_data_control_manager_v1":
			if dcm == 0 || g.Iface == "ext_data_control_manager_v1" {
				dcm, _, err = c.Bind(s.registry, g, verDataControl, nil)
			}
		case "zwp_virtual_keyboard_manager_v1":
			vkm, _, err = c.Bind(s.registry, g, verVKeyboard, nil)
		}
		if err != nil {
			return err
		}
	}
	if s.screencopy == 0 {
		return errors.New("the compositor doesn't support wlr-screencopy (GNOME and KDE need the portal backend, which isn't written yet)")
	}
	if s.shm == 0 || len(outputs) == 0 {
		return errors.New("no wl_shm or wl_output")
	}
	if err := c.Roundtrip(); err != nil {
		return err
	}
	omu.Lock()
	var out *outputInfo
	for _, o := range outputs {
		if s.opts.Output == "" || o.name == s.opts.Output {
			out = o
			break
		}
	}
	if out == nil {
		var names []string
		for _, o := range outputs {
			names = append(names, o.name)
		}
		omu.Unlock()
		return fmt.Errorf("no output %q (have %q)", s.opts.Output, names)
	}
	s.output, s.outName = out.id, out.name
	s.outW, s.outH = out.w, out.h
	omu.Unlock()

	if vpm != 0 {
		s.pointer = c.NewID(nil)
		var err error
		if vpmVer >= 2 {
			err = c.Send(vpm, 2, (&wlclient.Msg{}).Uint(s.seat).Uint(s.output).Uint(s.pointer))
		} else {
			err = c.Send(vpm, 0, (&wlclient.Msg{}).Uint(s.seat).Uint(s.pointer))
		}
		if err != nil {
			return err
		}
	} else {
		log.Printf("wldesk: no virtual pointer support; mouse input disabled")
	}
	if vkm != 0 && s.seat != 0 {
		if err := s.initKeyboard(vkm); err != nil {
			return err
		}
	} else {
		log.Printf("wldesk: no virtual keyboard support; keyboard input disabled")
	}
	if dcm != 0 && s.seat != 0 {
		if s.clip, err = wlclient.NewDataControl(c, dcm, s.seat); err != nil {
			return err
		}
	} else {
		log.Printf("wldesk: no wlr-data-control support; clipboard sharing disabled")
	}
	return c.Roundtrip()
}

func (s *session) initKeyboard(vkm uint32) error {
	s.keyboard = s.c.NewID(nil)
	if err := s.c.Send(vkm, 0, (&wlclient.Msg{}).Uint(s.seat).Uint(s.keyboard)); err != nil {
		return err
	}
	fd, err := unix.MemfdCreate("wldesk-keymap", unix.MFD_CLOEXEC)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	km := append(usKeymap[:len(usKeymap):len(usKeymap)], 0) // NUL-terminated
	if _, err := unix.Write(fd, km); err != nil {
		return err
	}
	// format 1 is XKB_V1.
	return s.c.Send(s.keyboard, 0, (&wlclient.Msg{}).Uint(1).FD(fd).Uint(uint32(len(km))))
}

// shmBuffer is a wl_buffer backed by shared memory.
type shmBuffer struct {
	pool, buf            uint32
	mem                  []byte
	format, w, h, stride uint32
	memfd                int
}

func (s *session) newShmBuffer(format, w, h, stride uint32) (*shmBuffer, error) {
	size := int(stride * h)
	fd, err := unix.MemfdCreate("wldesk-frame", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, err
	}
	if err := unix.Ftruncate(fd, int64(size)); err != nil {
		unix.Close(fd)
		return nil, err
	}
	mem, err := unix.Mmap(fd, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		unix.Close(fd)
		return nil, err
	}
	b := &shmBuffer{mem: mem, format: format, w: w, h: h, stride: stride, memfd: fd}
	b.pool = s.c.NewID(nil)
	if err := s.c.Send(s.shm, 0, (&wlclient.Msg{}).Uint(b.pool).FD(fd).Int(int32(size))); err != nil {
		b.free(s)
		return nil, err
	}
	b.buf = s.c.NewID(nil)
	if err := s.c.Send(b.pool, 0, (&wlclient.Msg{}).Uint(b.buf).Int(0).Int(int32(w)).Int(int32(h)).Int(int32(stride)).Uint(format)); err != nil {
		b.free(s)
		return nil, err
	}
	return b, nil
}

func (b *shmBuffer) free(s *session) {
	if b.buf != 0 {
		s.c.Send(b.buf, 0, nil) // wl_buffer.destroy
	}
	if b.pool != 0 {
		s.c.Send(b.pool, 1, nil) // wl_shm_pool.destroy
	}
	unix.Munmap(b.mem)
	unix.Close(b.memfd)
}

// wl_shm formats.
const (
	fmtARGB8888 = 0
	fmtXRGB8888 = 1
	fmtABGR8888 = 0x34324241
	fmtXBGR8888 = 0x34324258
)

// frameEvent is a zwlr_screencopy_frame_v1 event.
type frameEvent struct {
	op uint16
	v  [4]uint32
}

// captureLoop repeatedly copies the output into the shared screen. With
// copy_with_damage, the compositor holds each copy until the output
// changes, so an idle screen costs nothing.
func (s *session) captureLoop() {
	var buf *shmBuffer
	defer func() {
		if buf != nil {
			buf.free(s)
		}
	}()
	first := true
	for s.c.Err() == nil {
		t0 := time.Now()
		evs := make(chan frameEvent, 1024)
		frame := s.c.NewID(func(op uint16, a *wlclient.Args) {
			var e frameEvent
			e.op = op
			for i := range e.v {
				e.v[i] = a.Uint()
			}
			select {
			case evs <- e:
			case <-s.c.Done():
			}
		})
		if err := s.c.Send(s.screencopy, 0, (&wlclient.Msg{}).Uint(frame).Int(0).Uint(s.output)); err != nil {
			break
		}
		// Wait for the buffer description.
		var format, w, h, stride uint32
		haveShm, ok := false, true
	describe:
		for {
			select {
			case e := <-evs:
				switch e.op {
				case 0: // buffer (shm)
					format, w, h, stride = e.v[0], e.v[1], e.v[2], e.v[3]
					haveShm = true
					if s.scVer < 3 {
						break describe
					}
				case 6: // buffer_done
					break describe
				case 3: // failed
					ok = false
					break describe
				}
			case <-s.c.Done():
				return
			}
		}
		if !ok || !haveShm {
			log.Printf("wldesk: screencopy failed (shm buffer offered: %v)", haveShm)
			s.c.Send(frame, 1, nil)
			time.Sleep(time.Second)
			continue
		}
		switch format {
		case fmtARGB8888, fmtXRGB8888, fmtABGR8888, fmtXBGR8888:
		default:
			s.c.Fail(fmt.Errorf("unsupported screencopy format %#x", format))
			return
		}
		if buf == nil || buf.format != format || buf.w != w || buf.h != h || buf.stride != stride {
			if buf != nil {
				buf.free(s)
			}
			var err error
			if buf, err = s.newShmBuffer(format, w, h, stride); err != nil {
				s.c.Fail(err)
				return
			}
			first = true
			s.imu.Lock()
			s.outW, s.outH = int(w), int(h)
			s.imu.Unlock()
		}
		op := uint16(0) // copy
		if s.scVer >= 2 && !first {
			op = 2 // copy_with_damage
		}
		if err := s.c.Send(frame, op, (&wlclient.Msg{}).Uint(buf.buf)); err != nil {
			break
		}
		var damage []image.Rectangle
		yInvert := false
	copying:
		for {
			select {
			case e := <-evs:
				switch e.op {
				case 1: // flags
					yInvert = e.v[0]&1 != 0
				case 4: // damage
					damage = append(damage, image.Rect(int(e.v[0]), int(e.v[1]), int(e.v[0]+e.v[2]), int(e.v[1]+e.v[3])))
				case 2: // ready
					break copying
				case 3: // failed
					ok = false
					break copying
				}
			case <-s.c.Done():
				return
			}
		}
		s.c.Send(frame, 1, nil) // destroy
		if !ok {
			log.Printf("wldesk: screencopy copy failed")
			time.Sleep(time.Second)
			continue
		}
		all := first || op == 0 || len(damage) == 0 || yInvert
		first = false
		s.screen.Update(func(f *rdp.Frame) ([]image.Rectangle, bool) {
			W, H := int(w), int(h)
			if f.Width != W || f.Height != H {
				*f = rdp.Frame{Width: W, Height: H, Stride: W * 4, Pix: make([]byte, W*H*4)}
				all = true
			}
			bounds := image.Rect(0, 0, W, H)
			rects := damage
			if all {
				rects = []image.Rectangle{bounds}
			}
			swap := format == fmtABGR8888 || format == fmtXBGR8888
			for _, r := range rects {
				r = r.Intersect(bounds)
				for y := r.Min.Y; y < r.Max.Y; y++ {
					sy := y
					if yInvert {
						sy = H - 1 - y
					}
					src := buf.mem[sy*int(stride)+r.Min.X*4 : sy*int(stride)+r.Max.X*4]
					dst := f.Pix[y*f.Stride+r.Min.X*4 : y*f.Stride+r.Max.X*4]
					copy(dst, src)
					if swap {
						for i := 0; i < len(dst); i += 4 {
							dst[i], dst[i+2] = dst[i+2], dst[i]
						}
					}
				}
			}
			if all {
				return nil, true
			}
			return damage, false
		})
		if d := time.Second/maxFPS - time.Since(t0); d > 0 {
			time.Sleep(d)
		}
	}
	log.Printf("wldesk: capture stopped: %v", s.c.Err())
}

// Capture returns the output's latest contents and what changed since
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
		if err := d.s.c.Err(); err != nil {
			return nil, fmt.Errorf("wldesk: %w", err)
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
		sess.c.Close()
		sess = nil
	}
	return nil
}

func (s *session) now() uint32 { return uint32(time.Since(s.start).Milliseconds()) }

// Key injects a keyboard event. Unicode input isn't supported.
func (d *Desktop) Key(e rdp.KeyEvent) {
	s := d.s
	if s.keyboard == 0 || e.IsUnicode {
		return
	}
	code := evdev.KeyCode(e.Scancode, e.Extended)
	if code == 0 {
		return
	}
	state := uint32(0)
	if e.Down {
		state = 1
	}
	s.imu.Lock()
	defer s.imu.Unlock()
	s.c.Send(s.keyboard, 1, (&wlclient.Msg{}).Uint(s.now()).Uint(uint32(code)).Uint(state))
	// wlroots doesn't derive modifier state from a virtual keyboard's
	// keys, so report it.
	dep, lock := s.depMods, s.lockMods
	if m := modMask(code); m != 0 {
		if e.Down {
			dep |= m
		} else {
			dep &^= m
		}
	}
	if e.Down {
		switch code {
		case keyCapsLock:
			lock ^= modLock
		case keyNumLock:
			lock ^= modNum
		}
	}
	s.setMods(dep, lock)
}

// XKB modifier masks in the embedded keymap.
const (
	modShift = 1 << 0
	modLock  = 1 << 1
	modCtrl  = 1 << 2
	modAlt   = 1 << 3 // Mod1
	modNum   = 1 << 4 // Mod2
	modSuper = 1 << 6 // Mod4

	keyCapsLock = 58
	keyNumLock  = 69
)

// modMask returns the modifier mask for an evdev modifier key code.
func modMask(code uint16) uint32 {
	switch code {
	case 42, 54: // KEY_LEFTSHIFT, KEY_RIGHTSHIFT
		return modShift
	case 29, 97: // KEY_LEFTCTRL, KEY_RIGHTCTRL
		return modCtrl
	case 56, 100: // KEY_LEFTALT, KEY_RIGHTALT
		return modAlt
	case 125, 126: // KEY_LEFTMETA, KEY_RIGHTMETA
		return modSuper
	}
	return 0
}

// setMods sends the modifier state if it changed. s.imu must be held.
func (s *session) setMods(dep, lock uint32) {
	if dep == s.depMods && lock == s.lockMods {
		return
	}
	s.depMods, s.lockMods = dep, lock
	s.c.Send(s.keyboard, 2, (&wlclient.Msg{}).Uint(dep).Uint(0).Uint(lock).Uint(0))
}

// Mouse injects a pointer event.
func (d *Desktop) Mouse(e rdp.MouseEvent) {
	s := d.s
	if s.pointer == 0 {
		return
	}
	s.imu.Lock()
	defer s.imu.Unlock()
	t := s.now()
	sent := false
	if !e.NoMove && s.outW > 0 && s.outH > 0 {
		x := min(max(e.X, 0), s.outW-1)
		y := min(max(e.Y, 0), s.outH-1)
		s.c.Send(s.pointer, 1, (&wlclient.Msg{}).Uint(t).Uint(uint32(x)).Uint(uint32(y)).Uint(uint32(s.outW)).Uint(uint32(s.outH)))
		sent = true
	}
	if btn := evdev.Button(e.Button); btn != 0 {
		state := uint32(0)
		if e.Down {
			state = 1
		}
		s.c.Send(s.pointer, 2, (&wlclient.Msg{}).Uint(t).Uint(uint32(btn)).Uint(state))
		sent = true
	}
	// RDP wheel deltas are 120 per notch, positive away from the user
	// (up) for the vertical wheel and right for the horizontal one;
	// Wayland axis values are positive down and right, conventionally
	// 15 per notch.
	axis := func(a uint32, delta int) {
		s.c.Send(s.pointer, 5, (&wlclient.Msg{}).Uint(0)) // axis_source: wheel
		v := float64(delta) / 120 * 15
		if n := delta / 120; n != 0 {
			s.c.Send(s.pointer, 7, (&wlclient.Msg{}).Uint(t).Uint(a).Fixed(v).Int(int32(n)))
		} else {
			s.c.Send(s.pointer, 3, (&wlclient.Msg{}).Uint(t).Uint(a).Fixed(v))
		}
		sent = true
	}
	if e.Wheel != 0 {
		axis(0, -e.Wheel)
	}
	if e.HWheel != 0 {
		axis(1, e.HWheel)
	}
	if sent {
		s.c.Send(s.pointer, 4, nil) // frame
	}
}

// SyncToggles sets the Caps Lock and Num Lock state.
func (d *Desktop) SyncToggles(flags uint32) {
	s := d.s
	if s.keyboard == 0 {
		return
	}
	var lock uint32
	if flags&rdp.ToggleNumLock != 0 {
		lock |= modNum
	}
	if flags&rdp.ToggleCapsLock != 0 {
		lock |= modLock
	}
	s.imu.Lock()
	defer s.imu.Unlock()
	s.setMods(s.depMods, lock)
}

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
