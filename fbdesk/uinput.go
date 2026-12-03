// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package fbdesk

import (
	"fmt"
	"os"
	"unsafe"

	"github.com/bradfitz/yardparty/evdev"
	"github.com/bradfitz/yardparty/rdp"
)

// uinput ioctls (linux/uinput.h). The encodings are the same on amd64,
// arm and arm64.
const (
	uiDevCreate  = 0x5501
	uiDevDestroy = 0x5502
	uiDevSetup   = 0x405c5503 // _IOW('U', 3, struct uinput_setup)
	uiAbsSetup   = 0x401c5504 // _IOW('U', 4, struct uinput_abs_setup)
	uiSetEvBit   = 0x40045564
	uiSetKeyBit  = 0x40045565
	uiSetRelBit  = 0x40045566
	uiSetAbsBit  = 0x40045567
)

// Event types and codes (linux/input-event-codes.h).
const (
	evSyn = 0x00
	evKey = 0x01
	evRel = 0x02
	evAbs = 0x03

	synReport = 0

	relHWheel      = 0x06
	relWheel       = 0x08
	relHWheelHiRes = 0x0c
	relWheelHiRes  = 0x0b

	absX = 0x00
	absY = 0x01

	busVirtual = 0x06
)

type uinputSetup struct {
	BusType, Vendor, Product, Version uint16
	Name                              [80]byte
	FFEffectsMax                      uint32
}

type uinputAbsSetup struct {
	Code uint16
	_    uint16
	// struct input_absinfo
	Value, Minimum, Maximum, Fuzz, Flat, Resolution int32
}

// inputEvent is struct input_event. Its timestamp fields are C longs,
// like Go's int on Linux.
type inputEvent struct {
	Sec, Usec int
	Type      uint16
	Code      uint16
	Value     int32
}

type uinput struct {
	f *os.File
}

func newUinput(w, h int) (*uinput, error) {
	f, err := os.OpenFile("/dev/uinput", os.O_WRONLY, 0)
	if err != nil {
		return nil, err
	}
	u := &uinput{f: f}
	set := func(req uintptr, v int) error {
		return ioctlInt(f.Fd(), req, uintptr(v))
	}
	var errs []error
	try := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	try(set(uiSetEvBit, evKey))
	try(set(uiSetEvBit, evRel))
	try(set(uiSetEvBit, evAbs))
	try(set(uiSetEvBit, evSyn))
	for k := 1; k < 256; k++ {
		try(set(uiSetKeyBit, k))
	}
	for _, b := range []int{evdev.BtnLeft, evdev.BtnRight, evdev.BtnMiddle, evdev.BtnSide, evdev.BtnExtra} {
		try(set(uiSetKeyBit, b))
	}
	for _, r := range []int{relWheel, relHWheel, relWheelHiRes, relHWheelHiRes} {
		try(set(uiSetRelBit, r))
	}
	try(set(uiSetAbsBit, absX))
	try(set(uiSetAbsBit, absY))
	for _, a := range []uinputAbsSetup{
		{Code: absX, Maximum: int32(w - 1)},
		{Code: absY, Maximum: int32(h - 1)},
	} {
		try(ioctl(f.Fd(), uiAbsSetup, unsafe.Pointer(&a)))
	}
	setup := uinputSetup{BusType: busVirtual, Vendor: 0x1d6b, Product: 0x0104, Version: 1}
	copy(setup.Name[:], "yardparty virtual input")
	try(ioctl(f.Fd(), uiDevSetup, unsafe.Pointer(&setup)))
	try(ioctl(f.Fd(), uiDevCreate, nil))
	if len(errs) > 0 {
		f.Close()
		return nil, fmt.Errorf("setting up uinput: %v", errs[0])
	}
	return u, nil
}

func (u *uinput) close() {
	ioctl(u.f.Fd(), uiDevDestroy, nil)
	u.f.Close()
}

func (u *uinput) emit(evs ...inputEvent) {
	evs = append(evs, inputEvent{Type: evSyn, Code: synReport})
	b := unsafe.Slice((*byte)(unsafe.Pointer(&evs[0])), len(evs)*int(unsafe.Sizeof(inputEvent{})))
	u.f.Write(b)
}

func (u *uinput) key(code uint16, down bool) {
	var v int32
	if down {
		v = 1
	}
	u.emit(inputEvent{Type: evKey, Code: code, Value: v})
}

func (u *uinput) mouse(e rdp.MouseEvent) {
	var evs []inputEvent
	if !e.NoMove {
		evs = append(evs,
			inputEvent{Type: evAbs, Code: absX, Value: int32(e.X)},
			inputEvent{Type: evAbs, Code: absY, Value: int32(e.Y)})
	}
	if btn := evdev.Button(e.Button); btn != 0 {
		var v int32
		if e.Down {
			v = 1
		}
		evs = append(evs, inputEvent{Type: evKey, Code: btn, Value: v})
	}
	if e.Wheel != 0 {
		evs = append(evs,
			inputEvent{Type: evRel, Code: relWheel, Value: int32(e.Wheel / 120)},
			inputEvent{Type: evRel, Code: relWheelHiRes, Value: int32(e.Wheel)})
	}
	if e.HWheel != 0 {
		evs = append(evs,
			inputEvent{Type: evRel, Code: relHWheel, Value: int32(e.HWheel / 120)},
			inputEvent{Type: evRel, Code: relHWheelHiRes, Value: int32(e.HWheel)})
	}
	if len(evs) > 0 {
		u.emit(evs...)
	}
}
