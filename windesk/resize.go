// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build windows

package windesk

import (
	"fmt"
	"unsafe"
)

// This file implements rdp.Resizer by changing the display mode of the
// primary display to the supported mode that best fits the client's
// window. Physical displays only support a fixed set of modes, so the
// result is usually smaller than requested, never larger.

var (
	procEnumDisplaySettingsW   = user32.NewProc("EnumDisplaySettingsW")
	procChangeDisplaySettingsW = user32.NewProc("ChangeDisplaySettingsW")
)

type devMode struct {
	DeviceName       [32]uint16
	SpecVersion      uint16
	DriverVersion    uint16
	Size             uint16
	DriverExtra      uint16
	Fields           uint32
	PositionX        int32
	PositionY        int32
	DisplayOrient    uint32
	DisplayFixedOut  uint32
	Color            int16
	Duplex           int16
	YResolution      int16
	TTOption         int16
	Collate          int16
	FormName         [32]uint16
	LogPixels        uint16
	BitsPerPel       uint32
	PelsWidth        uint32
	PelsHeight       uint32
	DisplayFlags     uint32
	DisplayFrequency uint32
	ICMMethod        uint32
	ICMIntent        uint32
	MediaType        uint32
	DitherType       uint32
	Reserved1        uint32
	Reserved2        uint32
	PanningWidth     uint32
	PanningHeight    uint32
}

const (
	enumCurrentSettings = 0xFFFFFFFF
	dmPelsWidth         = 0x00080000
	dmPelsHeight        = 0x00100000
)

func enumMode(i uint32) (devMode, bool) {
	var dm devMode
	dm.Size = uint16(unsafe.Sizeof(dm))
	r, _, _ := procEnumDisplaySettingsW.Call(0, uintptr(i), uintptr(unsafe.Pointer(&dm)))
	return dm, r != 0
}

// bestMode returns the largest mode (by area) that fits within w x h at
// the current color depth, or the smallest mode if none fits.
func bestMode(w, h int) (devMode, error) {
	cur, ok := enumMode(enumCurrentSettings)
	if !ok {
		return devMode{}, fmt.Errorf("EnumDisplaySettings failed")
	}
	var best, smallest devMode
	haveBest, haveSmallest := false, false
	for i := uint32(0); ; i++ {
		dm, ok := enumMode(i)
		if !ok {
			break
		}
		if dm.BitsPerPel != cur.BitsPerPel {
			continue
		}
		mw, mh := int(dm.PelsWidth), int(dm.PelsHeight)
		area := mw * mh
		if !haveSmallest || area < int(smallest.PelsWidth*smallest.PelsHeight) {
			smallest, haveSmallest = dm, true
		}
		if mw <= w && mh <= h && (!haveBest || area > int(best.PelsWidth*best.PelsHeight) ||
			(area == int(best.PelsWidth*best.PelsHeight) && dm.DisplayFrequency == cur.DisplayFrequency)) {
			best, haveBest = dm, true
		}
	}
	if haveBest {
		return best, nil
	}
	if haveSmallest {
		return smallest, nil
	}
	return devMode{}, fmt.Errorf("no display modes")
}

// SetSize implements rdp.Resizer.
func (d *Desktop) SetSize(w, h int) (err error) {
	d.t.do(func() {
		var dm devMode
		dm, err = bestMode(w, h)
		if err != nil {
			return
		}
		if cur, ok := enumMode(enumCurrentSettings); ok && cur.PelsWidth == dm.PelsWidth && cur.PelsHeight == dm.PelsHeight {
			return
		}
		dm.Fields = dmPelsWidth | dmPelsHeight
		// Flags 0: a dynamic change, not saved to the registry, so a
		// reboot or RestoreSize undoes it.
		if r, _, _ := procChangeDisplaySettingsW.Call(uintptr(unsafe.Pointer(&dm)), 0); int32(r) != 0 {
			err = fmt.Errorf("ChangeDisplaySettings(%dx%d): %d", dm.PelsWidth, dm.PelsHeight, int32(r))
		}
	})
	return err
}

// RestoreSize implements rdp.Resizer, returning to the mode saved in the
// registry.
func (d *Desktop) RestoreSize() (err error) {
	d.t.do(func() {
		if r, _, _ := procChangeDisplaySettingsW.Call(0, 0); int32(r) != 0 {
			err = fmt.Errorf("ChangeDisplaySettings(NULL): %d", int32(r))
		}
	})
	return err
}
