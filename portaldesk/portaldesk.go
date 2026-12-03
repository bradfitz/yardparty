// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

// Package portaldesk implements rdp.Desktop with the xdg-desktop-portal
// RemoteDesktop and ScreenCast interfaces, which KDE Plasma (and other
// desktops) provide: input goes through the portal and frames arrive
// over PipeWire.
//
// Starting a portal session normally shows a consent dialog. To avoid
// asking every time, the session requests a persistent grant and keeps
// the portal's restore token in Options.RestoreTokenFile, so the dialog
// appears at most once. Pre-authorizing the program so that the dialog
// never appears is platform specific; see package kdetrust.
package portaldesk

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bradfitz/yardparty/evdev"
	"github.com/bradfitz/yardparty/rdp"
	"github.com/bradfitz/yardparty/screencast"
	"github.com/godbus/dbus/v5"
)

const (
	portalBus           = "org.freedesktop.portal.Desktop"
	portalPath          = "/org/freedesktop/portal/desktop"
	ifaceRD             = "org.freedesktop.portal.RemoteDesktop"
	ifaceSC             = "org.freedesktop.portal.ScreenCast"
	ifaceRequest        = "org.freedesktop.portal.Request"
	ifaceSession        = "org.freedesktop.portal.Session"
	deviceKeyboard      = 1
	devicePointer       = 2
	sourceMonitor       = 1
	cursorMetadata      = 4 // ScreenCast cursor_mode: metadata
	cursorEmbedded      = 2
	persistUntilRevoked = 2
)

// Options configures New.
type Options struct {
	// RestoreTokenFile, if non-empty, is where the portal's restore
	// token is kept between sessions so that, once the user has allowed
	// access, later sessions start without asking again.
	RestoreTokenFile string

	// AppID, if non-empty, is the app ID to register with the portal
	// (xdg-desktop-portal 1.20 and later need a matching .desktop file).
	// The app ID is what pre-authorization (see package kdetrust) and
	// remembered grants are keyed by. Older portals derive the app ID
	// from the systemd unit name (app-<id>.service) instead.
	AppID string

	// Timeout bounds how long New waits for the user to answer the
	// consent dialog. If zero, two minutes.
	Timeout time.Duration
}

// DefaultRestoreTokenFile returns the default location for the restore
// token: $XDG_STATE_HOME/yardparty/portal-restore-token.
func DefaultRestoreTokenFile() string {
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, "yardparty", "portal-restore-token")
}

// session is a portal remote desktop session, shared by all Desktops.
type session struct {
	conn    *dbus.Conn
	portal  dbus.BusObject
	handle  dbus.ObjectPath // the portal session
	stream  uint32          // PipeWire node of the shared monitor
	sw, sh  int             // stream size in its (logical) coordinates
	cap     *screencast.Capture
	signals chan *dbus.Signal

	mu       sync.Mutex
	err      error
	surr     uint16 // pending UTF-16 high surrogate
	clip     *clipboard
	refs     int // guarded by sessMu
	requests map[dbus.ObjectPath]chan map[string]dbus.Variant
}

var (
	sessMu sync.Mutex
	sess   *session
)

// Desktop is a monitor shared through the portal.
type Desktop struct {
	*screencast.View
	s *session
}

// New starts (or joins) a portal remote desktop session and returns a
// Desktop. It may block while the user answers the consent dialog.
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

var tokenSeq int

func token() string {
	tokenSeq++
	return fmt.Sprintf("yardparty%d_%d", os.Getpid(), tokenSeq)
}

func newSession(opts Options) (_ *session, err error) {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return nil, fmt.Errorf("portaldesk: connecting to the session bus: %w", err)
	}
	s := &session{
		conn: conn, portal: conn.Object(portalBus, portalPath),
		cap: screencast.New(), signals: make(chan *dbus.Signal, 64),
		requests: map[dbus.ObjectPath]chan map[string]dbus.Variant{},
	}
	defer func() {
		if err != nil {
			s.close()
			err = fmt.Errorf("portaldesk: %w", err)
		}
	}()
	if opts.AppID != "" {
		// This must be the connection's first portal call.
		err := conn.Object(portalBus, portalPath).Call("org.freedesktop.host.portal.Registry.Register", 0, opts.AppID, map[string]dbus.Variant{}).Err
		if err != nil {
			log.Printf("portaldesk: registering app ID %q: %v (needs xdg-desktop-portal 1.20+ and %s.desktop)", opts.AppID, err, opts.AppID)
		}
	}
	conn.Signal(s.signals)
	if err := conn.AddMatchSignal(dbus.WithMatchInterface(ifaceRequest), dbus.WithMatchMember("Response")); err != nil {
		return nil, err
	}
	go s.handleSignals()

	timeout := opts.Timeout
	if timeout == 0 {
		timeout = 2 * time.Minute
	}

	// CreateSession.
	res, err := s.request(ifaceRD+".CreateSession", 10*time.Second, map[string]dbus.Variant{
		"session_handle_token": dbus.MakeVariant(token()),
	})
	if err != nil {
		return nil, fmt.Errorf("CreateSession: %w", err)
	}
	h, _ := res["session_handle"].Value().(string)
	if h == "" {
		return nil, errors.New("CreateSession: no session handle")
	}
	s.handle = dbus.ObjectPath(h)
	if err := conn.AddMatchSignal(dbus.WithMatchObjectPath(s.handle), dbus.WithMatchInterface(ifaceSession)); err != nil {
		return nil, err
	}

	// SelectDevices, asking for a persistent grant.
	devOpts := map[string]dbus.Variant{
		"types":        dbus.MakeVariant(uint32(deviceKeyboard | devicePointer)),
		"persist_mode": dbus.MakeVariant(uint32(persistUntilRevoked)),
	}
	if t := readToken(opts.RestoreTokenFile); t != "" {
		devOpts["restore_token"] = dbus.MakeVariant(t)
	}
	if _, err := s.request(ifaceRD+".SelectDevices", 10*time.Second, s.handle, devOpts); err != nil {
		return nil, fmt.Errorf("SelectDevices: %w", err)
	}

	// SelectSources: one monitor, with the cursor as metadata if the
	// portal supports it.
	cursorMode := uint32(cursorEmbedded)
	if v, err := s.portal.GetProperty(ifaceSC + ".AvailableCursorModes"); err == nil {
		if m, ok := v.Value().(uint32); ok && m&cursorMetadata != 0 {
			cursorMode = cursorMetadata
		}
	}
	if _, err := s.request(ifaceSC+".SelectSources", 10*time.Second, s.handle, map[string]dbus.Variant{
		"types":       dbus.MakeVariant(uint32(sourceMonitor)),
		"multiple":    dbus.MakeVariant(false),
		"cursor_mode": dbus.MakeVariant(cursorMode),
	}); err != nil {
		return nil, fmt.Errorf("SelectSources: %w", err)
	}

	if err := s.initClipboard(); err != nil {
		log.Printf("portaldesk: clipboard disabled: %v", err)
	}

	// Start: this is where the consent dialog may appear.
	res, err = s.request(ifaceRD+".Start", timeout, s.handle, "", map[string]dbus.Variant{})
	if err != nil {
		return nil, fmt.Errorf("Start: %w", err)
	}
	if t, _ := res["restore_token"].Value().(string); t != "" {
		if err := writeToken(opts.RestoreTokenFile, t); err != nil {
			log.Printf("portaldesk: saving restore token: %v", err)
		}
	}
	streams, ok := res["streams"].Value().([][]any)
	if !ok || len(streams) == 0 || len(streams[0]) < 2 {
		return nil, errors.New("Start: no streams (was screen sharing allowed?)")
	}
	s.stream, _ = streams[0][0].(uint32)
	if props, ok := streams[0][1].(map[string]dbus.Variant); ok {
		if v, ok := props["size"]; ok {
			if sz, ok := v.Value().([]any); ok && len(sz) == 2 {
				w, _ := sz[0].(int32)
				h, _ := sz[1].(int32)
				s.sw, s.sh = int(w), int(h)
			}
		}
	}

	var fd dbus.UnixFD
	if err := s.portal.Call(ifaceSC+".OpenPipeWireRemote", 0, s.handle, map[string]dbus.Variant{}).Store(&fd); err != nil {
		return nil, fmt.Errorf("OpenPipeWireRemote: %w", err)
	}
	if err := s.cap.StartFD(int(fd), s.stream); err != nil {
		return nil, fmt.Errorf("PipeWire: %w", err)
	}
	s.startClipboard()
	return s, nil
}

// request calls a portal method that answers with a Request object and
// waits for its Response. The handle_token option is added to the
// method's last argument, its options.
func (s *session) request(method string, timeout time.Duration, args ...any) (map[string]dbus.Variant, error) {
	tok := token()
	opts := args[len(args)-1].(map[string]dbus.Variant)
	opts["handle_token"] = dbus.MakeVariant(tok)
	// Register the expected request path before calling, so a fast
	// response isn't missed.
	sender := strings.ReplaceAll(strings.TrimPrefix(s.conn.Names()[0], ":"), ".", "_")
	path := dbus.ObjectPath("/org/freedesktop/portal/desktop/request/" + sender + "/" + tok)
	ch := make(chan map[string]dbus.Variant, 1)
	s.mu.Lock()
	s.requests[path] = ch
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.requests, path)
		s.mu.Unlock()
	}()
	var got dbus.ObjectPath
	if err := s.portal.Call(method, 0, args...).Store(&got); err != nil {
		return nil, err
	}
	if got != path {
		// Old portals may not honor handle_token; follow the returned path.
		s.mu.Lock()
		s.requests[got] = ch
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			delete(s.requests, got)
			s.mu.Unlock()
		}()
	}
	select {
	case res := <-ch:
		code, _ := res["\x00response"].Value().(uint32)
		switch code {
		case 0:
			return res, nil
		case 1:
			return nil, errors.New("denied by the user")
		default:
			return nil, fmt.Errorf("failed (response %d)", code)
		}
	case <-time.After(timeout):
		return nil, errors.New("timed out waiting for the portal")
	}
}

func (s *session) handleSignals() {
	for sig := range s.signals {
		switch sig.Name {
		case ifaceRequest + ".Response":
			if len(sig.Body) != 2 {
				continue
			}
			code, _ := sig.Body[0].(uint32)
			res, _ := sig.Body[1].(map[string]dbus.Variant)
			if res == nil {
				res = map[string]dbus.Variant{}
			}
			res["\x00response"] = dbus.MakeVariant(code)
			s.mu.Lock()
			ch := s.requests[sig.Path]
			s.mu.Unlock()
			if ch != nil {
				select {
				case ch <- res:
				default:
				}
			}
		case ifaceSession + ".Closed":
			if sig.Path == s.handle {
				s.fail(errors.New("session closed by the portal"))
			}
		default:
			s.handleClipboardSignal(sig)
		}
	}
}

func readToken(file string) string {
	if file == "" {
		return ""
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func writeToken(file, tok string) error {
	if file == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	return os.WriteFile(file, []byte(tok+"\n"), 0o600)
}

func (s *session) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		s.err = err
	}
}

func (s *session) failed() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		if err := s.cap.Err(); err != nil {
			return err
		}
	}
	return s.err
}

func (s *session) close() {
	s.fail(errors.New("closed"))
	s.cap.Close()
	if s.handle != "" {
		s.conn.Object(portalBus, s.handle).Call(ifaceSession+".Close", 0)
	}
	s.conn.Close()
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

// notify calls a RemoteDesktop input method without waiting for a
// reply. Every input method takes the session and an options dict
// first.
func (s *session) notify(method string, args ...any) {
	all := append([]any{s.handle, map[string]dbus.Variant{}}, args...)
	s.portal.Go(ifaceRD+"."+method, dbus.FlagNoReplyExpected, nil, all...)
}

// toStream converts frame coordinates to the stream's coordinate
// space, which differs when the output is scaled.
func (s *session) toStream(x, y int) (float64, float64) {
	fw, fh := s.cap.Size()
	if s.sw <= 0 || s.sh <= 0 || fw <= 0 || fh <= 0 {
		return float64(x), float64(y)
	}
	return float64(x) * float64(s.sw) / float64(fw), float64(y) * float64(s.sh) / float64(fh)
}

// Key injects a keyboard event.
func (d *Desktop) Key(e rdp.KeyEvent) {
	s := d.s
	state := uint32(0)
	if e.Down {
		state = 1
	}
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
		s.notify("NotifyKeyboardKeysym", int32(evdev.Keysym(cp)), state)
		return
	}
	if code := evdev.KeyCode(e.Scancode, e.Extended); code != 0 {
		s.notify("NotifyKeyboardKeycode", int32(code), state)
	}
}

// Mouse injects a pointer event.
func (d *Desktop) Mouse(e rdp.MouseEvent) {
	s := d.s
	if !e.NoMove {
		x, y := s.toStream(e.X, e.Y)
		s.notify("NotifyPointerMotionAbsolute", s.stream, x, y)
	}
	if btn := evdev.Button(e.Button); btn != 0 {
		state := uint32(0)
		if e.Down {
			state = 1
		}
		s.notify("NotifyPointerButton", int32(btn), state)
	}
	// RDP wheel deltas are 120 per notch, positive away from the user
	// (up) vertically and right horizontally; the portal's steps are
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
	v := float64(delta) / 120 * 10
	dx, dy := 0.0, v
	if axis == 1 {
		dx, dy = v, 0
	}
	all := []any{s.handle, map[string]dbus.Variant{"finish": dbus.MakeVariant(true)}, dx, dy}
	s.portal.Go(ifaceRD+".NotifyPointerAxis", dbus.FlagNoReplyExpected, nil, all...)
}

// SyncToggles is not supported by the portal, which exposes no lock key
// state; the client's lock keys still work as ordinary keys.
func (d *Desktop) SyncToggles(flags uint32) {}
