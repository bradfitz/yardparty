// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package portaldesk

import (
	"errors"
	"io"
	"log"
	"os"
	"slices"
	"time"

	"github.com/godbus/dbus/v5"
)

// This file implements clipboard sharing with the portal's Clipboard
// interface, which must be requested before the session starts. Not
// every portal backend implements it.

const ifaceClipboard = "org.freedesktop.portal.Clipboard"

var textMimes = []string{"text/plain;charset=utf-8", "UTF8_STRING", "text/plain", "TEXT", "STRING"}

const maxClipboard = 16 << 20

type clipboard struct {
	enabled bool // the portal granted clipboard access at Start
	seq     uint32
	text    string
	hasText bool
	ours    string
}

// initClipboard requests clipboard access for the session, before Start.
func (s *session) initClipboard() error {
	if _, err := s.portal.GetProperty(ifaceClipboard + ".version"); err != nil {
		return errors.New("the portal has no Clipboard interface")
	}
	if err := s.portal.Call(ifaceClipboard+".RequestClipboard", 0, s.handle, map[string]dbus.Variant{}).Err; err != nil {
		return err
	}
	if err := s.conn.AddMatchSignal(dbus.WithMatchInterface(ifaceClipboard)); err != nil {
		return err
	}
	s.mu.Lock()
	s.clip = &clipboard{}
	s.mu.Unlock()
	return nil
}

// startClipboard marks the clipboard usable once the session started.
func (s *session) startClipboard() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clip != nil {
		s.clip.enabled = true
	}
}

func (s *session) handleClipboardSignal(sig *dbus.Signal) {
	if len(sig.Body) == 0 {
		return
	}
	if h, _ := sig.Body[0].(dbus.ObjectPath); h != s.handle {
		return
	}
	switch sig.Name {
	case ifaceClipboard + ".SelectionOwnerChanged":
		if len(sig.Body) != 2 {
			return
		}
		opts, _ := sig.Body[1].(map[string]dbus.Variant)
		if v, ok := opts["session_is_owner"]; ok {
			if owner, _ := v.Value().(bool); owner {
				return
			}
		}
		var mimes []string
		if v, ok := opts["mime_types"]; ok {
			mimes = mimeList(v.Value())
		}
		for _, m := range textMimes {
			if slices.Contains(mimes, m) {
				go s.readSelection(m)
				return
			}
		}
		s.mu.Lock()
		if s.clip != nil {
			s.clip.seq++
			s.clip.text, s.clip.hasText = "", false
		}
		s.mu.Unlock()
	case ifaceClipboard + ".SelectionTransfer":
		if len(sig.Body) != 3 {
			return
		}
		serial, _ := sig.Body[2].(uint32)
		go s.selectionTransfer(serial)
	}
}

// mimeList extracts MIME types from a mime_types option, accepting a
// bare string array or one wrapped in a struct.
func mimeList(v any) []string {
	switch v := v.(type) {
	case []string:
		return v
	case []any:
		if len(v) == 1 {
			return mimeList(v[0])
		}
	}
	return nil
}

func (s *session) readSelection(mime string) {
	var fd dbus.UnixFD
	if err := s.portal.Call(ifaceClipboard+".SelectionRead", 0, s.handle, mime).Store(&fd); err != nil {
		log.Printf("portaldesk: reading clipboard: %v", err)
		return
	}
	f := os.NewFile(uintptr(fd), "clipboard")
	defer f.Close()
	f.SetReadDeadline(time.Now().Add(5 * time.Second))
	b, err := io.ReadAll(io.LimitReader(f, maxClipboard))
	if err != nil {
		log.Printf("portaldesk: reading clipboard: %v", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clip.seq++
	s.clip.text, s.clip.hasText = string(b), true
}

func (s *session) selectionTransfer(serial uint32) {
	s.mu.Lock()
	text := s.clip.ours
	s.mu.Unlock()
	var fd dbus.UnixFD
	if err := s.portal.Call(ifaceClipboard+".SelectionWrite", 0, s.handle, serial).Store(&fd); err != nil {
		log.Printf("portaldesk: writing clipboard: %v", err)
		return
	}
	f := os.NewFile(uintptr(fd), "clipboard")
	f.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := io.WriteString(f, text)
	f.Close()
	s.portal.Call(ifaceClipboard+".SelectionWriteDone", 0, s.handle, serial, err == nil)
}

func (d *Desktop) clip() *clipboard {
	d.s.mu.Lock()
	defer d.s.mu.Unlock()
	if d.s.clip == nil || !d.s.clip.enabled {
		return nil
	}
	return d.s.clip
}

// ClipboardSequence implements rdp.Clipboard.
func (d *Desktop) ClipboardSequence() uint32 {
	c := d.clip()
	if c == nil {
		return 0
	}
	d.s.mu.Lock()
	defer d.s.mu.Unlock()
	return c.seq
}

// ClipboardText implements rdp.Clipboard.
func (d *Desktop) ClipboardText() (string, bool) {
	c := d.clip()
	if c == nil {
		return "", false
	}
	d.s.mu.Lock()
	defer d.s.mu.Unlock()
	return c.text, c.hasText
}

// SetClipboardText implements rdp.Clipboard.
func (d *Desktop) SetClipboardText(text string) (uint32, error) {
	c := d.clip()
	if c == nil {
		return 0, nil
	}
	if err := d.s.portal.Call(ifaceClipboard+".SetSelection", 0, d.s.handle, map[string]dbus.Variant{
		"mime_types": dbus.MakeVariant(textMimes),
	}).Err; err != nil {
		return 0, err
	}
	d.s.mu.Lock()
	defer d.s.mu.Unlock()
	c.ours = text
	c.seq++
	c.text, c.hasText = text, true
	return c.seq, nil
}
