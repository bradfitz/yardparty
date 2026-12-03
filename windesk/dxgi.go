// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build windows

package windesk

import (
	"errors"
	"fmt"
	"image"
	"log"
	"syscall"
	"time"
	"unsafe"

	"github.com/bradfitz/yardparty/rdp"
	"golang.org/x/sys/windows"
)

// This file implements screen capture with the DXGI Desktop Duplication
// API, which reports exactly which regions changed and captures on the
// GPU. The COM interfaces are called directly through their vtables.

var (
	d3d11                 = windows.NewLazySystemDLL("d3d11.dll")
	procD3D11CreateDevice = d3d11.NewProc("D3D11CreateDevice")
)

var (
	iidIDXGIDevice  = windows.GUID{Data1: 0x54ec77fa, Data2: 0x1377, Data3: 0x44e6, Data4: [8]byte{0x8c, 0x32, 0x88, 0xfd, 0x5f, 0x44, 0xc8, 0x4c}}
	iidIDXGIOutput1 = windows.GUID{Data1: 0x00cddea8, Data2: 0x939b, Data3: 0x4b83, Data4: [8]byte{0xa3, 0x40, 0xa6, 0x85, 0x22, 0x66, 0x66, 0xcc}}
	iidTexture2D    = windows.GUID{Data1: 0x6f15aaf2, Data2: 0xd208, Data3: 0x4e89, Data4: [8]byte{0x9a, 0xb4, 0x48, 0x95, 0x35, 0xd3, 0x4f, 0x9c}}
)

// Vtable indices, from the SDK headers.
const (
	vtQueryInterface = 0
	vtRelease        = 2

	vtDXGIDeviceGetAdapter   = 7
	vtDXGIAdapterEnumOutputs = 7
	vtDXGIOutput1Duplicate   = 22

	vtDuplGetDesc           = 7
	vtDuplAcquireNextFrame  = 8
	vtDuplGetFrameDirtyRect = 9
	vtDuplGetFrameMoveRects = 10
	vtDuplReleaseFrame      = 14

	vtDeviceCreateTexture2D     = 5
	vtDeviceGetImmediateContext = 40

	vtContextMap                   = 14
	vtContextUnmap                 = 15
	vtContextCopySubresourceRegion = 46
)

const (
	dxgiErrorWaitTimeout = 0x887A0027
	dxgiErrorAccessLost  = 0x887A0026
	dxgiErrorMoreData    = 0x887A0003

	d3dDriverTypeHardware   = 1
	d3d11CreateBGRASupport  = 0x20
	d3d11SDKVersion         = 7
	dxgiFormatB8G8R8A8UNorm = 87
	d3d11UsageStaging       = 3
	d3d11CPUAccessRead      = 0x20000
	d3d11MapRead            = 1
)

// com is a COM interface pointer.
type com uintptr

func sysPtr(addr uintptr) unsafe.Pointer { return unsafe.Add(unsafe.Pointer(nil), addr) }

func (o com) call(method int, args ...uintptr) uint32 {
	vtbl := *(*uintptr)(sysPtr(uintptr(o)))
	fn := *(*uintptr)(sysPtr(vtbl + uintptr(method)*unsafe.Sizeof(uintptr(0))))
	r, _, _ := syscall.SyscallN(fn, append([]uintptr{uintptr(o)}, args...)...)
	return uint32(r)
}

func (o *com) release() {
	if *o != 0 {
		o.call(vtRelease)
		*o = 0
	}
}

func (o com) query(iid *windows.GUID) (com, error) {
	var out com
	if hr := o.call(vtQueryInterface, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&out))); hr != 0 {
		return 0, fmt.Errorf("QueryInterface: %#x", hr)
	}
	return out, nil
}

type rect struct{ Left, Top, Right, Bottom int32 }

type moveRect struct {
	SrcX, SrcY int32
	Dst        rect
}

type texture2DDesc struct {
	Width, Height, MipLevels, ArraySize, Format, SampleCount, SampleQuality, Usage, BindFlags, CPUAccessFlags, MiscFlags uint32
}

type frameInfo struct {
	LastPresentTime     int64
	LastMouseUpdateTime int64
	AccumulatedFrames   uint32
	RectsCoalesced      int32
	ProtectedMasked     int32
	PointerX, PointerY  int32
	PointerVisible      int32
	TotalMetadataSize   uint32
	PointerShapeSize    uint32
}

type box struct {
	Left, Top, Front, Right, Bottom, Back uint32
}

type mappedSubresource struct {
	Data       uintptr
	RowPitch   uint32
	DepthPitch uint32
}

// dupl is a Desktop Duplication session for the primary output. It must
// be used from the desktop thread that created it.
type dupl struct {
	device, context, dup, staging com
	w, h                          int
	fresh                         bool // next frame is the first: treat as fully dirty
	rectBuf                       []byte

	// Stats, logged periodically.
	statFrames, statTimeouts, statPixels int
	statSince                            time.Time
}

var errDXGITimeout = errors.New("no new frame")

func newDupl() (*dupl, error) {
	d := &dupl{fresh: true}
	var level uint32
	hr, _, _ := procD3D11CreateDevice.Call(0, d3dDriverTypeHardware, 0, d3d11CreateBGRASupport, 0, 0,
		d3d11SDKVersion, uintptr(unsafe.Pointer(&d.device)), uintptr(unsafe.Pointer(&level)), uintptr(unsafe.Pointer(&d.context)))
	if uint32(hr) != 0 {
		return nil, fmt.Errorf("D3D11CreateDevice: %#x", uint32(hr))
	}
	ok := false
	defer func() {
		if !ok {
			d.close()
		}
	}()
	dxgiDev, err := d.device.query(&iidIDXGIDevice)
	if err != nil {
		return nil, err
	}
	defer dxgiDev.release()
	var adapter com
	if hr := dxgiDev.call(vtDXGIDeviceGetAdapter, uintptr(unsafe.Pointer(&adapter))); hr != 0 {
		return nil, fmt.Errorf("GetAdapter: %#x", hr)
	}
	defer adapter.release()
	var output com
	if hr := adapter.call(vtDXGIAdapterEnumOutputs, 0, uintptr(unsafe.Pointer(&output))); hr != 0 {
		return nil, fmt.Errorf("EnumOutputs: %#x", hr)
	}
	defer output.release()
	output1, err := output.query(&iidIDXGIOutput1)
	if err != nil {
		return nil, err
	}
	defer output1.release()
	if hr := output1.call(vtDXGIOutput1Duplicate, uintptr(d.device), uintptr(unsafe.Pointer(&d.dup))); hr != 0 {
		return nil, fmt.Errorf("DuplicateOutput: %#x", hr)
	}
	// DXGI_OUTDUPL_DESC starts with DXGI_MODE_DESC's Width and Height.
	var desc [12]uint32
	d.dup.call(vtDuplGetDesc, uintptr(unsafe.Pointer(&desc)))
	d.w, d.h = int(desc[0]), int(desc[1])
	if d.w == 0 || d.h == 0 {
		return nil, errors.New("duplication has no size")
	}
	td := texture2DDesc{
		Width: uint32(d.w), Height: uint32(d.h), MipLevels: 1, ArraySize: 1,
		Format: dxgiFormatB8G8R8A8UNorm, SampleCount: 1,
		Usage: d3d11UsageStaging, CPUAccessFlags: d3d11CPUAccessRead,
	}
	if hr := d.device.call(vtDeviceCreateTexture2D, uintptr(unsafe.Pointer(&td)), 0, uintptr(unsafe.Pointer(&d.staging))); hr != 0 {
		return nil, fmt.Errorf("CreateTexture2D: %#x", hr)
	}
	ok = true
	return d, nil
}

func (d *dupl) close() {
	d.staging.release()
	d.dup.release()
	d.context.release()
	d.device.release()
}

// acquire waits up to timeoutMS for a new frame and copies its changed
// regions into the staging texture. It returns the dirty regions;
// errDXGITimeout if nothing changed; or another error (such as access
// lost after a desktop switch or mode change), after which the dupl must
// be closed and recreated. The caller then reads the regions out of the
// staging texture with readback.
func (d *dupl) acquire(timeoutMS uint32) ([]image.Rectangle, []rdp.Move, error) {
	var fi frameInfo
	var res com
	hr := d.dup.call(vtDuplAcquireNextFrame, uintptr(timeoutMS), uintptr(unsafe.Pointer(&fi)), uintptr(unsafe.Pointer(&res)))
	switch hr {
	case 0:
	case dxgiErrorWaitTimeout:
		d.statTimeouts++
		d.logStats()
		return nil, nil, errDXGITimeout
	case dxgiErrorAccessLost:
		return nil, nil, errors.New("DXGI access lost")
	default:
		return nil, nil, fmt.Errorf("AcquireNextFrame: %#x", hr)
	}
	defer d.dup.call(vtDuplReleaseFrame)
	defer res.release()
	if fi.LastPresentTime == 0 && !d.fresh {
		return nil, nil, errDXGITimeout // only the pointer changed
	}

	var dirty []image.Rectangle
	var moves []rdp.Move
	full := image.Rect(0, 0, d.w, d.h)
	if d.fresh || fi.TotalMetadataSize == 0 {
		dirty = []image.Rectangle{full}
	} else {
		var err error
		if dirty, moves, err = d.rects(fi.TotalMetadataSize); err != nil {
			dirty, moves = []image.Rectangle{full}, nil
		}
	}
	d.fresh = false

	tex, err := res.query(&iidTexture2D)
	if err != nil {
		return nil, nil, err
	}
	defer tex.release()
	// Copy only the dirty regions to the staging texture; copying the
	// whole desktop for every small change is expensive.
	out := dirty[:0]
	for _, r := range dirty {
		r = r.Intersect(full)
		if r.Empty() {
			continue
		}
		out = append(out, r)
		b := box{Left: uint32(r.Min.X), Top: uint32(r.Min.Y), Right: uint32(r.Max.X), Bottom: uint32(r.Max.Y), Back: 1}
		d.context.call(vtContextCopySubresourceRegion, uintptr(d.staging), 0, uintptr(r.Min.X), uintptr(r.Min.Y), 0,
			uintptr(tex), 0, uintptr(unsafe.Pointer(&b)))
		d.statPixels += r.Dx() * r.Dy()
	}
	d.statFrames++
	return out, moves, nil
}

// readback copies regions rs of the staging texture into pix (top-down
// BGRX with stride w*4).
func (d *dupl) readback(pix []byte, rs []image.Rectangle) error {
	var m mappedSubresource
	if hr := d.context.call(vtContextMap, uintptr(d.staging), 0, d3d11MapRead, 0, uintptr(unsafe.Pointer(&m))); hr != 0 {
		return fmt.Errorf("Map: %#x", hr)
	}
	defer d.context.call(vtContextUnmap, uintptr(d.staging), 0)
	src := unsafe.Slice((*byte)(sysPtr(m.Data)), int(m.RowPitch)*d.h)
	stride := d.w * 4
	for _, r := range rs {
		for y := r.Min.Y; y < r.Max.Y; y++ {
			copy(pix[y*stride+r.Min.X*4:y*stride+r.Max.X*4], src[y*int(m.RowPitch)+r.Min.X*4:])
		}
	}
	return nil
}

// rects returns the frame's dirty regions (including move destinations)
// and its moves.
func (d *dupl) rects(size uint32) ([]image.Rectangle, []rdp.Move, error) {
	if len(d.rectBuf) < int(size) {
		d.rectBuf = make([]byte, size)
	}
	var out []image.Rectangle
	var moves []rdp.Move
	var n uint32
	if hr := d.dup.call(vtDuplGetFrameMoveRects, uintptr(len(d.rectBuf)), uintptr(unsafe.Pointer(&d.rectBuf[0])), uintptr(unsafe.Pointer(&n))); hr != 0 {
		return nil, nil, fmt.Errorf("GetFrameMoveRects: %#x", hr)
	}
	for _, m := range unsafe.Slice((*moveRect)(unsafe.Pointer(&d.rectBuf[0])), int(n)/int(unsafe.Sizeof(moveRect{}))) {
		dst := image.Rect(int(m.Dst.Left), int(m.Dst.Top), int(m.Dst.Right), int(m.Dst.Bottom))
		out = append(out, dst)
		moves = append(moves, rdp.Move{Src: image.Pt(int(m.SrcX), int(m.SrcY)), Dst: dst})
	}
	if hr := d.dup.call(vtDuplGetFrameDirtyRect, uintptr(len(d.rectBuf)), uintptr(unsafe.Pointer(&d.rectBuf[0])), uintptr(unsafe.Pointer(&n))); hr != 0 {
		return nil, nil, fmt.Errorf("GetFrameDirtyRects: %#x", hr)
	}
	rs := unsafe.Slice((*rect)(unsafe.Pointer(&d.rectBuf[0])), int(n)/int(unsafe.Sizeof(rect{})))
	for _, r := range rs {
		out = append(out, image.Rect(int(r.Left), int(r.Top), int(r.Right), int(r.Bottom)))
	}
	return out, moves, nil
}

// logStats logs capture statistics every 30 seconds when verbose.
func (d *dupl) logStats() {
	if !Verbose {
		return
	}
	if d.statSince.IsZero() {
		d.statSince = time.Now()
		return
	}
	if el := time.Since(d.statSince); el > 30*time.Second {
		log.Printf("windesk: dxgi: %d frames (%.1f/s), %d timeouts, %.1f Mpixel copied", d.statFrames, float64(d.statFrames)/el.Seconds(), d.statTimeouts, float64(d.statPixels)/1e6)
		d.statFrames, d.statTimeouts, d.statPixels, d.statSince = 0, 0, 0, time.Now()
	}
}

// Verbose enables periodic capture statistics logging.
var Verbose bool
