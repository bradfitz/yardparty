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

	"github.com/tailscale/winrdp/rdp"
)

var (
	startOnce sync.Once
	startErr  error
)

// shared is the process-wide capture state. ScreenCaptureKit reports
// dirty regions relative to the previous copy, so they're accumulated
// per Desktop (one per RDP connection).
var shared struct {
	mu    sync.Mutex
	frame rdp.Frame // latest screen contents; Pix is nil until the first frame
	rects []C.int
	abuf  []byte // scratch buffer for audio from C
	views map[*Desktop]bool
}

// maxViewAudio is the most audio, in bytes, buffered for a view that
// isn't reading it (one second).
const maxViewAudio = 48000 * 4

// maxViewDirty is the number of accumulated dirty regions beyond which
// a Desktop just copies the whole frame.
const maxViewDirty = 512

// Desktop is the macOS main display.
type Desktop struct {
	mu    sync.Mutex // serializes Capture
	frame rdp.Frame  // this view's copy of the screen

	cmu   sync.Mutex        // guards cbuf and shape
	cbuf  []byte            // cursor rendering buffer
	shape *rdp.PointerShape // last cursor shape

	// Guarded by shared.mu.
	dirty []image.Rectangle // changed since this view's last Capture
	all   bool              // whole frame changed
	audio []byte            // captured audio not yet read by this view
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
		shared.rects = make([]C.int, 4*256)
		shared.abuf = make([]byte, maxViewAudio)
		shared.views = map[*Desktop]bool{}
	})
	if startErr != nil {
		return nil, startErr
	}
	d := &Desktop{all: true}
	shared.mu.Lock()
	shared.views[d] = true
	shared.mu.Unlock()
	return d, nil
}

// pull copies the newest captured frame into shared.frame and records
// what changed in every view. shared.mu must be held.
func pull() error {
	f := &shared.frame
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
			err := errors.New("macdesk: capture stopped: " + C.GoString(cerr))
			C.free(unsafe.Pointer(cerr))
			return err
		case 0:
			return nil // nothing new
		case 2:
			*f = rdp.Frame{Width: int(w), Height: int(h), Stride: int(w) * 4, Pix: make([]byte, int(w)*int(h)*4)}
			continue
		}
		if int(w) != f.Width || int(h) != f.Height {
			// The display size changed; copy everything into a new frame.
			*f = rdp.Frame{Width: int(w), Height: int(h), Stride: int(w) * 4, Pix: make([]byte, int(w)*int(h)*4)}
			continue
		}
		for v := range shared.views {
			if nrects < 0 || v.all || len(v.dirty)+int(nrects) > maxViewDirty {
				v.all, v.dirty = true, v.dirty[:0]
				continue
			}
			for i := range int(nrects) {
				x, y, rw, rh := int(shared.rects[i*4]), int(shared.rects[i*4+1]), int(shared.rects[i*4+2]), int(shared.rects[i*4+3])
				v.dirty = append(v.dirty, image.Rect(x, y, x+rw, y+rh))
			}
		}
		return nil
	}
}

// Capture returns the latest screen contents and what changed since
// this Desktop's previous Capture.
func (d *Desktop) Capture() (*rdp.Frame, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	shared.mu.Lock()
	defer shared.mu.Unlock()
	if err := pull(); err != nil {
		return nil, err
	}
	// ScreenCaptureKit takes a moment to deliver its first frame.
	for deadline := time.Now().Add(3 * time.Second); shared.frame.Pix == nil && time.Now().Before(deadline); {
		shared.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		shared.mu.Lock()
		if err := pull(); err != nil {
			return nil, err
		}
	}
	src := &shared.frame
	if src.Pix == nil {
		// Still nothing; return a blank frame.
		if d.frame.Pix == nil {
			d.frame = rdp.Frame{Width: 64, Height: 64, Stride: 256, Pix: make([]byte, 64*256)}
		}
		d.frame.DirtyValid, d.frame.Dirty = true, nil
		return &d.frame, nil
	}
	f := &d.frame
	if f.Width != src.Width || f.Height != src.Height {
		*f = rdp.Frame{Width: src.Width, Height: src.Height, Stride: src.Stride, Pix: make([]byte, len(src.Pix))}
		d.all = true
	}
	if d.all {
		copy(f.Pix, src.Pix)
		f.DirtyValid, f.Dirty = false, nil
	} else {
		for _, r := range d.dirty {
			for y := r.Min.Y; y < r.Max.Y; y++ {
				o := y*f.Stride + r.Min.X*4
				copy(f.Pix[o:o+r.Dx()*4], src.Pix[o:])
			}
		}
		f.DirtyValid = true
		f.Dirty = append(f.Dirty[:0], d.dirty...)
	}
	d.all, d.dirty = false, d.dirty[:0]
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
