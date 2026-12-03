// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package wldesk

import (
	"io"
	"log"
	"os"
	"slices"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// This file implements clipboard sharing with the wlr-data-control
// protocol, which lets a client without a focused surface (like this
// one) read and set the selection.

// textMimes are the text MIME types offered and accepted, preferred
// first.
var textMimes = []string{"text/plain;charset=utf-8", "UTF8_STRING", "text/plain", "TEXT", "STRING"}

// maxClipboard is the most clipboard text read.
const maxClipboard = 16 << 20

type clipboard struct {
	s       *session
	manager uint32
	device  uint32

	mu      sync.Mutex
	seq     uint32
	text    string
	hasText bool
	source  uint32 // our selection source, while we own the selection
	offers  map[uint32][]string
}

func (s *session) initClipboard(manager uint32) error {
	cb := &clipboard{s: s, manager: manager, offers: map[uint32][]string{}}
	cb.device = s.c.newID(cb.handleDevice)
	if err := s.c.send(manager, 1, (&msg{}).uint(cb.device).uint(s.seat)); err != nil {
		return err
	}
	s.clip = cb
	return nil
}

// handleDevice handles zwlr_data_control_device_v1 events. It runs on
// the connection's read goroutine.
func (cb *clipboard) handleDevice(op uint16, a *args) {
	switch op {
	case 0: // data_offer
		id := a.uint()
		cb.mu.Lock()
		cb.offers[id] = nil
		cb.mu.Unlock()
		cb.s.c.mu.Lock()
		cb.s.c.handlers[id] = func(op uint16, a *args) {
			if op == 0 { // offer
				mime := a.string()
				cb.mu.Lock()
				if m, ok := cb.offers[id]; ok {
					cb.offers[id] = append(m, mime)
				}
				cb.mu.Unlock()
			}
		}
		cb.s.c.mu.Unlock()
	case 1: // selection
		id := a.uint()
		cb.mu.Lock()
		mimes := cb.offers[id]
		delete(cb.offers, id)
		ours := cb.source != 0
		cb.mu.Unlock()
		if id == 0 {
			return // selection cleared
		}
		if ours {
			// This is the selection we just set.
			cb.s.c.send(id, 1, nil)
			return
		}
		mime := ""
		for _, m := range textMimes {
			if slices.Contains(mimes, m) {
				mime = m
				break
			}
		}
		if mime == "" {
			cb.s.c.send(id, 1, nil)
			cb.mu.Lock()
			cb.seq++
			cb.hasText, cb.text = false, ""
			cb.mu.Unlock()
			return
		}
		cb.receive(id, mime)
	case 3: // primary_selection
		if id := a.uint(); id != 0 {
			cb.mu.Lock()
			delete(cb.offers, id)
			cb.mu.Unlock()
			cb.s.c.send(id, 1, nil)
		}
	case 2: // finished
		log.Printf("wldesk: clipboard device finished")
	}
}

// receive reads offer id's text in the background.
func (cb *clipboard) receive(id uint32, mime string) {
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		cb.s.c.send(id, 1, nil)
		return
	}
	err := cb.s.c.send(id, 0, (&msg{}).string(mime).fd(p[1]))
	unix.Close(p[1])
	cb.s.c.send(id, 1, nil) // destroy the offer; the transfer continues
	r := os.NewFile(uintptr(p[0]), "clipboard")
	if err != nil {
		r.Close()
		return
	}
	go func() {
		defer r.Close()
		r.SetReadDeadline(time.Now().Add(5 * time.Second))
		b, err := io.ReadAll(io.LimitReader(r, maxClipboard))
		if err != nil {
			log.Printf("wldesk: reading clipboard: %v", err)
			return
		}
		cb.mu.Lock()
		defer cb.mu.Unlock()
		cb.seq++
		cb.text, cb.hasText = string(b), true
	}()
}

// handleSource handles zwlr_data_control_source_v1 events for source id.
func (cb *clipboard) handleSource(id uint32, text string) handler {
	return func(op uint16, a *args) {
		switch op {
		case 0: // send
			a.string() // mime type
			fd := a.fd()
			if fd < 0 {
				return
			}
			go func() {
				f := os.NewFile(uintptr(fd), "clipboard")
				defer f.Close()
				f.SetWriteDeadline(time.Now().Add(5 * time.Second))
				io.WriteString(f, text)
			}()
		case 1: // cancelled: another client took the selection
			cb.mu.Lock()
			if cb.source == id {
				cb.source = 0
			}
			cb.mu.Unlock()
			cb.s.c.send(id, 1, nil)
		}
	}
}

func (cb *clipboard) set(text string) (uint32, error) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	id := cb.s.c.newID(nil)
	cb.s.c.mu.Lock()
	cb.s.c.handlers[id] = cb.handleSource(id, text)
	cb.s.c.mu.Unlock()
	if err := cb.s.c.send(cb.manager, 0, (&msg{}).uint(id)); err != nil {
		return 0, err
	}
	for _, m := range textMimes {
		cb.s.c.send(id, 0, (&msg{}).string(m))
	}
	if err := cb.s.c.send(cb.device, 0, (&msg{}).uint(id)); err != nil {
		return 0, err
	}
	cb.source = id
	cb.seq++
	cb.text, cb.hasText = text, true
	return cb.seq, nil
}

// ClipboardSequence implements rdp.Clipboard.
func (d *Desktop) ClipboardSequence() uint32 {
	cb := d.s.clip
	if cb == nil {
		return 0
	}
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.seq
}

// ClipboardText implements rdp.Clipboard.
func (d *Desktop) ClipboardText() (string, bool) {
	cb := d.s.clip
	if cb == nil {
		return "", false
	}
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.text, cb.hasText
}

// SetClipboardText implements rdp.Clipboard.
func (d *Desktop) SetClipboardText(text string) (uint32, error) {
	cb := d.s.clip
	if cb == nil {
		return 0, nil
	}
	return cb.set(text)
}
