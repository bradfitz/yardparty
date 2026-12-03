// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package rdp

import (
	"fmt"
	"sync"
	"time"
)

// This file implements the Display Control dynamic channel
// ([MS-RDPEDISP]), with which a client asks the server to change the
// desktop size to match its window, for example when the user resizes
// it.

// Resizer is an optional interface for desktops whose resolution can be
// changed to follow the client's window.
type Resizer interface {
	// SetSize changes the desktop resolution to approximately w x h.
	// The desktop may pick the nearest size it supports.
	SetSize(w, h int) error

	// RestoreSize restores the resolution in effect before SetSize.
	RestoreSize() error
}

const dispChannelName = "Microsoft::Windows::RDS::DisplayControl"

// Display Control PDU types.
const (
	dispPDUMonitorLayout = 0x00000002
	dispPDUCaps          = 0x00000005
)

// dispDebounce is how long the requested layout must be stable before
// the server applies it; clients send many layouts while the user drags
// a window edge.
const dispDebounce = 400 * time.Millisecond

type dispHandler struct {
	c  *conn
	rz Resizer

	mu      sync.Mutex
	timer   *time.Timer
	w, h    int
	changed bool // we changed the desktop size; restore on close
}

func (d *dispHandler) opened(ch *dvChannel) error {
	w := &writer{}
	w.u32(dispPDUCaps)
	w.u32(20)   // Length
	w.u32(1)    // MaxNumMonitors
	w.u32(8192) // MaxMonitorAreaFactorA
	w.u32(8192) // MaxMonitorAreaFactorB
	return ch.send(w.b)
}

func (d *dispHandler) data(ch *dvChannel, msg []byte) error {
	r := &reader{b: msg}
	typ := r.u32()
	r.u32() // Length
	if typ != dispPDUMonitorLayout {
		return nil
	}
	size := int(r.u32())
	n := int(r.u32())
	if r.err != nil || size < 40 || n < 1 || n > 16 {
		return fmt.Errorf("disp: bad monitor layout")
	}
	// Use the primary monitor (or the first).
	var w, h int
	for i := range n {
		m := &reader{b: r.take(size)}
		flags := m.u32()
		m.u32() // Left
		m.u32() // Top
		mw, mh := int(m.u32()), int(m.u32())
		if r.err != nil || m.err != nil {
			return fmt.Errorf("disp: short monitor layout")
		}
		if i == 0 || flags&1 != 0 {
			w, h = mw, mh
		}
	}
	d.c.vlogf("disp: client requests %dx%d", w, h)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.w, d.h = w, h
	if d.timer == nil {
		d.timer = time.AfterFunc(dispDebounce, d.apply)
	} else {
		d.timer.Reset(dispDebounce)
	}
	return nil
}

func (d *dispHandler) apply() {
	d.mu.Lock()
	w, h := d.w, d.h
	d.changed = true
	d.mu.Unlock()
	if err := d.rz.SetSize(w, h); err != nil {
		d.c.s.logf("rdp: %v: setting desktop size to %dx%d: %v", d.c.raw.RemoteAddr(), w, h, err)
	}
}

// close restores the desktop size if this connection changed it.
func (d *dispHandler) close() {
	d.mu.Lock()
	if d.timer != nil {
		d.timer.Stop()
	}
	changed := d.changed
	d.mu.Unlock()
	if changed {
		if err := d.rz.RestoreSize(); err != nil {
			d.c.s.logf("rdp: restoring desktop size: %v", err)
		}
	}
}
