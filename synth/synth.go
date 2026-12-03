// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

// Package synth provides a synthetic rdp.Desktop for testing without a real
// screen: a gradient background with a square that moves to wherever the
// user clicks, a cursor-tracking crosshair, and a bar per key event.
package synth

import (
	"encoding/binary"
	"fmt"
	"image"
	"log"
	"math"
	"sync"
	"time"

	"github.com/bradfitz/yardparty/rdp"
)

// Desktop is a synthetic rdp.Desktop.
type Desktop struct {
	mu     sync.Mutex
	w, h   int
	sqX    int
	sqY    int
	mx, my int
	keys   int
	down   bool

	scrolling bool // F7 toggles: the gradient band below y=100 scrolls up
	yoff      int

	audioAt  time.Time // audio generated up to this time
	audioPos int       // samples generated
	frame    rdp.Frame
	Logf     func(string, ...any)
}

// New returns a synthetic desktop of the given size.
func New(w, h int) *Desktop {
	return &Desktop{w: w, h: h, sqX: w / 2, sqY: h / 2, Logf: log.Printf}
}

func (d *Desktop) Capture() (*rdp.Frame, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f := &d.frame
	if f.Pix == nil || f.Width != d.w || f.Height != d.h {
		f.Width, f.Height, f.Stride = d.w, d.h, d.w*4
		f.Pix = make([]byte, d.w*d.h*4)
	}
	f.DirtyValid, f.Dirty, f.Moves = false, nil, nil
	if d.scrolling {
		// Scroll the band below y=100 up by 8 pixels and report it as a
		// move, like Desktop Duplication would. Everything is marked
		// dirty (a valid superset), so the overlays drawn on top stay
		// correct.
		d.yoff += 8
		f.DirtyValid = true
		f.Dirty = []image.Rectangle{f.Bounds()}
		f.Moves = []rdp.Move{{Src: image.Pt(0, 108), Dst: image.Rect(0, 100, d.w, d.h-8)}}
	}
	for y := range d.h {
		row := f.Pix[y*f.Stride:]
		gy := y
		if y >= 100 {
			gy = 100 + (y-100+d.yoff)%(d.h-100)
		}
		for x := range d.w {
			p := row[x*4:]
			p[0] = byte(x * 255 / d.w)  // B
			p[1] = byte(gy * 255 / d.h) // G
			p[2] = byte(0x40 + gy%32*4) // R, striped so scrolling is visible
			p[3] = 0xFF
		}
	}
	d.photo(d.w-320, d.h-320, 256, 256)
	d.photo(0, d.h-100, 300, 100) // reaches the bottom edge
	d.fill(d.sqX-40, d.sqY-40, 80, 80, 0x20, 0x20, 0xF0)
	d.fill(d.mx-10, d.my, 21, 1, 0xFF, 0xFF, 0xFF)
	d.fill(d.mx, d.my-10, 1, 21, 0xFF, 0xFF, 0xFF)
	for i := range d.keys % 64 {
		d.fill(10+i*12, 10, 8, 20, 0xFF, 0xFF, 0x00)
	}
	return f, nil
}

func (d *Desktop) fill(x0, y0, w, h int, r, g, b byte) {
	f := &d.frame
	for y := max(y0, 0); y < min(y0+h, d.h); y++ {
		for x := max(x0, 0); x < min(x0+w, d.w); x++ {
			p := f.Pix[y*f.Stride+x*4:]
			p[0], p[1], p[2] = b, g, r
		}
	}
}

func (d *Desktop) Key(e rdp.KeyEvent) {
	d.Logf("synth: key %+v", e)
	if e.Down {
		d.mu.Lock()
		d.keys++
		n := d.keys
		d.mu.Unlock()
		// Pressing F5 acts like a local application copying text, to
		// exercise server-to-client clipboard sharing.
		if e.Scancode == 0x3F && !e.IsUnicode {
			SetLocalClipboard(fmt.Sprintf("hello from synth %d", n))
		}
		// F7 toggles scrolling, to exercise move rectangles.
		if e.Scancode == 0x41 && !e.IsUnicode {
			d.mu.Lock()
			d.scrolling = !d.scrolling
			d.mu.Unlock()
		}
		// F6 toggles the desktop size, to exercise reactivation.
		if e.Scancode == 0x40 && !e.IsUnicode {
			d.ToggleSize()
		}
	}
}

func (d *Desktop) Mouse(e rdp.MouseEvent) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !e.NoMove {
		d.mx, d.my = e.X, e.Y
	}
	if e.Button == rdp.ButtonLeft {
		d.down = e.Down
		if e.Down {
			d.sqX, d.sqY = e.X, e.Y
		}
	}
	if e.Button != rdp.ButtonNone || e.Wheel != 0 {
		d.Logf("synth: mouse %+v", e)
	}
}

func (d *Desktop) SyncToggles(flags uint32) { d.Logf("synth: sync toggles %#x", flags) }

func (d *Desktop) Close() error { return nil }

var (
	ringShape = makeRing()
	monoShape = makeMono()
)

// makeRing returns a 64x64 translucent orange ring cursor, large enough
// that its New Pointer update must be fragmented.
func makeRing() *rdp.PointerShape {
	const n = 64
	s := &rdp.PointerShape{ID: 1, Width: n, Height: n, HotX: n / 2, HotY: n / 2, BGRA: make([]byte, n*n*4)}
	for y := range n {
		for x := range n {
			dx, dy := x-n/2, y-n/2
			r2 := dx*dx + dy*dy
			if r2 > 20*20 && r2 < 28*28 {
				p := s.BGRA[(y*n+x)*4:]
				p[0], p[1], p[2], p[3] = 0x00, 0x80, 0xFF, 0xC0
			}
		}
	}
	return s
}

// makeMono returns a 16x16 monochrome cursor: an inverting box with a
// white border.
func makeMono() *rdp.PointerShape {
	const n = 16
	s := &rdp.PointerShape{ID: 2, Width: n, Height: n, And: make([]byte, n*n), Xor: make([]byte, n*n)}
	for y := range n {
		for x := range n {
			edge := x == 0 || y == 0 || x == n-1 || y == n-1
			if !edge {
				s.And[y*n+x] = 1 // invert inside
			}
			s.Xor[y*n+x] = 1
		}
	}
	return s
}

// Pointer implements rdp.PointerSource.
func (d *Desktop) Pointer() (rdp.PointerState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st := rdp.PointerState{Visible: true, X: d.mx, Y: d.my, Shape: ringShape}
	if d.down {
		st.Shape = monoShape
	}
	return st, nil
}

// clipboard is the synthetic desktop's in-memory clipboard.
var clipboard struct {
	sync.Mutex
	seq  uint32
	text string
	has  bool
}

// SetLocalClipboard sets the synthetic clipboard as if a local
// application had copied text.
func SetLocalClipboard(text string) {
	clipboard.Lock()
	defer clipboard.Unlock()
	clipboard.seq++
	clipboard.text, clipboard.has = text, true
}

func (d *Desktop) ClipboardSequence() uint32 {
	clipboard.Lock()
	defer clipboard.Unlock()
	return clipboard.seq
}

func (d *Desktop) ClipboardText() (string, bool) {
	clipboard.Lock()
	defer clipboard.Unlock()
	return clipboard.text, clipboard.has
}

func (d *Desktop) SetClipboardText(text string) (uint32, error) {
	clipboard.Lock()
	defer clipboard.Unlock()
	clipboard.seq++
	clipboard.text, clipboard.has = text, true
	d.Logf("synth: clipboard set to %q", text)
	return clipboard.seq, nil
}

// ToggleSize switches the desktop between 1280x800 and 1024x640.
func (d *Desktop) ToggleSize() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.w == 1280 {
		d.w, d.h = 1024, 640
	} else {
		d.w, d.h = 1280, 800
	}
	d.sqX, d.sqY = min(d.sqX, d.w-1), min(d.sqY, d.h-1)
}

// SetSize implements rdp.Resizer.
func (d *Desktop) SetSize(w, h int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.w, d.h = max(200, min(w, 4096))&^1, max(200, min(h, 4096))&^1
	d.sqX, d.sqY = min(d.sqX, d.w-1), min(d.sqY, d.h-1)
	d.Logf("synth: resized to %dx%d", d.w, d.h)
	return nil
}

// RestoreSize implements rdp.Resizer.
func (d *Desktop) RestoreSize() error { return d.SetSize(1280, 800) }

// photo draws a static photo-like patch (smooth waves plus fine noise)
// that the planar codec compresses poorly, to exercise RemoteFX.
func (d *Desktop) photo(x0, y0, w, h int) {
	f := &d.frame
	seed := uint32(12345)
	for y := max(y0, 0); y < min(y0+h, d.h); y++ {
		for x := max(x0, 0); x < min(x0+w, d.w); x++ {
			seed = seed*1664525 + 1013904223
			n := int(seed>>27) - 16
			fx, fy := float64(x-x0), float64(y-y0)
			v := 128 + 50*math.Sin(fx/9) + 40*math.Cos(fy/13) + 20*math.Sin((fx+fy)/5)
			p := f.Pix[y*f.Stride+x*4:]
			p[2] = clamp(int(v) + n)
			p[1] = clamp(int(v*0.85) + n)
			p[0] = clamp(int(255-v) + n)
		}
	}
}

func clamp(v int) byte { return byte(max(0, min(v, 255))) }

// ReadAudio implements rdp.AudioSource with a quiet 440 Hz tone,
// generated in real time.
func (d *Desktop) ReadAudio() ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	if d.audioAt.IsZero() {
		d.audioAt = now
		return nil, nil
	}
	n := int(now.Sub(d.audioAt).Seconds() * 48000)
	if n <= 0 {
		return nil, nil
	}
	d.audioAt = d.audioAt.Add(time.Duration(n) * time.Second / 48000)
	out := make([]byte, 0, n*4)
	for range n {
		v := int16(3000 * math.Sin(2*math.Pi*440*float64(d.audioPos)/48000))
		d.audioPos++
		out = binary.LittleEndian.AppendUint16(out, uint16(v))
		out = binary.LittleEndian.AppendUint16(out, uint16(v))
	}
	return out, nil
}
