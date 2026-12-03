// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package gnomedesk

import (
	"io"
	"log"
	"os"
	"slices"
	"time"

	"github.com/godbus/dbus/v5"
)

// This file implements clipboard sharing with Mutter's remote desktop
// selection API: SelectionOwnerChanged announces new contents, which
// SelectionRead returns through a pipe; after SetSelection, Mutter
// asks for our contents with SelectionTransfer.

var textMimes = []string{"text/plain;charset=utf-8", "UTF8_STRING", "text/plain", "TEXT", "STRING"}

const maxClipboard = 16 << 20

type clipState struct {
	enabled bool
	seq     uint32
	text    string
	hasText bool
	ours    string // text we own the selection with
}

func (s *session) initClipboard() error {
	if err := s.rd.Call(rdSession+".EnableClipboard", 0, map[string]dbus.Variant{}).Err; err != nil {
		return err
	}
	s.mu.Lock()
	s.clip.enabled = true
	s.mu.Unlock()
	return nil
}

func (s *session) selectionOwnerChanged(opts map[string]dbus.Variant) {
	if v, ok := opts["session-is-owner"]; ok {
		if owner, _ := v.Value().(bool); owner {
			return // our own SetSelection
		}
	}
	var mimes []string
	if v, ok := opts["mime-types"]; ok {
		mimes = mimeList(v.Value())
	}
	mime := ""
	for _, m := range textMimes {
		if slices.Contains(mimes, m) {
			mime = m
			break
		}
	}
	if mime == "" {
		s.mu.Lock()
		s.clip.seq++
		s.clip.text, s.clip.hasText = "", false
		s.mu.Unlock()
		return
	}
	go s.readSelection(mime)
}

// mimeList extracts the MIME types from a "mime-types" option, which
// Mutter sends as a one-element struct holding a string array, "(as)".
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
	if err := s.rd.Call(rdSession+".SelectionRead", 0, mime).Store(&fd); err != nil {
		log.Printf("gnomedesk: reading clipboard: %v", err)
		return
	}
	f := os.NewFile(uintptr(fd), "clipboard")
	defer f.Close()
	f.SetReadDeadline(time.Now().Add(5 * time.Second))
	b, err := io.ReadAll(io.LimitReader(f, maxClipboard))
	if err != nil {
		log.Printf("gnomedesk: reading clipboard: %v", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clip.seq++
	s.clip.text, s.clip.hasText = string(b), true
}

func (s *session) selectionTransfer(mime string, serial uint32) {
	s.mu.Lock()
	text := s.clip.ours
	s.mu.Unlock()
	var fd dbus.UnixFD
	if err := s.rd.Call(rdSession+".SelectionWrite", 0, serial).Store(&fd); err != nil {
		log.Printf("gnomedesk: writing clipboard: %v", err)
		return
	}
	f := os.NewFile(uintptr(fd), "clipboard")
	f.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := io.WriteString(f, text)
	f.Close()
	s.rd.Call(rdSession+".SelectionWriteDone", 0, serial, err == nil)
}

// ClipboardSequence implements rdp.Clipboard.
func (d *Desktop) ClipboardSequence() uint32 {
	d.s.mu.Lock()
	defer d.s.mu.Unlock()
	return d.s.clip.seq
}

// ClipboardText implements rdp.Clipboard.
func (d *Desktop) ClipboardText() (string, bool) {
	d.s.mu.Lock()
	defer d.s.mu.Unlock()
	return d.s.clip.text, d.s.clip.hasText
}

// SetClipboardText implements rdp.Clipboard.
func (d *Desktop) SetClipboardText(text string) (uint32, error) {
	s := d.s
	s.mu.Lock()
	enabled := s.clip.enabled
	s.mu.Unlock()
	if !enabled {
		return 0, nil
	}
	if err := s.rd.Call(rdSession+".SetSelection", 0, map[string]dbus.Variant{
		"mime-types": dbus.MakeVariant(textMimes),
	}).Err; err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clip.ours = text
	s.clip.seq++
	s.clip.text, s.clip.hasText = text, true
	return s.clip.seq, nil
}
