// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build darwin && cgo

// Package macdesk implements rdp.Desktop for macOS: ScreenCaptureKit
// screen capture, CGEvent input and NSPasteboard clipboard sharing. The
// process needs the Screen Recording and Accessibility permissions.
package macdesk

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework ScreenCaptureKit -framework CoreGraphics -framework CoreMedia -framework CoreVideo -framework AppKit -framework ApplicationServices
#include <stdlib.h>
#include "macdesk.h"
*/
import "C"

import (
	"bytes"
	"errors"
	"fmt"
	"hash/fnv"
	"image"
	"sync"
	"time"
	"unsafe"

	"github.com/bradfitz/yardparty/fanout"
	"github.com/bradfitz/yardparty/rdp"
)

var (
	startOnce sync.Once
	startErr  error
)

// shared is the process-wide capture state. ScreenCaptureKit reports
// dirty regions relative to the previous copy, so screen changes (and
// audio) are fanned out to each Desktop (one per RDP connection).
var shared struct {
	screen *fanout.Screen

	mu    sync.Mutex // guards pulling from C and the fields below
	rects []C.int
	abuf  []byte // scratch buffer for audio from C
	views map[*Desktop]bool
}

// maxViewAudio is the most audio, in bytes, buffered for a view that
// isn't reading it (one second).
const maxViewAudio = 48000 * 4

// Desktop is the macOS main display.
type Desktop struct {
	view *fanout.View

	mu    sync.Mutex // serializes Capture
	blank rdp.Frame  // returned until the first frame arrives

	cmu   sync.Mutex        // guards cbuf and shape
	cbuf  []byte            // cursor rendering buffer
	shape *rdp.PointerShape // last cursor shape

	audio []byte // captured audio not yet read by this view; guarded by shared.mu
}

// Permissions reports whether the process has the Screen Recording and
// Accessibility (input) permissions.
func Permissions() (screen, accessibility bool) {
	var s, a C.int
	C.macdesk_has_permissions(&s, &a)
	return s != 0, a != 0
}

// New starts screen capture (once per process) and returns a Desktop.
func New() (*Desktop, error) {
	startOnce.Do(func() {
		if e := C.macdesk_start(30); e != nil {
			startErr = errors.New("macdesk: " + C.GoString(e))
			C.free(unsafe.Pointer(e))
			return
		}
		shared.screen = fanout.NewScreen()
		shared.rects = make([]C.int, 4*256)
		shared.abuf = make([]byte, maxViewAudio)
		shared.views = map[*Desktop]bool{}
	})
	if startErr != nil {
		return nil, startErr
	}
	d := &Desktop{view: shared.screen.NewView()}
	shared.mu.Lock()
	shared.views[d] = true
	shared.mu.Unlock()
	return d, nil
}

// pull copies the newest captured frame into the shared screen.
func pull() error {
	shared.mu.Lock()
	defer shared.mu.Unlock()
	var err error
	shared.screen.Update(func(f *rdp.Frame) (dirty []image.Rectangle, all bool) {
		for {
			var w, h, nrects C.int
			var cerr *C.char
			var dst *C.uint8_t
			if len(f.Pix) > 0 {
				dst = (*C.uint8_t)(unsafe.Pointer(&f.Pix[0]))
			}
			r := C.macdesk_frame(dst, C.int(len(f.Pix)), &w, &h, &shared.rects[0], C.int(len(shared.rects)/4), &nrects, &cerr)
			switch r {
			case -1:
				err = errors.New("macdesk: capture stopped: " + C.GoString(cerr))
				C.free(unsafe.Pointer(cerr))
				return nil, false
			case 0:
				return nil, false // nothing new
			case 2:
				*f = rdp.Frame{Width: int(w), Height: int(h), Stride: int(w) * 4, Pix: make([]byte, int(w)*int(h)*4)}
				continue
			}
			if int(w) != f.Width || int(h) != f.Height {
				// The display size changed; copy everything into a new frame.
				*f = rdp.Frame{Width: int(w), Height: int(h), Stride: int(w) * 4, Pix: make([]byte, int(w)*int(h)*4)}
				continue
			}
			if nrects < 0 {
				return nil, true
			}
			for i := range int(nrects) {
				x, y, rw, rh := int(shared.rects[i*4]), int(shared.rects[i*4+1]), int(shared.rects[i*4+2]), int(shared.rects[i*4+3])
				dirty = append(dirty, image.Rect(x, y, x+rw, y+rh))
			}
			return dirty, false
		}
	})
	return err
}

// Capture returns the latest screen contents and what changed since
// this Desktop's previous Capture.
func (d *Desktop) Capture() (*rdp.Frame, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := pull(); err != nil {
		return nil, err
	}
	f := d.view.Capture()
	// ScreenCaptureKit takes a moment to deliver its first frame.
	for deadline := time.Now().Add(3 * time.Second); f == nil && time.Now().Before(deadline); f = d.view.Capture() {
		time.Sleep(20 * time.Millisecond)
		if err := pull(); err != nil {
			return nil, err
		}
	}
	if f == nil {
		// Still nothing; return a blank frame.
		if d.blank.Pix == nil {
			d.blank = rdp.Frame{Width: 64, Height: 64, Stride: 256, Pix: make([]byte, 64*256)}
		}
		d.blank.DirtyValid, d.blank.Dirty = true, nil
		return &d.blank, nil
	}
	return f, nil
}

// ReadAudio implements rdp.AudioSource.
func (d *Desktop) ReadAudio() ([]byte, error) {
	shared.mu.Lock()
	defer shared.mu.Unlock()
	if n := int(C.macdesk_audio((*C.uint8_t)(unsafe.Pointer(&shared.abuf[0])), C.int(len(shared.abuf)))); n > 0 {
		for v := range shared.views {
			v.audio = append(v.audio, shared.abuf[:n]...)
			if over := len(v.audio) - maxViewAudio; over > 0 {
				over = (over + 3) &^ 3 // keep whole sample frames
				v.audio = append(v.audio[:0], v.audio[over:]...)
			}
		}
	}
	if len(d.audio) == 0 {
		return nil, nil
	}
	out := bytes.Clone(d.audio)
	d.audio = d.audio[:0]
	return out, nil
}

// Close releases the Desktop (capture keeps running for others).
func (d *Desktop) Close() error {
	d.view.Close()
	shared.mu.Lock()
	delete(shared.views, d)
	shared.mu.Unlock()
	return nil
}

// Key injects a keyboard event.
func (d *Desktop) Key(e rdp.KeyEvent) {
	if e.IsUnicode {
		C.macdesk_unicode(C.uint16_t(e.Unicode), boolInt(e.Down))
		return
	}
	if kc, ok := macKeyCode(e.Scancode, e.Extended); ok {
		C.macdesk_key(C.int(kc), boolInt(e.Down))
	}
}

// Mouse injects a pointer event.
func (d *Desktop) Mouse(e rdp.MouseEvent) {
	C.macdesk_mouse(C.double(e.X), C.double(e.Y), boolInt(!e.NoMove), C.int(e.Button), boolInt(e.Down), C.int(e.Wheel), C.int(e.HWheel))
}

// Pointer implements rdp.PointerSource.
func (d *Desktop) Pointer() (rdp.PointerState, error) {
	d.cmu.Lock()
	defer d.cmu.Unlock()
	for {
		var w, h, hx, hy C.int
		var x, y C.double
		var buf *C.uint8_t
		if len(d.cbuf) > 0 {
			buf = (*C.uint8_t)(unsafe.Pointer(&d.cbuf[0]))
		}
		r := C.macdesk_cursor(buf, C.int(len(d.cbuf)), &w, &h, &hx, &hy, &x, &y)
		st := rdp.PointerState{Visible: true, X: int(x), Y: int(y)}
		switch r {
		case 0:
			return st, nil
		case 2:
			d.cbuf = make([]byte, int(w)*int(h)*4)
			continue
		}
		pix := d.cbuf[:int(w)*int(h)*4]
		hash := fnv.New64a()
		hash.Write(pix)
		fmt.Fprint(hash, w, h, hx, hy)
		id := hash.Sum64()
		if d.shape == nil || d.shape.ID != id {
			d.shape = &rdp.PointerShape{
				ID:    id,
				Width: int(w), Height: int(h),
				HotX: int(hx), HotY: int(hy),
				BGRA: bytes.Clone(pix),
			}
		}
		st.Shape = d.shape
		return st, nil
	}
}

// SyncToggles is a no-op on macOS.
func (d *Desktop) SyncToggles(flags uint32) {}

// ClipboardSequence implements rdp.Clipboard.
func (d *Desktop) ClipboardSequence() uint32 { return uint32(C.macdesk_clip_seq()) }

// ClipboardText implements rdp.Clipboard.
func (d *Desktop) ClipboardText() (string, bool) {
	s := C.macdesk_clip_text()
	if s == nil {
		return "", false
	}
	defer C.free(unsafe.Pointer(s))
	return C.GoString(s), true
}

// SetClipboardText implements rdp.Clipboard.
func (d *Desktop) SetClipboardText(text string) (uint32, error) {
	cs := C.CString(text)
	defer C.free(unsafe.Pointer(cs))
	return uint32(C.macdesk_clip_set(cs)), nil
}

func boolInt(b bool) C.int {
	if b {
		return 1
	}
	return 0
}
