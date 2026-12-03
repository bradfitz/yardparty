// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build windows

package windesk

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Clipboard access needs a window to own the clipboard while setting it,
// and Windows sends messages (WM_DESTROYCLIPBOARD and friends) to the
// owner's thread synchronously, so that thread must keep pumping messages
// or other applications' clipboard calls would stall. All clipboard work
// therefore runs on one dedicated, OS-locked thread with a message-only
// window.

var (
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procOpenClipboard              = user32.NewProc("OpenClipboard")
	procCloseClipboard             = user32.NewProc("CloseClipboard")
	procEmptyClipboard             = user32.NewProc("EmptyClipboard")
	procGetClipboardData           = user32.NewProc("GetClipboardData")
	procSetClipboardData           = user32.NewProc("SetClipboardData")
	procGetClipboardSequenceNumber = user32.NewProc("GetClipboardSequenceNumber")
	procIsClipboardFormatAvailable = user32.NewProc("IsClipboardFormatAvailable")
	procCreateWindowExW            = user32.NewProc("CreateWindowExW")
	procPeekMessageW               = user32.NewProc("PeekMessageW")
	procTranslateMessage           = user32.NewProc("TranslateMessage")
	procDispatchMessageW           = user32.NewProc("DispatchMessageW")
	procMsgWaitForMultipleObjects  = user32.NewProc("MsgWaitForMultipleObjects")

	procGlobalAlloc  = kernel32.NewProc("GlobalAlloc")
	procGlobalFree   = kernel32.NewProc("GlobalFree")
	procGlobalLock   = kernel32.NewProc("GlobalLock")
	procGlobalUnlock = kernel32.NewProc("GlobalUnlock")
	procGlobalSize   = kernel32.NewProc("GlobalSize")
)

const (
	cfUnicodeText = 13
	gmemMoveable  = 0x0002
	hwndMessage   = ^uintptr(2) // (HWND)-3
	pmRemove      = 0x0001
	qsAllInput    = 0x04FF
	infinite      = 0xFFFFFFFF
)

type msgT struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      point
	private uint32
}

type clipService struct {
	reqs  chan func()
	event windows.Handle
	hwnd  uintptr
	err   error
}

var (
	clipOnce sync.Once
	clipSvc  *clipService
)

// clip returns the process-wide clipboard service, starting it on first
// use.
func clip() (*clipService, error) {
	clipOnce.Do(func() {
		s := &clipService{reqs: make(chan func(), 16)}
		ready := make(chan struct{})
		go s.loop(ready)
		<-ready
		clipSvc = s
	})
	return clipSvc, clipSvc.err
}

func (s *clipService) loop(ready chan struct{}) {
	runtime.LockOSThread() // forever: the window belongs to this thread
	ev, err := windows.CreateEvent(nil, 0, 0, nil)
	if err != nil {
		s.err = err
		close(ready)
		return
	}
	s.event = ev
	cls, _ := windows.UTF16PtrFromString("STATIC")
	s.hwnd, _, err = procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(cls)), 0, 0, 0, 0, 0, 0, hwndMessage, 0, 0, 0)
	if s.hwnd == 0 {
		s.err = fmt.Errorf("CreateWindowEx: %w", err)
		close(ready)
		return
	}
	close(ready)
	var m msgT
	for {
		procMsgWaitForMultipleObjects.Call(1, uintptr(unsafe.Pointer(&s.event)), 0, infinite, qsAllInput)
		for {
			r, _, _ := procPeekMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0, pmRemove)
			if r == 0 {
				break
			}
			procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
			procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
		}
		for {
			select {
			case f := <-s.reqs:
				f()
				continue
			default:
			}
			break
		}
	}
}

// do runs f on the clipboard thread and waits for it.
func (s *clipService) do(f func()) {
	done := make(chan struct{})
	s.reqs <- func() { f(); close(done) }
	windows.SetEvent(s.event)
	<-done
}

// open opens the clipboard, retrying briefly since other applications
// may hold it open.
func (s *clipService) open() error {
	var err error
	for range 10 {
		var r uintptr
		r, _, err = procOpenClipboard.Call(s.hwnd)
		if r != 0 {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return fmt.Errorf("OpenClipboard: %w", err)
}

// ClipboardSequence implements rdp.Clipboard.
func (d *Desktop) ClipboardSequence() uint32 {
	r, _, _ := procGetClipboardSequenceNumber.Call()
	return uint32(r)
}

// ClipboardText implements rdp.Clipboard.
func (d *Desktop) ClipboardText() (text string, ok bool) {
	s, err := clip()
	if err != nil {
		return "", false
	}
	s.do(func() {
		if r, _, _ := procIsClipboardFormatAvailable.Call(cfUnicodeText); r == 0 {
			return
		}
		if s.open() != nil {
			return
		}
		defer procCloseClipboard.Call()
		h, _, _ := procGetClipboardData.Call(cfUnicodeText)
		if h == 0 {
			return
		}
		size, _, _ := procGlobalSize.Call(h)
		p, _, _ := procGlobalLock.Call(h)
		if p == 0 {
			return
		}
		defer procGlobalUnlock.Call(h)
		u := unsafe.Slice((*uint16)(globalPtr(p)), size/2)
		for i, c := range u {
			if c == 0 {
				u = u[:i]
				break
			}
		}
		text, ok = string(utf16.Decode(u)), true
	})
	return text, ok
}

// SetClipboardText implements rdp.Clipboard.
func (d *Desktop) SetClipboardText(text string) (seq uint32, err error) {
	s, err := clip()
	if err != nil {
		return 0, err
	}
	u := append(utf16.Encode([]rune(text)), 0)
	s.do(func() {
		h, _, e := procGlobalAlloc.Call(gmemMoveable, uintptr(len(u)*2))
		if h == 0 {
			err = fmt.Errorf("GlobalAlloc: %w", e)
			return
		}
		p, _, _ := procGlobalLock.Call(h)
		if p == 0 {
			procGlobalFree.Call(h)
			err = errors.New("GlobalLock failed")
			return
		}
		copy(unsafe.Slice((*uint16)(globalPtr(p)), len(u)), u)
		procGlobalUnlock.Call(h)
		if err = s.open(); err != nil {
			procGlobalFree.Call(h)
			return
		}
		defer procCloseClipboard.Call()
		procEmptyClipboard.Call()
		if r, _, e := procSetClipboardData.Call(cfUnicodeText, h); r == 0 {
			procGlobalFree.Call(h)
			err = fmt.Errorf("SetClipboardData: %w", e)
			return
		}
		// The system owns h now.
	})
	if err != nil {
		return 0, err
	}
	return d.ClipboardSequence(), nil
}

// globalPtr converts an address returned by GlobalLock to a pointer. The
// memory belongs to Windows, not the Go heap, so holding it as an
// unsafe.Pointer is safe while the block is locked.
func globalPtr(addr uintptr) unsafe.Pointer {
	return unsafe.Add(unsafe.Pointer(nil), addr)
}
