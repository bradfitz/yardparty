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
	"errors"
	"image"
	"sync"
	"unsafe"

	"github.com/tailscale/winrdp/rdp"
)

var (
	startOnce sync.Once
	startErr  error
)

// Desktop is the macOS main display. Capture is shared by all Desktops
// in the process.
type Desktop struct {
	mu    sync.Mutex
	frame rdp.Frame
	rects []C.int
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
		}
	})
	if startErr != nil {
		return nil, startErr
	}
	return &Desktop{rects: make([]C.int, 4*256)}, nil
}

// Capture returns the latest screen contents and what changed.
func (d *Desktop) Capture() (*rdp.Frame, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for {
		var w, h, nrects C.int
		var cerr *C.char
		var dst *C.uint8_t
		if len(d.frame.Pix) > 0 {
			dst = (*C.uint8_t)(unsafe.Pointer(&d.frame.Pix[0]))
		}
		r := C.macdesk_frame(dst, C.int(len(d.frame.Pix)), &w, &h, &d.rects[0], C.int(len(d.rects)/4), &nrects, &cerr)
		switch r {
		case -1:
			err := errors.New("macdesk: capture stopped: " + C.GoString(cerr))
			C.free(unsafe.Pointer(cerr))
			return nil, err
		case 0:
			// No frame yet; return a blank one of the last known size.
			if d.frame.Pix == nil {
				d.frame = rdp.Frame{Width: 64, Height: 64, Stride: 256, Pix: make([]byte, 64*256)}
			}
			d.frame.DirtyValid, d.frame.Dirty = true, nil
			return &d.frame, nil
		case 2:
			d.frame = rdp.Frame{Width: int(w), Height: int(h), Stride: int(w) * 4, Pix: make([]byte, int(w)*int(h)*4)}
			continue
		}
		if int(w) != d.frame.Width || int(h) != d.frame.Height {
			// The display size changed; copy everything into a new frame.
			d.frame = rdp.Frame{Width: int(w), Height: int(h), Stride: int(w) * 4, Pix: make([]byte, int(w)*int(h)*4)}
			continue
		}
		if nrects < 0 {
			d.frame.DirtyValid, d.frame.Dirty = false, nil
		} else {
			d.frame.DirtyValid = true
			d.frame.Dirty = d.frame.Dirty[:0]
			for i := range int(nrects) {
				x, y, rw, rh := int(d.rects[i*4]), int(d.rects[i*4+1]), int(d.rects[i*4+2]), int(d.rects[i*4+3])
				d.frame.Dirty = append(d.frame.Dirty, image.Rect(x, y, x+rw, y+rh))
			}
		}
		return &d.frame, nil
	}
}

// Close releases the Desktop (capture keeps running for others).
func (d *Desktop) Close() error { return nil }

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
