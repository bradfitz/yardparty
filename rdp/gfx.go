package rdp

import (
	"encoding/binary"
	"fmt"
	"image"
	"sync"
	"time"
)

// This file implements the server side of the Graphics Pipeline
// Extension ([MS-RDPEGFX]), in which the server draws into surfaces on
// the client with codec-encoded tiles, framed by StartFrame/EndFrame
// that the client acknowledges.

const gfxChannelName = "Microsoft::Windows::RDS::Graphics"

// RDPGFX command IDs.
const (
	gfxWireToSurface1     = 0x0001
	gfxSolidFill          = 0x0004
	gfxCreateSurface      = 0x0009
	gfxDeleteSurface      = 0x000A
	gfxStartFrame         = 0x000B
	gfxEndFrame           = 0x000C
	gfxFrameAcknowledge   = 0x000D
	gfxResetGraphics      = 0x000E
	gfxMapSurfaceToOutput = 0x000F
	gfxCacheImportOffer   = 0x0010
	gfxCacheImportReply   = 0x0011
	gfxCapsAdvertise      = 0x0012
	gfxCapsConfirm        = 0x0013
	gfxQoEFrameAck        = 0x0016
)

// RDPGFX codec IDs.
const (
	gfxCodecUncompressed = 0x0000
	gfxCodecCAVideo      = 0x0003 // RemoteFX
	gfxCodecPlanar       = 0x000A
)

// Capability versions and flags.
const (
	gfxCapVersion8    = 0x00080004
	gfxCapVersion81   = 0x00080105
	gfxCapVersion10   = 0x000A0002
	gfxCapsAVCDisable = 0x20

	gfxPixelFormatXRGB = 0x20
	gfxSurfaceID       = 1

	gfxSuspendAck = 0xFFFFFFFF
)

// gfxMaxInFlight is the number of frames the server may send ahead of
// the client's acknowledgements. This bounds latency on slow links.
const gfxMaxInFlight = 3

// gfxAckTimeout bounds how long the server waits for acknowledgements
// before sending anyway, in case a client stops acknowledging.
const gfxAckTimeout = 3 * time.Second

type gfxHandler struct {
	c  *conn
	ch *dvChannel

	mu         sync.Mutex
	capsDone   bool   // caps confirmed; surfaces may be created
	version    uint32 // confirmed capability version
	surfaceW   int    // size of the current surface; 0 if none
	surfaceH   int
	gen        int // incremented when a new surface is created
	nextFrame  uint32
	lastAcked  uint32 // frame ID most recently acknowledged
	sentAny    bool
	suspendAck bool // client asked not to wait for acknowledgements
	lastAckAt  time.Time
}

func (g *gfxHandler) opened(ch *dvChannel) error {
	g.ch = ch
	return nil // the client sends CapsAdvertise first
}

func gfxPDU(cmd uint16, body []byte) []byte {
	b := make([]byte, 8, 8+len(body))
	binary.LittleEndian.PutUint16(b, cmd)
	binary.LittleEndian.PutUint32(b[4:], uint32(8+len(body)))
	return append(b, body...)
}

// gfxSegment wraps GFX PDUs in RDP_SEGMENTED_DATA with uncompressed
// RDP8 bulk data, as server-to-client GFX traffic must be.
func gfxSegment(data []byte) []byte {
	const maxSeg = 65534 // so each segment's bulk data, with its header byte, fits in 65535
	if len(data) <= maxSeg {
		return append([]byte{0xE0, 0x04}, data...) // SINGLE, RDP8 uncompressed
	}
	n := (len(data) + maxSeg - 1) / maxSeg
	b := make([]byte, 0, 7+n*5+len(data))
	b = append(b, 0xE1) // MULTIPART
	b = binary.LittleEndian.AppendUint16(b, uint16(n))
	b = binary.LittleEndian.AppendUint32(b, uint32(len(data)))
	for off := 0; off < len(data); off += maxSeg {
		seg := data[off:min(off+maxSeg, len(data))]
		b = binary.LittleEndian.AppendUint32(b, uint32(1+len(seg)))
		b = append(b, 0x04)
		b = append(b, seg...)
	}
	return b
}

// gfxMaxMessage bounds the GFX PDUs batched into one dynamic channel
// message, so each fits in a single RDP_SEGMENTED_DATA segment.
const gfxMaxMessage = 64000

// send sends a sequence of whole GFX PDUs, batching them into messages
// of at most gfxMaxMessage bytes at PDU boundaries.
func (g *gfxHandler) send(pdus []byte) error {
	var err error
	splitGFX(pdus, func(msg []byte) {
		if err == nil {
			err = g.ch.send(gfxSegment(msg))
		}
	})
	return err
}

// splitGFX calls f with consecutive runs of whole PDUs from pdus, each
// at most gfxMaxMessage bytes (unless a single PDU is larger).
func splitGFX(pdus []byte, f func([]byte)) {
	for len(pdus) > 0 {
		n := 0
		for n < len(pdus) {
			l := int(binary.LittleEndian.Uint32(pdus[n+4:]))
			if n > 0 && n+l > gfxMaxMessage {
				break
			}
			n += l
		}
		f(pdus[:n])
		pdus = pdus[n:]
	}
}

func (g *gfxHandler) data(ch *dvChannel, msg []byte) error {
	r := &reader{b: msg}
	for r.len() >= 8 && r.err == nil {
		cmd := r.u16()
		r.u16() // flags
		n := int(r.u32())
		if n < 8 {
			return fmt.Errorf("gfx: bad PDU length %d", n)
		}
		body := r.take(n - 8)
		if r.err != nil {
			return fmt.Errorf("gfx: short PDU")
		}
		if err := g.handlePDU(cmd, body); err != nil {
			return err
		}
	}
	return nil
}

func (g *gfxHandler) handlePDU(cmd uint16, body []byte) error {
	r := &reader{b: body}
	switch cmd {
	case gfxCapsAdvertise:
		n := int(r.u16())
		best, bestFlags := uint32(0), uint32(0)
		var offered []string
		for range n {
			v := r.u32()
			l := int(r.u32())
			data := r.take(l)
			if r.err != nil {
				return fmt.Errorf("gfx: short caps")
			}
			offered = append(offered, fmt.Sprintf("%#x", v))
			var flags uint32
			if len(data) >= 4 {
				flags = binary.LittleEndian.Uint32(data)
			}
			// Prefer 10.0, then 8.1, then 8.0: none of them require
			// AVC, which we don't implement.
			rank := map[uint32]int{gfxCapVersion8: 1, gfxCapVersion81: 2, gfxCapVersion10: 3}
			if rank[v] > rank[best] {
				best, bestFlags = v, flags
			}
		}
		g.c.vlogf("gfx: client offers versions %v; choosing %#x", offered, best)
		if best == 0 {
			return nil // nothing we support; stay on legacy bitmap updates
		}
		flags := bestFlags & 0x3 // THINCLIENT | SMALL_CACHE
		switch best {
		case gfxCapVersion81:
			// Don't enable AVC420 (0x10).
		case gfxCapVersion10:
			flags |= gfxCapsAVCDisable
		}
		w := &writer{}
		w.u32(best)
		w.u32(4)
		w.u32(flags)
		if err := g.send(gfxPDU(gfxCapsConfirm, w.b)); err != nil {
			return err
		}
		g.mu.Lock()
		g.capsDone, g.version = true, best
		g.mu.Unlock()
		g.c.poke()
	case gfxCacheImportOffer:
		// We keep no persistent cache; accept nothing.
		w := &writer{}
		w.u16(0)
		return g.send(gfxPDU(gfxCacheImportReply, w.b))
	case gfxFrameAcknowledge:
		depth := r.u32()
		id := r.u32()
		g.mu.Lock()
		g.lastAcked, g.lastAckAt = id, time.Now()
		g.suspendAck = depth == gfxSuspendAck
		g.mu.Unlock()
		g.c.poke()
	case gfxQoEFrameAck:
	default:
		g.c.vlogf("gfx: ignoring command %#x", cmd)
	}
	return nil
}

// active reports whether GFX output is in use, and its generation,
// which changes whenever the surface is recreated (so the caller must
// send a full frame).
func (g *gfxHandler) active() (bool, int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.capsDone, g.gen
}

// ensureSurface (re)creates the output surface if it doesn't match the
// desktop size. It's called from the frame loop.
func (g *gfxHandler) ensureSurface(w, h int) error {
	g.mu.Lock()
	ok := g.capsDone && (g.surfaceW != w || g.surfaceH != h)
	hadSurface := g.surfaceW != 0
	g.mu.Unlock()
	if !ok {
		return nil
	}
	var pdus []byte
	// Delete the old surface before resetting the graphics state.
	if hadSurface {
		dw := &writer{}
		dw.u16(gfxSurfaceID)
		pdus = append(pdus, gfxPDU(gfxDeleteSurface, dw.b)...)
	}
	rw := &writer{}
	rw.u32(uint32(w))
	rw.u32(uint32(h))
	rw.u32(1) // monitorCount
	rw.u32(0) // left
	rw.u32(0) // top
	rw.u32(uint32(w - 1))
	rw.u32(uint32(h - 1))
	rw.u32(1) // flags: MONITOR_PRIMARY
	rw.zeros(340 - 8 - rw.len())
	pdus = append(pdus, gfxPDU(gfxResetGraphics, rw.b)...)
	cw := &writer{}
	cw.u16(gfxSurfaceID)
	cw.u16(uint16(w))
	cw.u16(uint16(h))
	cw.u8(gfxPixelFormatXRGB)
	pdus = append(pdus, gfxPDU(gfxCreateSurface, cw.b)...)
	mw := &writer{}
	mw.u16(gfxSurfaceID)
	mw.u16(0)
	mw.u32(0)
	mw.u32(0)
	pdus = append(pdus, gfxPDU(gfxMapSurfaceToOutput, mw.b)...)
	if err := g.send(pdus); err != nil {
		return err
	}
	g.c.vlogf("gfx: created %dx%d surface", w, h)
	g.mu.Lock()
	g.surfaceW, g.surfaceH = w, h
	g.gen++
	g.mu.Unlock()
	return nil
}

// resetSurface forgets the current surface, for example after a
// Deactivation-Reactivation sequence, so ensureSurface recreates it.
func (g *gfxHandler) resetSurface() {
	g.mu.Lock()
	g.surfaceW, g.surfaceH = 0, 0
	g.mu.Unlock()
}

// canSend reports whether the client has acknowledged enough frames for
// another to be sent.
func (g *gfxHandler) canSend() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.sentAny || g.suspendAck {
		return true
	}
	inFlight := g.nextFrame - 1 - g.lastAcked
	return inFlight < gfxMaxInFlight || time.Since(g.lastAckAt) > gfxAckTimeout
}

// rfxThreshold is the planar-encoded size, as a fraction of the raw
// 32bpp tile, above which a tile is considered photographic and sent
// with RemoteFX instead.
const rfxThreshold = 0.30

// frameStats describes how a frame was encoded.
type frameStats struct {
	bytes                 int
	planarTiles, rfxTiles int
}

// sendFrame sends the rectangles rs (64x64-aligned tiles) of f as one
// GFX frame: lossless planar tiles where planar compresses well, and a
// RemoteFX message for the rest, unless useRFX is false.
func (g *gfxHandler) sendFrame(f *Frame, rs []image.Rectangle, alphaPlane, useRFX bool) (frameStats, error) {
	g.mu.Lock()
	id := g.nextFrame
	g.nextFrame++
	if !g.sentAny {
		g.sentAny, g.lastAckAt = true, time.Now()
		g.lastAcked = id - 1
	}
	g.mu.Unlock()

	var pdus []byte
	sw := &writer{}
	sw.u32(gfxTimestamp(time.Now()))
	sw.u32(id)
	pdus = append(pdus, gfxPDU(gfxStartFrame, sw.b)...)
	var st frameStats
	var rfxTiles []image.Point
	var rfxRects []image.Rectangle
	for _, r := range rs {
		pdu := wireToSurfacePlanar(f, r, alphaPlane)
		if useRFX && float64(len(pdu)) > rfxThreshold*float64(r.Dx()*r.Dy()*4) {
			rfxTiles = append(rfxTiles, r.Min)
			rfxRects = append(rfxRects, r)
			continue
		}
		pdus = append(pdus, pdu...)
		st.planarTiles++
	}
	for i, t := range rfxTiles {
		pdus = append(pdus, wireToSurfaceRFX(f, t, rfxRects[i], id)...)
	}
	st.rfxTiles = len(rfxTiles)
	ew := &writer{}
	ew.u32(id)
	pdus = append(pdus, gfxPDU(gfxEndFrame, ew.b)...)
	st.bytes = len(pdus)
	return st, g.send(pdus)
}

// wireToSurfaceRFX encodes the tile of f at t (with update region r) as
// its own WireToSurface1 PDU using the RemoteFX (CAVIDEO) codec, with
// the tile as the destRect. mstsc rejects (E_INVALIDARG) a single
// CAVIDEO message carrying many tiles across a surface-sized destRect,
// and requires the RemoteFX header blocks in every message.
func wireToSurfaceRFX(f *Frame, t image.Point, r image.Rectangle, frameIdx uint32) []byte {
	msg := rfxMessage(f, t.X, t.Y, 64, 64, []image.Point{{}}, []image.Rectangle{r.Sub(t)}, frameIdx, rfxDefaultQuant)
	w := &writer{}
	w.u16(gfxSurfaceID)
	w.u16(gfxCodecCAVideo)
	w.u8(gfxPixelFormatXRGB)
	w.u16(uint16(r.Min.X))
	w.u16(uint16(r.Min.Y))
	w.u16(uint16(r.Max.X))
	w.u16(uint16(r.Max.Y))
	w.u32(uint32(len(msg)))
	w.bytes(msg)
	return gfxPDU(gfxWireToSurface1, w.b)
}

// wireToSurfacePlanar encodes rectangle r of f as a WireToSurface1 PDU
// using the planar codec. Unlike bitmap updates, GFX planar data is
// top-down.
func wireToSurfacePlanar(f *Frame, r image.Rectangle, alphaPlane bool) []byte {
	w := &writer{}
	w.u16(gfxSurfaceID)
	w.u16(gfxCodecPlanar)
	w.u8(gfxPixelFormatXRGB)
	w.u16(uint16(r.Min.X))
	w.u16(uint16(r.Min.Y))
	w.u16(uint16(r.Max.X))
	w.u16(uint16(r.Max.Y))
	lenAt := w.len()
	w.u32(0)
	start := w.len()
	w.b = planarEncode(w.b, r.Dx(), r.Dy(), alphaPlane, func(i int) []byte {
		y := r.Min.Y + i
		return f.Pix[y*f.Stride+r.Min.X*4 : y*f.Stride+r.Max.X*4]
	})
	binary.LittleEndian.PutUint32(w.b[lenAt:], uint32(w.len()-start))
	return gfxPDU(gfxWireToSurface1, w.b)
}

// gfxTimestamp encodes t as an RDPGFX StartFrame timestamp: hours (10
// bits), minutes (6), seconds (6) and milliseconds (10).
func gfxTimestamp(t time.Time) uint32 {
	t = t.UTC()
	return uint32(t.Hour())<<22 | uint32(t.Minute())<<16 | uint32(t.Second())<<10 | uint32(t.Nanosecond()/1e6)
}
