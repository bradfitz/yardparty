// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build windows

// Package windesk implements rdp.Desktop for the interactive Windows
// desktop using GDI screen capture and SendInput.
package windesk

import (
	"errors"
	"fmt"
	"sync"
	"unsafe"

	"github.com/bradfitz/yardparty/rdp"
	"golang.org/x/sys/windows"
)

var (
	user32 = windows.NewLazySystemDLL("user32.dll")
	gdi32  = windows.NewLazySystemDLL("gdi32.dll")

	procGetDC                         = user32.NewProc("GetDC")
	procReleaseDC                     = user32.NewProc("ReleaseDC")
	procGetSystemMetrics              = user32.NewProc("GetSystemMetrics")
	procSendInput                     = user32.NewProc("SendInput")
	procSetProcessDpiAwarenessContext = user32.NewProc("SetProcessDpiAwarenessContext")
	procGetCursorInfo                 = user32.NewProc("GetCursorInfo")
	procDrawIconEx                    = user32.NewProc("DrawIconEx")
	procGetIconInfo                   = user32.NewProc("GetIconInfo")
	procGetKeyState                   = user32.NewProc("GetKeyState")

	procCreateCompatibleDC = gdi32.NewProc("CreateCompatibleDC")
	procCreateDIBSection   = gdi32.NewProc("CreateDIBSection")
	procSelectObject       = gdi32.NewProc("SelectObject")
	procBitBlt             = gdi32.NewProc("BitBlt")
	procDeleteDC           = gdi32.NewProc("DeleteDC")
	procDeleteObject       = gdi32.NewProc("DeleteObject")
	procGdiFlush           = gdi32.NewProc("GdiFlush")
)

const (
	smCXScreen = 0
	smCYScreen = 1

	srccopy    = 0x00CC0020
	captureblt = 0x40000000

	dpiAwarenessContextPerMonitorAwareV2 = ^uintptr(3) // (DPI_AWARENESS_CONTEXT)-4
)

var dpiOnce sync.Once

// setDPIAware makes the process per-monitor DPI aware so that GDI capture
// and input coordinates use physical pixels.
func setDPIAware() {
	dpiOnce.Do(func() {
		procSetProcessDpiAwarenessContext.Call(dpiAwarenessContextPerMonitorAwareV2)
	})
}

// Desktop captures and controls the primary display of the current
// interactive session.
type Desktop struct {
	t *deskThread // runs all Win32 calls; the fields below are owned by it

	gdiDesktop string  // name of the desktop the GDI state below belongs to
	screen     uintptr // screen DC
	memDC      uintptr
	bmp        uintptr
	bits       unsafe.Pointer
	w, h       int
	frame      rdp.Frame

	// DrawCursor controls whether the mouse cursor is drawn into captured
	// frames. It is off by default because the RDP server sends the
	// cursor shape to clients (see Pointer).
	DrawCursor bool

	lastCursor uintptr
	lastShape  *rdp.PointerShape

	audioOnce sync.Once
	ac        *audioCapture

	// Desktop Duplication, run on its own thread; nil if UseGDI.
	dx      *dxgiCapturer
	dxGen   int       // capturer generation dxFrame reflects
	dxFrame rdp.Frame // last snapshot from dx
}

// UseGDI forces GDI capture instead of Desktop Duplication.
var UseGDI bool

// New returns a Desktop for the primary display.
func New() (*Desktop, error) {
	setDPIAware()
	d := &Desktop{t: newDeskThread()}
	if !UseGDI {
		d.dx = newDXGICapturer()
	}
	var err error
	d.t.do(func() {
		d.t.follow()
		err = d.setup()
	})
	if err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

type bitmapInfoHeader struct {
	Size          uint32
	Width         int32
	Height        int32
	Planes        uint16
	BitCount      uint16
	Compression   uint32
	SizeImage     uint32
	XPelsPerMeter int32
	YPelsPerMeter int32
	ClrUsed       uint32
	ClrImportant  uint32
}

func (d *Desktop) setup() error {
	w, _, _ := procGetSystemMetrics.Call(smCXScreen)
	h, _, _ := procGetSystemMetrics.Call(smCYScreen)
	if w == 0 || h == 0 {
		return errors.New("windesk: no screen")
	}
	d.w, d.h = int(w), int(h)
	d.gdiDesktop = d.t.curName
	d.screen, _, _ = procGetDC.Call(0)
	if d.screen == 0 {
		return errors.New("windesk: GetDC failed")
	}
	d.memDC, _, _ = procCreateCompatibleDC.Call(d.screen)
	if d.memDC == 0 {
		return errors.New("windesk: CreateCompatibleDC failed")
	}
	bi := bitmapInfoHeader{
		Size:     uint32(unsafe.Sizeof(bitmapInfoHeader{})),
		Width:    int32(d.w),
		Height:   -int32(d.h), // top-down
		Planes:   1,
		BitCount: 32,
	}
	// BITMAPINFO is the header followed by a color table, which is empty
	// for 32bpp BI_RGB.
	var biFull struct {
		hdr    bitmapInfoHeader
		colors [1]uint32
	}
	biFull.hdr = bi
	d.bmp, _, _ = procCreateDIBSection.Call(d.memDC, uintptr(unsafe.Pointer(&biFull)), 0, uintptr(unsafe.Pointer(&d.bits)), 0, 0)
	if d.bmp == 0 || d.bits == nil {
		return errors.New("windesk: CreateDIBSection failed")
	}
	procSelectObject.Call(d.memDC, d.bmp)
	d.frame = rdp.Frame{
		Width:  d.w,
		Height: d.h,
		Stride: d.w * 4,
		Pix:    unsafe.Slice((*byte)(d.bits), d.w*d.h*4),
	}
	return nil
}

func (d *Desktop) teardown() {
	if d.bmp != 0 {
		procDeleteObject.Call(d.bmp)
		d.bmp, d.bits = 0, nil
	}
	if d.memDC != 0 {
		procDeleteDC.Call(d.memDC)
		d.memDC = 0
	}
	if d.screen != 0 {
		procReleaseDC.Call(0, d.screen)
		d.screen = 0
	}
	d.frame = rdp.Frame{}
}

// Close releases GDI resources.
func (d *Desktop) Close() error {
	d.t.do(d.teardown)
	if d.dx != nil {
		d.dx.close()
	}
	if d.ac != nil {
		close(d.ac.stop)
	}
	d.t.stop()
	return nil
}

// Capture grabs the current screen contents.
func (d *Desktop) Capture() (f *rdp.Frame, err error) {
	d.t.do(func() { f, err = d.capture() })
	return f, err
}

func (d *Desktop) capture() (*rdp.Frame, error) {
	d.t.follow()
	if f := d.captureDXGI(); f != nil {
		return f, nil
	}
	w, _, _ := procGetSystemMetrics.Call(smCXScreen)
	h, _, _ := procGetSystemMetrics.Call(smCYScreen)
	if d.gdiDesktop != d.t.curName || int(w) != d.w || int(h) != d.h {
		d.teardown()
		if err := d.setup(); err != nil {
			return nil, err
		}
	}
	r, _, err := procBitBlt.Call(d.memDC, 0, 0, uintptr(d.w), uintptr(d.h), d.screen, 0, 0, srccopy|captureblt)
	if r == 0 {
		// BitBlt fails while the secure desktop (UAC, lock screen) is
		// active. Keep showing the last frame.
		_ = err
	}
	if d.DrawCursor {
		d.drawCursor()
	}
	procGdiFlush.Call()
	d.frame.DirtyValid = false
	// GDI leaves the X byte as zero; set it so the frame is opaque.
	pix := d.frame.Pix
	for i := 3; i < len(pix); i += 4 {
		pix[i] = 0xFF
	}
	return &d.frame, nil
}

type point struct{ X, Y int32 }

type cursorInfo struct {
	Size   uint32
	Flags  uint32
	Cursor uintptr
	Pos    point
}

type iconInfo struct {
	Icon     int32
	XHotspot uint32
	YHotspot uint32
	Mask     uintptr
	Color    uintptr
}

func (d *Desktop) drawCursor() {
	ci := cursorInfo{Size: uint32(unsafe.Sizeof(cursorInfo{}))}
	if r, _, _ := procGetCursorInfo.Call(uintptr(unsafe.Pointer(&ci))); r == 0 {
		return
	}
	const cursorShowing = 1
	if ci.Flags&cursorShowing == 0 || ci.Cursor == 0 {
		return
	}
	var ii iconInfo
	if r, _, _ := procGetIconInfo.Call(ci.Cursor, uintptr(unsafe.Pointer(&ii))); r == 0 {
		return
	}
	if ii.Mask != 0 {
		procDeleteObject.Call(ii.Mask)
	}
	if ii.Color != 0 {
		procDeleteObject.Call(ii.Color)
	}
	x := int(ci.Pos.X) - int(ii.XHotspot)
	y := int(ci.Pos.Y) - int(ii.YHotspot)
	const diNormal = 3
	procDrawIconEx.Call(d.memDC, uintptr(x), uintptr(y), ci.Cursor, 0, 0, 0, 0, diNormal)
}

// INPUT structures for SendInput.
type mouseInput struct {
	Dx, Dy    int32
	MouseData uint32
	Flags     uint32
	Time      uint32
	ExtraInfo uintptr
}

type keybdInput struct {
	Vk        uint16
	Scan      uint16
	Flags     uint32
	Time      uint32
	ExtraInfo uintptr
}

type input struct {
	Type uint32
	mi   mouseInput // union; largest member
}

const (
	inputMouse    = 0
	inputKeyboard = 1

	keyeventfExtendedKey = 0x0001
	keyeventfKeyUp       = 0x0002
	keyeventfUnicode     = 0x0004
	keyeventfScancode    = 0x0008

	mouseeventfMove       = 0x0001
	mouseeventfLeftDown   = 0x0002
	mouseeventfLeftUp     = 0x0004
	mouseeventfRightDown  = 0x0008
	mouseeventfRightUp    = 0x0010
	mouseeventfMiddleDown = 0x0020
	mouseeventfMiddleUp   = 0x0040
	mouseeventfXDown      = 0x0080
	mouseeventfXUp        = 0x0100
	mouseeventfWheel      = 0x0800
	mouseeventfHWheel     = 0x1000
	mouseeventfAbsolute   = 0x8000

	vkPause = 0x13
)

func sendInputs(in []input) error {
	if len(in) == 0 {
		return nil
	}
	n, _, err := procSendInput.Call(uintptr(len(in)), uintptr(unsafe.Pointer(&in[0])), unsafe.Sizeof(in[0]))
	if int(n) != len(in) {
		return fmt.Errorf("SendInput: %v", err)
	}
	return nil
}

func keyInput(k keybdInput) input {
	var in input
	in.Type = inputKeyboard
	*(*keybdInput)(unsafe.Pointer(&in.mi)) = k
	return in
}

// Key injects a keyboard event.
func (d *Desktop) Key(e rdp.KeyEvent) {
	d.t.do(func() { d.key(e) })
}

func (d *Desktop) key(e rdp.KeyEvent) {
	d.t.follow()
	var k keybdInput
	switch {
	case e.IsUnicode:
		k.Scan = e.Unicode
		k.Flags = keyeventfUnicode
	case e.Extended1 && e.Scancode == 0x1D:
		// Pause arrives as E1 1D (followed by 45, which RDP clients
		// omit); SendInput cannot express E1 scancodes, so use the
		// virtual key.
		k.Vk = vkPause
	default:
		k.Scan = uint16(e.Scancode)
		k.Flags = keyeventfScancode
		if e.Extended {
			k.Flags |= keyeventfExtendedKey
		}
	}
	if !e.Down {
		k.Flags |= keyeventfKeyUp
	}
	sendInputs([]input{keyInput(k)})
}

// Mouse injects a mouse event.
func (d *Desktop) Mouse(e rdp.MouseEvent) {
	d.t.do(func() { d.mouse(e) })
}

func (d *Desktop) mouse(e rdp.MouseEvent) {
	d.t.follow()
	w, h := d.w, d.h
	var mi mouseInput
	if !e.NoMove && w > 1 && h > 1 {
		mi.Flags = mouseeventfMove | mouseeventfAbsolute
		mi.Dx = int32((e.X*65535 + (w-1)/2) / (w - 1))
		mi.Dy = int32((e.Y*65535 + (h-1)/2) / (h - 1))
	}
	switch e.Button {
	case rdp.ButtonLeft:
		mi.Flags |= pick(e.Down, mouseeventfLeftDown, mouseeventfLeftUp)
	case rdp.ButtonRight:
		mi.Flags |= pick(e.Down, mouseeventfRightDown, mouseeventfRightUp)
	case rdp.ButtonMiddle:
		mi.Flags |= pick(e.Down, mouseeventfMiddleDown, mouseeventfMiddleUp)
	case rdp.ButtonX1:
		mi.Flags |= pick(e.Down, mouseeventfXDown, mouseeventfXUp)
		mi.MouseData = 1
	case rdp.ButtonX2:
		mi.Flags |= pick(e.Down, mouseeventfXDown, mouseeventfXUp)
		mi.MouseData = 2
	}
	switch {
	case e.Wheel != 0:
		mi.Flags |= mouseeventfWheel
		mi.MouseData = uint32(int32(e.Wheel))
	case e.HWheel != 0:
		mi.Flags |= mouseeventfHWheel
		mi.MouseData = uint32(int32(e.HWheel))
	}
	if mi.Flags == 0 {
		return
	}
	sendInputs([]input{{Type: inputMouse, mi: mi}})
}

func pick(c bool, a, b uint32) uint32 {
	if c {
		return a
	}
	return b
}

// SyncToggles aligns the lock key states with the client's.
func (d *Desktop) SyncToggles(flags uint32) {
	d.t.do(func() { d.syncToggles(flags) })
}

func (d *Desktop) syncToggles(flags uint32) {
	type lock struct {
		flag uint32
		vk   uint16
	}
	for _, l := range []lock{
		{rdp.ToggleCapsLock, 0x14},
		{rdp.ToggleNumLock, 0x90},
		{rdp.ToggleScrollLock, 0x91},
	} {
		st, _, _ := procGetKeyState.Call(uintptr(l.vk))
		on := st&1 != 0
		want := flags&l.flag != 0
		if on != want {
			sendInputs([]input{
				keyInput(keybdInput{Vk: l.vk}),
				keyInput(keybdInput{Vk: l.vk, Flags: keyeventfKeyUp}),
			})
		}
	}
}

// captureDXGI returns the latest Desktop Duplication frame, or nil if
// duplication isn't running, in which case the caller falls back to GDI.
func (d *Desktop) captureDXGI() *rdp.Frame {
	if d.dx == nil || !d.dx.snapshot(&d.dxFrame, &d.dxGen) {
		return nil
	}
	d.w, d.h = d.dxFrame.Width, d.dxFrame.Height // for input coordinate scaling
	return &d.dxFrame
}
