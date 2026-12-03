// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build windows

package windesk

import (
	"image"
	"log"
	"runtime"
	"sync"
	"time"

	"github.com/bradfitz/yardparty/rdp"
)

// dxgiCapturer runs Desktop Duplication on its own OS thread. The thread
// blocks in AcquireNextFrame (which costs almost nothing while the screen
// is idle, unlike polling it) and accumulates changed regions into a
// shared buffer, from which Capture copies out only what changed. It
// follows the input desktop itself, recreating the duplication after
// desktop switches and mode changes.
type dxgiCapturer struct {
	stop chan struct{}
	done chan struct{}

	mu      sync.Mutex
	ok      bool // duplication is running and pix is current
	gen     int  // incremented whenever pix is (re)allocated or reset
	w, h    int
	pix     []byte
	pending []image.Rectangle // regions changed since the last snapshot
	moves   []rdp.Move        // moves since the last snapshot, in order
	desktop string
}

func newDXGICapturer() *dxgiCapturer {
	c := &dxgiCapturer{stop: make(chan struct{}), done: make(chan struct{})}
	go c.loop()
	return c
}

func (c *dxgiCapturer) close() {
	close(c.stop)
	<-c.done
}

func (c *dxgiCapturer) loop() {
	runtime.LockOSThread() // never unlocked; the thread exits with us
	defer close(c.done)
	var f follower
	f.init()
	defer f.close()

	var dx *dupl
	defer func() {
		if dx != nil {
			dx.close()
		}
	}()
	var lastErr string
	var retryAt time.Time
	setOK := func(ok bool) {
		c.mu.Lock()
		c.ok = ok
		c.mu.Unlock()
	}
	for {
		select {
		case <-c.stop:
			return
		default:
		}
		f.follow()
		if dx != nil && f.curName != c.desktop {
			dx.close() // desktop switched; duplicate the new one
			dx = nil
			setOK(false)
		}
		if dx == nil {
			if time.Now().Before(retryAt) {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			var err error
			dx, err = newDupl()
			if err != nil {
				if msg := err.Error(); msg != lastErr {
					lastErr = msg
					log.Printf("windesk: Desktop Duplication unavailable on desktop %q, using GDI: %v", f.curName, err)
				}
				retryAt = time.Now().Add(2 * time.Second)
				continue
			}
			log.Printf("windesk: using Desktop Duplication on desktop %q (%dx%d)", f.curName, dx.w, dx.h)
			lastErr = ""
			c.mu.Lock()
			c.desktop = f.curName
			if c.w != dx.w || c.h != dx.h {
				c.w, c.h = dx.w, dx.h
				c.pix = make([]byte, dx.w*dx.h*4)
			}
			c.gen++ // the first frame from the new duplication is full
			c.pending = c.pending[:0]
			c.moves = c.moves[:0]
			c.mu.Unlock()
		}
		// Each AcquireNextFrame timeout costs several milliseconds of
		// CPU, so wait long; changes, desktop switches and mode changes
		// all end the wait early.
		dirty, moves, err := dx.acquire(1000)
		if err == errDXGITimeout {
			continue
		}
		if err == nil {
			c.mu.Lock()
			err = dx.readback(c.pix, dirty)
			c.pending = append(c.pending, dirty...)
			c.moves = append(c.moves, moves...)
			// Only report ready once pix holds a real frame.
			c.ok = err == nil
			c.mu.Unlock()
		}
		if err != nil {
			// Typically access lost (mode change, desktop switch, UAC).
			dx.close()
			dx = nil
			setOK(false)
		}
	}
}

// snapshot updates dst (owned by the caller, last updated at generation
// *gen) with the changes since the previous snapshot. It returns false
// if duplication isn't currently running.
func (c *dxgiCapturer) snapshot(dst *rdp.Frame, gen *int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.ok {
		return false
	}
	if *gen != c.gen || dst.Width != c.w || dst.Height != c.h {
		if dst.Width != c.w || dst.Height != c.h {
			*dst = rdp.Frame{Width: c.w, Height: c.h, Stride: c.w * 4, Pix: make([]byte, c.w*c.h*4)}
		}
		copy(dst.Pix, c.pix)
		dst.DirtyValid, dst.Dirty, dst.Moves = false, nil, nil
		*gen = c.gen
		c.pending = c.pending[:0]
		c.moves = c.moves[:0]
		return true
	}
	dst.Dirty = append(dst.Dirty[:0], c.pending...)
	dst.Moves = append(dst.Moves[:0], c.moves...)
	c.moves = c.moves[:0]
	dst.DirtyValid = true
	stride := c.w * 4
	for _, r := range c.pending {
		for y := r.Min.Y; y < r.Max.Y; y++ {
			o := y*stride + r.Min.X*4
			copy(dst.Pix[o:o+r.Dx()*4], c.pix[o:])
		}
	}
	c.pending = c.pending[:0]
	return true
}
