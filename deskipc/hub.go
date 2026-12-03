// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package deskipc

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bradfitz/yardparty/rdp"
)

// A Hub holds the current Client (the connection to the current helper
// process) and hands out rdp.Desktops that keep working across helper
// changes. While no helper is connected, desktops keep returning their
// last frame, so RDP connections survive the gap.
type Hub struct {
	mu   sync.Mutex
	cur  *Client
	gen  uint64        // incremented on each Set
	wake chan struct{} // closed and replaced on each Set

	nextView atomic.Uint32
}

// NewHub returns an empty Hub.
func NewHub() *Hub {
	return &Hub{wake: make(chan struct{})}
}

// Set makes c (which may be nil) the current client.
func (h *Hub) Set(c *Client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cur = c
	h.gen++
	close(h.wake)
	h.wake = make(chan struct{})
}

// current returns the current client (nil if none or broken) and its
// generation.
func (h *Hub) current() (*Client, uint64, chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.cur
	if c != nil && c.Broken() {
		c = nil
	}
	return c, h.gen, h.wake
}

// waitClient waits up to d for a usable client.
func (h *Hub) waitClient(d time.Duration) (*Client, uint64) {
	deadline := time.After(d)
	for {
		c, gen, wake := h.current()
		if c != nil {
			return c, gen
		}
		select {
		case <-wake:
		case <-deadline:
			return nil, gen
		}
	}
}

// NewDesktop returns an rdp.Desktop backed by the hub's current client.
func (h *Hub) NewDesktop() (rdp.Desktop, error) {
	return &proxy{hub: h, view: h.nextView.Add(1)}, nil
}

// proxy is an rdp.Desktop, rdp.PointerSource and rdp.Clipboard that
// forwards to the hub's current client.
type proxy struct {
	hub  *Hub
	view uint32

	mu      sync.Mutex // guards the fields below
	gen     uint64     // generation of the client mirror came from
	mirror  *rdp.Frame
	shape   *rdp.PointerShape
	clipSeq uint32
}

func (p *proxy) Capture() (*rdp.Frame, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	wait := time.Duration(0)
	if p.mirror == nil {
		wait = 15 * time.Second // nothing to show yet
	}
	c, gen := p.hub.waitClient(wait)
	if c == nil {
		if p.mirror != nil {
			p.mirror.DirtyValid, p.mirror.Dirty = true, nil // unchanged
			return p.mirror, nil
		}
		return nil, errors.New("no desktop helper available")
	}
	if gen != p.gen {
		// A new helper has no state for our view, so its first capture
		// sends every tile, overwriting the mirror.
		p.gen = gen
		p.shape = nil
	}
	f, err := c.CaptureInto(p.view, p.mirror)
	if err != nil {
		if p.mirror != nil {
			p.mirror.DirtyValid, p.mirror.Dirty = true, nil // unchanged
			return p.mirror, nil
		}
		return nil, err
	}
	p.mirror = f
	return f, nil
}

func (p *proxy) client() *Client {
	c, _, _ := p.hub.current()
	return c
}

func (p *proxy) Key(e rdp.KeyEvent) {
	if c := p.client(); c != nil {
		c.Key(e)
	}
}

func (p *proxy) Mouse(e rdp.MouseEvent) {
	if c := p.client(); c != nil {
		c.Mouse(e)
	}
}

func (p *proxy) SyncToggles(flags uint32) {
	if c := p.client(); c != nil {
		c.SyncToggles(flags)
	}
}

func (p *proxy) Pointer() (rdp.PointerState, error) {
	c := p.client()
	if c == nil {
		return rdp.PointerState{}, errors.New("no desktop helper available")
	}
	p.mu.Lock()
	have := p.shape
	p.mu.Unlock()
	st, err := c.Pointer(have)
	if err != nil {
		return st, err
	}
	p.mu.Lock()
	p.shape = st.Shape
	p.mu.Unlock()
	return st, nil
}

func (p *proxy) ClipboardSequence() uint32 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c := p.client(); c != nil {
		if seq, err := c.ClipboardSequence(); err == nil {
			p.clipSeq = seq
		}
	}
	return p.clipSeq
}

func (p *proxy) ClipboardText() (string, bool) {
	c := p.client()
	if c == nil {
		return "", false
	}
	text, ok, err := c.ClipboardText()
	return text, ok && err == nil
}

func (p *proxy) SetClipboardText(text string) (uint32, error) {
	c := p.client()
	if c == nil {
		return 0, errors.New("no desktop helper available")
	}
	return c.SetClipboardText(text)
}

func (p *proxy) Close() error {
	if c := p.client(); c != nil {
		c.CloseView(p.view)
	}
	return nil
}

func (p *proxy) SetSize(w, h int) error {
	c := p.client()
	if c == nil {
		return errors.New("no desktop helper available")
	}
	return c.SetSize(w, h)
}

func (p *proxy) RestoreSize() error {
	c := p.client()
	if c == nil {
		return errors.New("no desktop helper available")
	}
	return c.RestoreSize()
}

func (p *proxy) ReadAudio() ([]byte, error) {
	c := p.client()
	if c == nil {
		return nil, nil // no helper right now; silence
	}
	pcm, err := c.ReadAudio()
	if err != nil {
		return nil, nil
	}
	return pcm, nil
}
