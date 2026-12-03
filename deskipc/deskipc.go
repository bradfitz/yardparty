// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

// Package deskipc lets one process use an rdp.Desktop that lives in
// another process.
//
// The yardparty service runs in session 0 and owns the network connections
// and RDP protocol state, while a helper process in the console session
// does the actual screen capture and input injection. The helper calls
// Serve with its desktop over a pipe to the service, and the service
// uses a Client. When the console session changes, the service starts a
// new helper and switches Clients without dropping RDP connections.
//
// The protocol is a sequence of request/response pairs. Every message is
// a little-endian uint32 length, a type (request) or status (response)
// byte, and a payload. Screen captures send only the 64x64 tiles that
// changed since the previous capture for the same view, so that many
// frames per second cross the pipe cheaply.
package deskipc

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"sync"

	"github.com/bradfitz/yardparty/rdp"
)

// Request types.
const (
	reqCapture   = 1
	reqPointer   = 2
	reqKey       = 3
	reqMouse     = 4
	reqSync      = 5
	reqClipSeq   = 6
	reqClipText  = 7
	reqClipSet   = 8
	reqCloseView = 9
	reqSetSize   = 10
	reqRestore   = 11
	reqAudio     = 12
)

const (
	statusOK  = 0
	statusErr = 1

	tileSize   = 64
	maxMessage = 256 << 20
)

func writeMsg(w *bufio.Writer, typ byte, payload []byte) error {
	var hdr [5]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(1+len(payload)))
	hdr[4] = typ
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if _, err := w.Write(payload); err != nil {
		return err
	}
	return w.Flush()
}

func readMsg(r *bufio.Reader) (typ byte, payload []byte, err error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.LittleEndian.Uint32(hdr[:])
	if n == 0 || n > maxMessage {
		return 0, nil, fmt.Errorf("deskipc: bad message length %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, nil, err
	}
	return buf[0], buf[1:], nil
}

// enc and dec are small helpers for building and parsing payloads.
type enc struct{ b []byte }

func (e *enc) u8(v uint8)   { e.b = append(e.b, v) }
func (e *enc) u16(v uint16) { e.b = binary.LittleEndian.AppendUint16(e.b, v) }
func (e *enc) u32(v uint32) { e.b = binary.LittleEndian.AppendUint32(e.b, v) }
func (e *enc) u64(v uint64) { e.b = binary.LittleEndian.AppendUint64(e.b, v) }
func (e *enc) i32(v int)    { e.u32(uint32(int32(v))) }
func (e *enc) bool(v bool) {
	if v {
		e.u8(1)
	} else {
		e.u8(0)
	}
}
func (e *enc) bytes(v []byte) { e.u32(uint32(len(v))); e.b = append(e.b, v...) }

type dec struct {
	b   []byte
	err error
}

func (d *dec) take(n int) []byte {
	if d.err != nil || n < 0 || n > len(d.b) {
		d.err = errors.New("deskipc: short message")
		return nil
	}
	v := d.b[:n:n]
	d.b = d.b[n:]
	return v
}
func (d *dec) u8() uint8 {
	if b := d.take(1); b != nil {
		return b[0]
	}
	return 0
}
func (d *dec) u16() uint16 {
	if b := d.take(2); b != nil {
		return binary.LittleEndian.Uint16(b)
	}
	return 0
}
func (d *dec) u32() uint32 {
	if b := d.take(4); b != nil {
		return binary.LittleEndian.Uint32(b)
	}
	return 0
}
func (d *dec) u64() uint64 {
	if b := d.take(8); b != nil {
		return binary.LittleEndian.Uint64(b)
	}
	return 0
}
func (d *dec) i32() int      { return int(int32(d.u32())) }
func (d *dec) bool() bool    { return d.u8() != 0 }
func (d *dec) bytes() []byte { return d.take(int(d.u32())) }

// Serve serves desk over rw until rw returns an error (such as EOF when
// the peer goes away). It does not close desk.
func Serve(rw io.ReadWriter, desk rdp.Desktop) error {
	r := bufio.NewReaderSize(rw, 64<<10)
	w := bufio.NewWriterSize(rw, 256<<10)
	views := map[uint32]*viewState{}
	for {
		typ, payload, err := readMsg(r)
		if err != nil {
			return err
		}
		resp, err := handle(desk, views, typ, payload)
		if err != nil {
			if werr := writeMsg(w, statusErr, []byte(err.Error())); werr != nil {
				return werr
			}
			continue
		}
		if err := writeMsg(w, statusOK, resp); err != nil {
			return err
		}
	}
}

// viewState is the server's state for one view (one RDP connection in
// the service).
type viewState struct {
	prev *rdp.Frame // last frame sent

	// Regions changed by captures since prev was sent, valid only if
	// dirtyValid.
	dirty      []image.Rectangle
	moves      []rdp.Move
	dirtyValid bool
}

func handle(desk rdp.Desktop, views map[uint32]*viewState, typ byte, payload []byte) ([]byte, error) {
	d := &dec{b: payload}
	e := &enc{}
	switch typ {
	case reqCapture:
		view := d.u32()
		if d.err != nil {
			return nil, d.err
		}
		f, err := desk.Capture()
		if err != nil {
			return nil, err
		}
		// Dirty regions are relative to the previous Capture, which may
		// have been for another view, so accumulate them per view.
		for _, vs := range views {
			if f.DirtyValid {
				vs.dirty = append(vs.dirty, f.Dirty...)
				vs.moves = append(vs.moves, f.Moves...)
			} else {
				vs.dirtyValid = false
			}
		}
		vs := views[view]
		if vs == nil {
			vs = &viewState{}
			views[view] = vs
		}
		prev := vs.prev
		e.u32(uint32(f.Width))
		e.u32(uint32(f.Height))
		full := prev == nil || prev.Width != f.Width || prev.Height != f.Height
		useDirty := !full && vs.dirtyValid
		// Moves go first: the client applies them to its mirror, and we
		// apply them to prev, so only genuinely new pixels are sent.
		var moves []rdp.Move
		if useDirty {
			moves = vs.moves
		}
		e.u32(uint32(len(moves)))
		for _, m := range moves {
			e.u16(uint16(m.Src.X))
			e.u16(uint16(m.Src.Y))
			e.u16(uint16(m.Dst.Min.X))
			e.u16(uint16(m.Dst.Min.Y))
			e.u16(uint16(m.Dst.Max.X))
			e.u16(uint16(m.Dst.Max.Y))
			prev.ApplyMove(m)
		}
		countAt := len(e.b)
		e.u32(0)
		n := 0
		for ty := 0; ty < f.Height; ty += tileSize {
			for tx := 0; tx < f.Width; tx += tileSize {
				tw, th := min(tileSize, f.Width-tx), min(tileSize, f.Height-ty)
				if useDirty && !overlapsAny(image.Rect(tx, ty, tx+tw, ty+th), vs.dirty) {
					continue
				}
				if !full && tileEqual(prev, f, tx, ty, tw, th) {
					continue
				}
				n++
				e.u16(uint16(tx))
				e.u16(uint16(ty))
				e.u16(uint16(tw))
				e.u16(uint16(th))
				for y := ty; y < ty+th; y++ {
					off := y*f.Stride + tx*4
					e.b = append(e.b, f.Pix[off:off+tw*4]...)
				}
			}
		}
		binary.LittleEndian.PutUint32(e.b[countAt:], uint32(n))
		if useDirty {
			// prev differs from f only within the dirty regions.
			copyRegions(prev, f, vs.dirty)
		} else {
			vs.prev = cloneFrame(prev, f)
		}
		vs.dirty, vs.moves, vs.dirtyValid = vs.dirty[:0], vs.moves[:0], true
	case reqCloseView:
		delete(views, d.u32())
	case reqPointer:
		haveID := d.u64()
		ps, ok := desk.(rdp.PointerSource)
		if !ok {
			return nil, errors.New("desktop has no pointer")
		}
		st, err := ps.Pointer()
		if err != nil {
			return nil, err
		}
		e.bool(st.Visible)
		e.i32(st.X)
		e.i32(st.Y)
		switch {
		case st.Shape == nil:
			e.u8(0) // default shape
		case st.Shape.ID == haveID:
			e.u8(1) // same shape the client already has
		default:
			s := st.Shape
			e.u8(2)
			e.u64(s.ID)
			e.u16(uint16(s.Width))
			e.u16(uint16(s.Height))
			e.u16(uint16(s.HotX))
			e.u16(uint16(s.HotY))
			e.bool(s.NoAlpha)
			e.bytes(s.BGRA)
			e.bytes(s.And)
			e.bytes(s.Xor)
		}
	case reqKey:
		ev := rdp.KeyEvent{Down: d.bool(), Scancode: d.u8(), Extended: d.bool(), Extended1: d.bool(), Unicode: d.u16(), IsUnicode: d.bool()}
		if d.err != nil {
			return nil, d.err
		}
		desk.Key(ev)
	case reqMouse:
		ev := rdp.MouseEvent{X: d.i32(), Y: d.i32(), NoMove: d.bool(), Button: rdp.MouseButton(d.u8()), Down: d.bool(), Wheel: d.i32(), HWheel: d.i32()}
		if d.err != nil {
			return nil, d.err
		}
		desk.Mouse(ev)
	case reqSync:
		desk.SyncToggles(d.u32())
	case reqClipSeq, reqClipText, reqClipSet:
		cb, ok := desk.(rdp.Clipboard)
		if !ok {
			return nil, errors.New("desktop has no clipboard")
		}
		switch typ {
		case reqClipSeq:
			e.u32(cb.ClipboardSequence())
		case reqClipText:
			text, ok := cb.ClipboardText()
			e.bool(ok)
			e.bytes([]byte(text))
		case reqClipSet:
			seq, err := cb.SetClipboardText(string(d.bytes()))
			if err != nil {
				return nil, err
			}
			e.u32(seq)
		}
	case reqAudio:
		as, ok := desk.(rdp.AudioSource)
		if !ok {
			return nil, errors.New("desktop has no audio")
		}
		pcm, err := as.ReadAudio()
		if err != nil {
			return nil, err
		}
		e.b = append(e.b, pcm...)
	case reqSetSize, reqRestore:
		rz, ok := desk.(rdp.Resizer)
		if !ok {
			return nil, errors.New("desktop can't be resized")
		}
		if typ == reqSetSize {
			w, h := d.i32(), d.i32()
			if d.err != nil {
				return nil, d.err
			}
			return nil, rz.SetSize(w, h)
		}
		return nil, rz.RestoreSize()
	default:
		return nil, fmt.Errorf("unknown request type %d", typ)
	}
	return e.b, d.err
}

// copyRegions copies regions rs of src into dst, which has the same size.
func copyRegions(dst, src *rdp.Frame, rs []image.Rectangle) {
	bounds := image.Rect(0, 0, src.Width, src.Height)
	for _, r := range rs {
		r = r.Intersect(bounds)
		for y := r.Min.Y; y < r.Max.Y; y++ {
			copy(dst.Pix[y*dst.Stride+r.Min.X*4:y*dst.Stride+r.Max.X*4], src.Pix[y*src.Stride+r.Min.X*4:])
		}
	}
}

func overlapsAny(r image.Rectangle, rs []image.Rectangle) bool {
	for _, d := range rs {
		if r.Overlaps(d) {
			return true
		}
	}
	return false
}

func tileEqual(a, b *rdp.Frame, x, y, w, h int) bool {
	n := w * 4
	for yy := y; yy < y+h; yy++ {
		ao := yy*a.Stride + x*4
		bo := yy*b.Stride + x*4
		if !bytes.Equal(a.Pix[ao:ao+n], b.Pix[bo:bo+n]) {
			return false
		}
	}
	return true
}

func cloneFrame(dst, src *rdp.Frame) *rdp.Frame {
	if dst == nil || len(dst.Pix) != src.Height*src.Width*4 {
		dst = &rdp.Frame{Pix: make([]byte, src.Height*src.Width*4)}
	}
	dst.Width, dst.Height, dst.Stride = src.Width, src.Height, src.Width*4
	for y := range src.Height {
		copy(dst.Pix[y*dst.Stride:(y+1)*dst.Stride], src.Pix[y*src.Stride:y*src.Stride+src.Width*4])
	}
	return dst
}

// Client is the service side of a connection to a desktop served with
// Serve. Its methods may be called concurrently; requests are serialized.
type Client struct {
	mu     sync.Mutex
	r      *bufio.Reader
	w      *bufio.Writer
	closer io.Closer
	err    error // sticky transport error
}

// NewClient returns a Client that talks to Serve over rw. Close closes
// rw if it implements io.Closer.
func NewClient(rw io.ReadWriter) *Client {
	c := &Client{r: bufio.NewReaderSize(rw, 256<<10), w: bufio.NewWriterSize(rw, 64<<10)}
	if cl, ok := rw.(io.Closer); ok {
		c.closer = cl
	}
	return c
}

// ErrRemote wraps errors reported by the desktop in the other process,
// as opposed to transport errors.
var ErrRemote = errors.New("remote desktop error")

// Broken reports whether the connection has failed.
func (c *Client) Broken() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err != nil
}

// Close closes the connection.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil {
		c.err = errors.New("deskipc: closed")
	}
	if c.closer != nil {
		return c.closer.Close()
	}
	return nil
}

func (c *Client) call(typ byte, payload []byte) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return nil, c.err
	}
	if err := writeMsg(c.w, typ, payload); err != nil {
		c.err = err
		return nil, err
	}
	status, resp, err := readMsg(c.r)
	if err != nil {
		c.err = err
		return nil, err
	}
	if status != statusOK {
		return nil, fmt.Errorf("%w: %s", ErrRemote, resp)
	}
	return resp, nil
}

// CaptureInto captures the remote screen into mirror, which holds the
// previous capture for view (or is empty for a new view), and returns
// the updated frame. Only changed tiles cross the pipe.
func (c *Client) CaptureInto(view uint32, mirror *rdp.Frame) (*rdp.Frame, error) {
	e := &enc{}
	e.u32(view)
	resp, err := c.call(reqCapture, e.b)
	if err != nil {
		return nil, err
	}
	d := &dec{b: resp}
	w, h := int(d.u32()), int(d.u32())
	if d.err != nil || w <= 0 || h <= 0 || w > 1<<14 || h > 1<<14 {
		return nil, fmt.Errorf("deskipc: bad capture header")
	}
	resized := mirror == nil || mirror.Width != w || mirror.Height != h
	if resized {
		mirror = &rdp.Frame{Width: w, Height: h, Stride: w * 4, Pix: make([]byte, w*h*4)}
	}
	// Exactly the moves and tiles received changed the mirror, so
	// report them (unless the mirror was just reallocated).
	mirror.DirtyValid = !resized
	mirror.Dirty = mirror.Dirty[:0]
	mirror.Moves = mirror.Moves[:0]
	nm := int(d.u32())
	if d.err != nil || nm > 1<<16 {
		return nil, fmt.Errorf("deskipc: bad move count")
	}
	for range nm {
		m := rdp.Move{Src: image.Pt(int(d.u16()), int(d.u16()))}
		m.Dst = image.Rect(int(d.u16()), int(d.u16()), int(d.u16()), int(d.u16()))
		if d.err != nil {
			return nil, d.err
		}
		mirror.ApplyMove(m)
		mirror.Moves = append(mirror.Moves, m)
		mirror.Dirty = append(mirror.Dirty, m.Dst)
	}
	n := int(d.u32())
	if d.err != nil {
		return nil, d.err
	}
	for range n {
		tx, ty, tw, th := int(d.u16()), int(d.u16()), int(d.u16()), int(d.u16())
		if d.err != nil || tx+tw > w || ty+th > h {
			return nil, fmt.Errorf("deskipc: bad tile")
		}
		mirror.Dirty = append(mirror.Dirty, image.Rect(tx, ty, tx+tw, ty+th))
		for y := ty; y < ty+th; y++ {
			copy(mirror.Pix[y*mirror.Stride+tx*4:], d.take(tw*4))
		}
	}
	if d.err != nil {
		return nil, d.err
	}
	return mirror, nil
}

// CloseView releases the remote state for view.
func (c *Client) CloseView(view uint32) {
	e := &enc{}
	e.u32(view)
	c.call(reqCloseView, e.b)
}

// Pointer returns the remote cursor state. have is the shape the caller
// already has (or nil); if the remote shape has the same ID, have is
// returned as the shape without transferring it again.
func (c *Client) Pointer(have *rdp.PointerShape) (rdp.PointerState, error) {
	e := &enc{}
	var haveID uint64
	if have != nil {
		haveID = have.ID
	}
	e.u64(haveID)
	resp, err := c.call(reqPointer, e.b)
	if err != nil {
		return rdp.PointerState{}, err
	}
	d := &dec{b: resp}
	st := rdp.PointerState{Visible: d.bool(), X: d.i32(), Y: d.i32()}
	switch d.u8() {
	case 1:
		st.Shape = have
	case 2:
		s := &rdp.PointerShape{ID: d.u64(), Width: int(d.u16()), Height: int(d.u16()), HotX: int(d.u16()), HotY: int(d.u16()), NoAlpha: d.bool()}
		s.BGRA = nilIfEmpty(d.bytes())
		s.And = nilIfEmpty(d.bytes())
		s.Xor = nilIfEmpty(d.bytes())
		st.Shape = s
	}
	return st, d.err
}

func nilIfEmpty(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return append([]byte(nil), b...)
}

// Key injects a keyboard event.
func (c *Client) Key(ev rdp.KeyEvent) error {
	e := &enc{}
	e.bool(ev.Down)
	e.u8(ev.Scancode)
	e.bool(ev.Extended)
	e.bool(ev.Extended1)
	e.u16(ev.Unicode)
	e.bool(ev.IsUnicode)
	_, err := c.call(reqKey, e.b)
	return err
}

// Mouse injects a mouse event.
func (c *Client) Mouse(ev rdp.MouseEvent) error {
	e := &enc{}
	e.i32(ev.X)
	e.i32(ev.Y)
	e.bool(ev.NoMove)
	e.u8(uint8(ev.Button))
	e.bool(ev.Down)
	e.i32(ev.Wheel)
	e.i32(ev.HWheel)
	_, err := c.call(reqMouse, e.b)
	return err
}

// SyncToggles sets the lock key states.
func (c *Client) SyncToggles(flags uint32) error {
	e := &enc{}
	e.u32(flags)
	_, err := c.call(reqSync, e.b)
	return err
}

// ClipboardSequence returns the remote clipboard sequence number.
func (c *Client) ClipboardSequence() (uint32, error) {
	resp, err := c.call(reqClipSeq, nil)
	if err != nil {
		return 0, err
	}
	d := &dec{b: resp}
	return d.u32(), d.err
}

// ClipboardText returns the remote clipboard text.
func (c *Client) ClipboardText() (string, bool, error) {
	resp, err := c.call(reqClipText, nil)
	if err != nil {
		return "", false, err
	}
	d := &dec{b: resp}
	ok := d.bool()
	text := string(d.bytes())
	return text, ok, d.err
}

// SetClipboardText sets the remote clipboard text.
func (c *Client) SetClipboardText(text string) (uint32, error) {
	e := &enc{}
	e.bytes([]byte(text))
	resp, err := c.call(reqClipSet, e.b)
	if err != nil {
		return 0, err
	}
	d := &dec{b: resp}
	return d.u32(), d.err
}

// SetSize asks the remote desktop to change its resolution.
func (c *Client) SetSize(w, h int) error {
	e := &enc{}
	e.i32(w)
	e.i32(h)
	_, err := c.call(reqSetSize, e.b)
	return err
}

// RestoreSize asks the remote desktop to restore its resolution.
func (c *Client) RestoreSize() error {
	_, err := c.call(reqRestore, nil)
	return err
}

// ReadAudio returns the remote desktop's audio since the last call.
func (c *Client) ReadAudio() ([]byte, error) {
	resp, err := c.call(reqAudio, nil)
	if err != nil {
		return nil, err
	}
	return append([]byte(nil), resp...), nil
}
