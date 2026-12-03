// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package wlclient

import (
	"io"
	"log"
	"os"
	"slices"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// This file implements clipboard access with the data-control protocol
// (zwlr_data_control_manager_v1, or its standardized copy
// ext_data_control_manager_v1, which has the same messages), which lets
// a client without a focused surface read and set the selection.

// textMimes are the text MIME types offered and accepted, preferred
// first.
var textMimes = []string{"text/plain;charset=utf-8", "UTF8_STRING", "text/plain", "TEXT", "STRING"}

// maxClipboard is the most clipboard text read.
const maxClipboard = 16 << 20

type DataControl struct {
	c       *Conn
	manager uint32
	device  uint32

	mu      sync.Mutex
	seq     uint32
	text    string
	hasText bool
	source  uint32 // our selection source, while we own the selection
	offers  map[uint32][]string
}

// NewDataControl starts tracking the clipboard of seat through the bound
// data-control manager.
func NewDataControl(c *Conn, manager, seat uint32) (*DataControl, error) {
	cb := &DataControl{c: c, manager: manager, offers: map[uint32][]string{}}
	cb.device = c.NewID(cb.handleDevice)
	if err := c.Send(manager, 1, (&Msg{}).Uint(cb.device).Uint(seat)); err != nil {
		return nil, err
	}
	return cb, nil
}

// handleDevice handles zwlr_data_control_device_v1 events. It runs on
// the connection's read goroutine.
func (cb *DataControl) handleDevice(op uint16, a *Args) {
	switch op {
	case 0: // data_offer
		id := a.Uint()
		cb.mu.Lock()
		cb.offers[id] = nil
		cb.mu.Unlock()
		cb.c.SetHandler(id, func(op uint16, a *Args) {
			if op == 0 { // offer
				mime := a.String()
				cb.mu.Lock()
				if m, ok := cb.offers[id]; ok {
					cb.offers[id] = append(m, mime)
				}
				cb.mu.Unlock()
			}
		})
	case 1: // selection
		id := a.Uint()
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
			cb.c.Send(id, 1, nil)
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
			cb.c.Send(id, 1, nil)
			cb.mu.Lock()
			cb.seq++
			cb.hasText, cb.text = false, ""
			cb.mu.Unlock()
			return
		}
		cb.receive(id, mime)
	case 3: // primary_selection
		if id := a.Uint(); id != 0 {
			cb.mu.Lock()
			delete(cb.offers, id)
			cb.mu.Unlock()
			cb.c.Send(id, 1, nil)
		}
	case 2: // finished
		log.Printf("wlclient: clipboard device finished")
	}
}

// receive reads offer id's text in the background.
func (cb *DataControl) receive(id uint32, mime string) {
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		cb.c.Send(id, 1, nil)
		return
	}
	err := cb.c.Send(id, 0, (&Msg{}).String(mime).FD(p[1]))
	unix.Close(p[1])
	cb.c.Send(id, 1, nil) // destroy the offer; the transfer continues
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
			log.Printf("wlclient: reading clipboard: %v", err)
			return
		}
		cb.mu.Lock()
		defer cb.mu.Unlock()
		cb.seq++
		cb.text, cb.hasText = string(b), true
	}()
}

// handleSource handles zwlr_data_control_source_v1 events for source id.
func (cb *DataControl) handleSource(id uint32, text string) Handler {
	return func(op uint16, a *Args) {
		switch op {
		case 0: // send
			_ = a.String() // mime type
			fd := a.FD()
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
			cb.c.Send(id, 1, nil)
		}
	}
}

func (cb *DataControl) set(text string) (uint32, error) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	id := cb.c.NewID(nil)
	cb.c.SetHandler(id, cb.handleSource(id, text))
	if err := cb.c.Send(cb.manager, 0, (&Msg{}).Uint(id)); err != nil {
		return 0, err
	}
	for _, m := range textMimes {
		cb.c.Send(id, 0, (&Msg{}).String(m))
	}
	if err := cb.c.Send(cb.device, 0, (&Msg{}).Uint(id)); err != nil {
		return 0, err
	}
	cb.source = id
	cb.seq++
	cb.text, cb.hasText = text, true
	return cb.seq, nil
}

// Sequence returns a number that changes whenever the clipboard does.
func (cb *DataControl) Sequence() uint32 {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.seq
}

// Text returns the clipboard's text, if it holds text.
func (cb *DataControl) Text() (string, bool) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.text, cb.hasText
}

// SetText makes text the clipboard contents and returns the new Sequence.
func (cb *DataControl) SetText(text string) (uint32, error) {
	return cb.set(text)
}
