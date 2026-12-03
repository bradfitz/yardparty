// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

// Package fbdesk implements rdp.Desktop for a Linux framebuffer device
// (/dev/fb0), with input injected through /dev/uinput. It suits
// framebuffer consoles and kiosk-style applications, such as on a
// Raspberry Pi. It needs read access to the framebuffer and write
// access to /dev/uinput (typically root).
package fbdesk

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"unsafe"

	"github.com/bradfitz/yardparty/evdev"
	"github.com/bradfitz/yardparty/rdp"
	"golang.org/x/sys/unix"
)

// Framebuffer ioctls and structures, from linux/fb.h.
const (
	fbioGetVScreenInfo = 0x4600
	fbioGetFScreenInfo = 0x4602
)

type fbBitfield struct {
	Offset, Length, MSBRight uint32
}

type fbVarScreenInfo struct {
	XRes, YRes               uint32
	XResVirtual, YResVirtual uint32
	XOffset, YOffset         uint32
	BitsPerPixel             uint32
	Grayscale                uint32
	Red, Green, Blue, Transp fbBitfield
	NonStd                   uint32
	Activate                 uint32
	Height, Width            uint32
	AccelFlags               uint32
	PixClock                 uint32
	LeftMargin, RightMargin  uint32
	UpperMargin, LowerMargin uint32
	HSyncLen, VSyncLen       uint32
	Sync, VMode, Rotate      uint32
	Colorspace               uint32
	Reserved                 [4]uint32
}

type fbFixScreenInfo struct {
	ID           [16]byte
	SMemStart    uintptr
	SMemLen      uint32
	Type         uint32
	TypeAux      uint32
	Visual       uint32
	XPanStep     uint16
	YPanStep     uint16
	YWrapStep    uint16
	LineLength   uint32
	MMIOStart    uintptr
	MMIOLen      uint32
	Accel        uint32
	Capabilities uint16
	Reserved     [2]uint16
}

// Desktop is a framebuffer desktop.
type Desktop struct {
	mu    sync.Mutex
	f     *os.File
	mem   []byte // mmapped framebuffer
	vinfo fbVarScreenInfo
	finfo fbFixScreenInfo
	frame rdp.Frame
	in    *uinput // nil if input injection is unavailable
}

// New opens the framebuffer device dev (such as "/dev/fb0") and, if
// possible, a uinput device for input.
func New(dev string) (*Desktop, error) {
	f, err := os.Open(dev)
	if err != nil {
		return nil, err
	}
	d := &Desktop{f: f}
	if err := ioctl(f.Fd(), fbioGetVScreenInfo, unsafe.Pointer(&d.vinfo)); err != nil {
		f.Close()
		return nil, fmt.Errorf("FBIOGET_VSCREENINFO: %w", err)
	}
	if err := ioctl(f.Fd(), fbioGetFScreenInfo, unsafe.Pointer(&d.finfo)); err != nil {
		f.Close()
		return nil, fmt.Errorf("FBIOGET_FSCREENINFO: %w", err)
	}
	bpp := d.vinfo.BitsPerPixel
	if bpp != 32 && bpp != 24 && bpp != 16 {
		f.Close()
		return nil, fmt.Errorf("unsupported framebuffer depth %d", bpp)
	}
	d.mem, err = unix.Mmap(int(f.Fd()), 0, int(d.finfo.SMemLen), unix.PROT_READ, unix.MAP_SHARED)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("mmap: %w", err)
	}
	w, h := int(d.vinfo.XRes), int(d.vinfo.YRes)
	d.frame = rdp.Frame{Width: w, Height: h, Stride: w * 4, Pix: make([]byte, w*h*4)}
	if in, err := newUinput(w, h); err == nil {
		d.in = in
	} else {
		fmt.Fprintf(os.Stderr, "fbdesk: input disabled: %v\n", err)
	}
	return d, nil
}

// Close releases the framebuffer and input devices.
func (d *Desktop) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.in != nil {
		d.in.close()
	}
	if d.mem != nil {
		unix.Munmap(d.mem)
		d.mem = nil
	}
	return d.f.Close()
}

// Capture copies the visible framebuffer, converting it to BGRX.
func (d *Desktop) Capture() (*rdp.Frame, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.mem == nil {
		return nil, errors.New("fbdesk: closed")
	}
	v := &d.vinfo
	stride := int(d.finfo.LineLength)
	bypp := int(v.BitsPerPixel / 8)
	f := &d.frame
	xo, yo := int(v.XOffset), int(v.YOffset)
	for y := range f.Height {
		srcRow := d.mem[(y+yo)*stride+xo*bypp:]
		dst := f.Pix[y*f.Stride : (y+1)*f.Stride]
		switch {
		case bypp == 4 && v.Red.Offset == 16 && v.Green.Offset == 8 && v.Blue.Offset == 0:
			// XRGB8888 is already BGRX in memory.
			copy(dst, srcRow[:f.Width*4])
		default:
			for x := range f.Width {
				var px uint32
				switch bypp {
				case 4:
					px = uint32(srcRow[x*4]) | uint32(srcRow[x*4+1])<<8 | uint32(srcRow[x*4+2])<<16 | uint32(srcRow[x*4+3])<<24
				case 3:
					px = uint32(srcRow[x*3]) | uint32(srcRow[x*3+1])<<8 | uint32(srcRow[x*3+2])<<16
				case 2:
					px = uint32(srcRow[x*2]) | uint32(srcRow[x*2+1])<<8
				}
				dst[x*4+0] = channel(px, v.Blue)
				dst[x*4+1] = channel(px, v.Green)
				dst[x*4+2] = channel(px, v.Red)
				dst[x*4+3] = 0xFF
			}
		}
	}
	return f, nil
}

// channel extracts and scales a color component to 8 bits.
func channel(px uint32, b fbBitfield) byte {
	if b.Length == 0 {
		return 0
	}
	v := (px >> b.Offset) & (1<<b.Length - 1)
	if b.Length >= 8 {
		return byte(v >> (b.Length - 8))
	}
	if b.Length < 4 {
		return byte(v << (8 - b.Length))
	}
	// Scale up, replicating high bits into the low ones.
	return byte(v<<(8-b.Length) | v>>(2*b.Length-8))
}

// Key injects a keyboard event.
func (d *Desktop) Key(e rdp.KeyEvent) {
	if d.in == nil || e.IsUnicode {
		return
	}
	if code := evdev.KeyCode(e.Scancode, e.Extended); code != 0 {
		d.in.key(code, e.Down)
	}
}

// Mouse injects a pointer event.
func (d *Desktop) Mouse(e rdp.MouseEvent) {
	if d.in == nil {
		return
	}
	d.in.mouse(e)
}

// SyncToggles is a no-op; the framebuffer console's lock state isn't
// tracked.
func (d *Desktop) SyncToggles(flags uint32) {}

func ioctl(fd uintptr, req uintptr, arg unsafe.Pointer) error {
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, fd, req, uintptr(arg)); errno != 0 {
		return errno
	}
	return nil
}

// ioctlInt is ioctl for requests whose argument is an integer.
func ioctlInt(fd, req, arg uintptr) error {
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, fd, req, arg); errno != 0 {
		return errno
	}
	return nil
}
