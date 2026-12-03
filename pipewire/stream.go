// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package pipewire

import (
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"log"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// This file implements a video consumer: a "client-node" with one
// input port, linked to a producer node, that receives frames in shared
// memory buffers. See NOTES.md for the protocol details this follows.

// Protocol constants (from the PipeWire 1.0 headers).
const (
	coreID       = 0
	clientID     = 1
	nodeID       = 2 // our client-node proxy
	coreVersion  = 4
	nodeVersion  = 5
	invalidID    = 0xFFFFFFFF
	pageSize     = 4096
	activationSz = 2312

	// Core methods and events.
	coreHello        = 1
	corePong         = 3
	coreError        = 4
	coreCreateObject = 6
	evCoreError      = 3
	evCorePing       = 2
	evCoreAddMem     = 6
	evCoreRemoveMem  = 7
	evCoreBoundProps = 8
	clientUpdateProp = 2

	// ClientNode methods and events.
	cnUpdate         = 2
	cnPortUpdate     = 3
	cnSetActive      = 4
	evTransport      = 0
	evCommand        = 4
	evPortSetParam   = 7
	evPortUseBuffers = 8
	evPortSetIO      = 9
	evSetActivation  = 10

	// Param and object IDs.
	paramEnumFormat = 3
	paramFormat     = 4
	paramBuffers    = 5
	paramMeta       = 6
	paramIO         = 7
	objFormat       = 0x40003
	keyMediaType    = 1
	keyMediaSubtype = 2
	keyVideoFormat  = 0x20001
	keyVideoSize    = 0x20003
	keyVideoRate    = 0x20004
	mediaVideo      = 2
	subtypeRaw      = 1

	// Meta types.
	metaHeader      = 1
	metaVideoDamage = 3
	metaCursor      = 5

	ioBuffers       = 1
	statusNeedData  = 1
	statusHaveData  = 2
	chunkCorrupted  = 1
	headerCorrupted = 2 // SPA_META_HEADER_FLAG_CORRUPTED

	dataMemFd = 2
	dataMemID = 4
)

// Video formats (spa_video_format), named by memory byte order.
const (
	FormatRGBx = 7
	FormatBGRx = 8
	FormatRGBA = 11
	FormatBGRA = 12
)

// Frame is a received video frame. Its slices are only valid during the
// Stream's OnFrame callback.
type Frame struct {
	Width, Height int
	Stride        int
	Format        uint32 // FormatBGRx etc.
	Data          []byte // nil if this update carries no pixels (cursor only)

	// Damage lists the regions that changed since the previous frame,
	// or is nil if unknown (treat the whole frame as changed).
	Damage []image.Rectangle

	Cursor *Cursor // nil if the frame has no cursor information
}

// Cursor is cursor metadata.
type Cursor struct {
	Visible    bool
	X, Y       int // hotspot position
	HotX, HotY int

	// Bitmap, if non-nil, is a new cursor image as top-down BGRA with
	// straight alpha, Width*Height*4 bytes.
	Bitmap        []byte
	Width, Height int
}

// Stream is a video stream from another node.
type Stream struct {
	c        *conn
	target   uint32
	onFrame  func(*Frame)
	closed   chan struct{}
	doneOnce sync.Once

	mu         sync.Mutex
	err        error
	mems       map[uint32]memBlock
	maps       [][]byte // mappings to release on Close
	self       uint32   // our node's global ID
	activation []byte
	readfd     int
	targets    []activationTarget
	io         []byte // spa_io_buffers
	buffers    []buffer
	width      int
	height     int
	format     uint32
	formatPOD  []byte // the negotiated Format, echoed back in port updates
	frames     int
}

type memBlock struct {
	fd  int
	typ uint32
}

type activationTarget struct {
	node uint32
	fd   int
	act  []byte
}

type buffer struct {
	metas map[uint32][]byte
	chunk []byte // spa_chunk of data 0
	data  []byte // data 0, mapped
}

// ConnectVideo connects to the PipeWire daemon and starts consuming
// video from node target. onFrame is called (from an internal
// goroutine) for each frame.
func ConnectVideo(target uint32, onFrame func(*Frame)) (*Stream, error) {
	c, err := dial()
	if err != nil {
		return nil, err
	}
	return start(c, target, onFrame)
}

// ConnectVideoFD is like ConnectVideo but uses an existing PipeWire
// connection, such as the one returned by the xdg-desktop-portal's
// OpenPipeWireRemote. It takes ownership of fd.
func ConnectVideoFD(fd int, target uint32, onFrame func(*Frame)) (*Stream, error) {
	c, err := fromFD(fd)
	if err != nil {
		return nil, err
	}
	return start(c, target, onFrame)
}

func start(c *conn, target uint32, onFrame func(*Frame)) (*Stream, error) {
	s := &Stream{
		c: c, target: target, onFrame: onFrame,
		closed: make(chan struct{}), mems: map[uint32]memBlock{},
		self: invalidID, readfd: -1,
	}
	go c.readLoop(s.handle)
	if err := s.setup(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func dict(w *builder, kv ...string) {
	w.openStruct()
	w.int(int32(len(kv) / 2))
	for _, s := range kv {
		w.str(s)
	}
	w.close()
}

func (s *Stream) setup() error {
	c := s.c
	if err := c.send(coreID, coreHello, nil, func(w *builder) { w.int(coreVersion) }); err != nil {
		return err
	}
	if err := c.send(clientID, clientUpdateProp, nil, func(w *builder) {
		dict(w, "application.name", "yardparty")
	}); err != nil {
		return err
	}
	if err := c.send(coreID, coreCreateObject, nil, func(w *builder) {
		w.str("client-node")
		w.str("PipeWire:Interface:ClientNode")
		w.int(nodeVersion)
		dict(w,
			"node.name", "yardparty",
			"media.name", "yardparty",
			"media.type", "Video",
			"media.category", "Capture",
			"media.role", "Screen",
			"media.class", "Stream/Input/Video",
			"stream.is-live", "true",
			"node.want-driver", "true",
			"node.target", strconv.FormatUint(uint64(s.target), 10),
			"node.autoconnect", "true",
			"node.dont-reconnect", "true",
		)
		w.int(nodeID)
	}); err != nil {
		return err
	}
	// Node info: one input port, RT|ASYNC flags as pw_stream uses.
	if err := c.send(nodeID, cnUpdate, nil, func(w *builder) {
		w.int(2) // change_mask: INFO
		w.int(0) // n_params
		w.openStruct()
		w.int(1)     // max_input_ports
		w.int(0)     // max_output_ports
		w.long(1)    // change_mask: FLAGS
		w.long(0x41) // flags: RT | ASYNC
		w.int(0)     // n_items
		w.int(0)     // n_info_params
		w.close()
	}); err != nil {
		return err
	}
	return s.portUpdate()
}

// enumFormat appends our EnumFormat: raw video in the 32-bit RGB
// formats, any size and frame rate, with no modifier so the producer
// picks shared memory rather than DMA-BUF.
func enumFormat(w *builder) {
	w.openObject(objFormat, paramEnumFormat)
	w.prop(keyMediaType, 0)
	w.id(mediaVideo)
	w.prop(keyMediaSubtype, 0)
	w.id(subtypeRaw)
	w.prop(keyVideoFormat, 0)
	w.choice(choiceEnum, podID, u32Body(FormatBGRx), u32Body(FormatBGRx), u32Body(FormatBGRA), u32Body(FormatRGBx), u32Body(FormatRGBA))
	w.prop(keyVideoSize, 0)
	w.choice(choiceRange, podRectangle, rectBody(1920, 1080), rectBody(1, 1), rectBody(16384, 16384))
	w.prop(keyVideoRate, 0)
	w.choice(choiceRange, podFraction, rectBody(0, 1), rectBody(0, 1), rectBody(1000, 1))
	w.close()
}

// portUpdate sends our input port's params and info, including the
// negotiated format if there is one.
func (s *Stream) portUpdate() error {
	s.mu.Lock()
	format := s.formatPOD
	s.mu.Unlock()
	return s.c.send(nodeID, cnPortUpdate, nil, func(w *builder) {
		w.int(0) // direction: input
		w.int(0) // port_id
		w.int(3) // change_mask: PARAMS | INFO
		n := 1
		if format != nil {
			n = 2
		}
		w.int(int32(n))
		enumFormat(w)
		if format != nil {
			w.b = append(w.b, format...)
		}
		w.openStruct()
		w.long(0xF) // change_mask: FLAGS | RATE | PROPS | PARAMS
		w.long(0)   // flags
		w.int(0)    // rate num
		w.int(1)    // rate denom
		w.int(1)    // n_items
		w.str("port.name")
		w.str("input_0")
		formatFlags := int32(4) // WRITE
		if format != nil {
			formatFlags = 6 // READWRITE
		}
		w.int(5)
		w.id(paramEnumFormat)
		w.int(2) // READ
		w.id(paramMeta)
		w.int(0)
		w.id(paramIO)
		w.int(2)
		w.id(paramFormat)
		w.int(formatFlags)
		w.id(paramBuffers)
		w.int(0)
		w.close()
	})
}

// Close stops the stream.
func (s *Stream) Close() error {
	s.doneOnce.Do(func() {
		close(s.closed)
		s.c.fail(errors.New("closed"))
	})
	return nil
}

// Err returns the error that stopped the stream, if any.
func (s *Stream) Err() error {
	if err := s.c.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// mapRegion maps size bytes at offset of mem block id.
func (s *Stream) mapRegion(id uint32, offset, size uint32, prot int) ([]byte, error) {
	m, ok := s.mems[id]
	if !ok {
		return nil, fmt.Errorf("pipewire: unknown mem id %d", id)
	}
	aoff := offset &^ (pageSize - 1)
	start := offset - aoff
	msize := (start + size + pageSize - 1) &^ (pageSize - 1)
	b, err := unix.Mmap(m.fd, int64(aoff), int(msize), prot, unix.MAP_SHARED)
	if err != nil {
		return nil, fmt.Errorf("pipewire: mapping mem %d: %w", id, err)
	}
	s.maps = append(s.maps, b)
	return b[start : start+size], nil
}

func (s *Stream) setErr(err error) {
	s.mu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.mu.Unlock()
	log.Printf("pipewire: %v", err)
	s.Close()
}

// handle processes a message from the server. It runs on the read
// goroutine.
func (s *Stream) handle(m *message) {
	f, err := m.body.fields()
	if err != nil {
		s.setErr(err)
		return
	}
	argInt := func(i int) uint32 {
		if i >= len(f) {
			return invalidID
		}
		v, _ := f[i].asInt()
		return uint32(v)
	}
	argFD := func(i int) int {
		if i >= len(f) {
			return -1
		}
		v, _ := f[i].asLong()
		if uint32(v) == invalidID || int(v) >= len(m.fds) || v < 0 {
			return -1
		}
		fd := m.fds[v]
		m.fds[v] = -1 // taken
		return fd
	}
	defer func() {
		for _, fd := range m.fds {
			if fd >= 0 {
				unix.Close(fd)
			}
		}
	}()
	switch m.id {
	case coreID:
		switch m.op {
		case evCorePing:
			id, seq := argInt(0), argInt(1)
			s.c.send(coreID, corePong, nil, func(w *builder) { w.int(int32(id)); w.int(int32(seq)) })
		case evCoreError:
			id, res := argInt(0), int32(argInt(2))
			msg := ""
			if len(f) > 3 {
				msg, _ = f[3].asString()
			}
			if id == nodeID || id == coreID {
				s.setErr(fmt.Errorf("server error on object %d: %d: %s", id, res, msg))
			}
		case evCoreAddMem:
			id, typ, fd := argInt(0), argInt(1), argFD(2)
			if fd >= 0 {
				s.mu.Lock()
				if old, ok := s.mems[id]; ok {
					unix.Close(old.fd)
				}
				s.mems[id] = memBlock{fd: fd, typ: typ}
				s.mu.Unlock()
			}
		case evCoreRemoveMem:
			id := argInt(0)
			s.mu.Lock()
			if old, ok := s.mems[id]; ok {
				unix.Close(old.fd)
				delete(s.mems, id)
			}
			s.mu.Unlock()
		case evCoreBoundProps:
			if argInt(0) == nodeID {
				s.mu.Lock()
				s.self = argInt(1)
				s.mu.Unlock()
			}
		}
	case nodeID:
		s.handleNode(m.op, f, argInt, argFD)
	}
}

func (s *Stream) handleNode(op uint32, f []pod, argInt func(int) uint32, argFD func(int) int) {
	switch op {
	case evTransport:
		readfd, writefd := argFD(0), argFD(1)
		if writefd >= 0 {
			unix.Close(writefd) // only written by driving nodes
		}
		s.mu.Lock()
		act, err := s.mapRegion(argInt(2), argInt(3), argInt(4), unix.PROT_READ|unix.PROT_WRITE)
		if err == nil && len(act) < activationSz {
			err = errors.New("activation record too small")
		}
		if err != nil {
			s.mu.Unlock()
			s.setErr(err)
			return
		}
		s.activation = act
		s.readfd = readfd
		s.mu.Unlock()
		go s.dataLoop(readfd)
		s.c.send(nodeID, cnSetActive, nil, func(w *builder) { w.boolean(true) })
	case evCommand:
		// Start, Pause and Suspend need no action: the data loop
		// handles whatever the driver sends.
	case evPortSetParam:
		if argInt(2) != paramFormat || len(f) < 5 {
			return
		}
		s.setFormat(f[4])
		if err := s.portUpdate(); err != nil {
			s.setErr(err)
		}
	case evPortUseBuffers:
		if err := s.useBuffers(f); err != nil {
			s.setErr(err)
		}
	case evPortSetIO:
		if argInt(3) != ioBuffers {
			return
		}
		memID := argInt(4)
		s.mu.Lock()
		defer s.mu.Unlock()
		if memID == invalidID {
			s.io = nil
			return
		}
		io, err := s.mapRegion(memID, argInt(5), argInt(6), unix.PROT_READ|unix.PROT_WRITE)
		if err != nil || len(io) < 8 {
			log.Printf("pipewire: mapping io area: %v", err)
			return
		}
		s.io = io
	case evSetActivation:
		node, fd, memID := argInt(0), argFD(1), argInt(2)
		s.mu.Lock()
		defer s.mu.Unlock()
		if memID == invalidID {
			for i, t := range s.targets {
				if t.node == node {
					unix.Close(t.fd)
					s.targets = append(s.targets[:i], s.targets[i+1:]...)
					break
				}
			}
			if fd >= 0 {
				unix.Close(fd)
			}
			return
		}
		if node == s.self || fd < 0 {
			// Our own activation: nothing to signal.
			if fd >= 0 {
				unix.Close(fd)
			}
			return
		}
		act, err := s.mapRegion(memID, argInt(3), argInt(4), unix.PROT_READ|unix.PROT_WRITE)
		if err != nil || len(act) < activationSz {
			log.Printf("pipewire: mapping activation of node %d: %v", node, err)
			unix.Close(fd)
			return
		}
		s.targets = append(s.targets, activationTarget{node: node, fd: fd, act: act})
	}
}

// setFormat records the negotiated format.
func (s *Stream) setFormat(p pod) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.typ != podObject {
		s.formatPOD = nil
		s.width, s.height, s.format = 0, 0, 0
		return
	}
	_, _, props, err := p.object()
	if err != nil {
		return
	}
	for _, pr := range props {
		_, vals := pr.value.choiceValues()
		if len(vals) == 0 {
			continue
		}
		v := vals[0]
		switch pr.key {
		case keyVideoFormat:
			s.format = v.u32At(0)
		case keyVideoSize:
			s.width, s.height = int(v.u32At(0)), int(v.u32At(4))
		}
	}
	// Re-encode the POD so it can be echoed in port updates.
	var w builder
	w.header(uint32(len(p.body)), p.typ)
	w.b = append(w.b, p.body...)
	w.pad()
	s.formatPOD = w.b
	log.Printf("pipewire: negotiated format %d, %dx%d", s.format, s.width, s.height)
}

func (s *Stream) useBuffers(f []pod) error {
	i := 4
	next := func() uint32 {
		if i >= len(f) {
			i++
			return 0
		}
		v, _ := f[i].asInt()
		i++
		return uint32(v)
	}
	n := int(next())
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buffers = nil
	for range n {
		memID, off, size := next(), next(), next()
		region, err := s.mapRegion(memID, off, size, unix.PROT_READ|unix.PROT_WRITE)
		if err != nil {
			return err
		}
		b := buffer{metas: map[uint32][]byte{}}
		pos := 0
		nMetas := int(next())
		for range nMetas {
			typ, msize := next(), int(next())
			if pos+msize <= len(region) {
				b.metas[typ] = region[pos : pos+msize]
			}
			pos += (msize + 7) &^ 7
		}
		nDatas := int(next())
		for j := range nDatas {
			dtype, data, _, mapoffset, maxsize := next(), next(), next(), next(), next()
			if j > 0 {
				continue
			}
			if pos+16 <= len(region) {
				b.chunk = region[pos : pos+16]
			}
			switch dtype {
			case dataMemID:
				mb, ok := s.mems[data]
				if !ok || mb.typ != dataMemFd {
					return fmt.Errorf("unsupported buffer memory (mem %d type %d)", data, mb.typ)
				}
				d, err := s.mapRegion(data, mapoffset, maxsize, unix.PROT_READ)
				if err != nil {
					return err
				}
				b.data = d
			case 1: // MemPtr: inside the region
				if int(data)+int(maxsize) <= len(region) {
					b.data = region[data : data+maxsize]
				}
			default:
				return fmt.Errorf("unsupported buffer data type %d", dtype)
			}
		}
		if i > len(f) {
			return errors.New("short port_use_buffers")
		}
		s.buffers = append(s.buffers, b)
	}
	return nil
}

func monotonicNS() uint64 {
	var ts unix.Timespec
	unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts)
	return uint64(ts.Nano())
}

func put32(b []byte, off int, v uint32) {
	atomic.StoreUint32((*uint32)(unsafe.Pointer(&b[off])), v)
}

// dataLoop runs the node's part of each graph cycle: when woken, it
// consumes the frame in the io area (if any) and signals the driver.
func (s *Stream) dataLoop(fd int) {
	defer unix.Close(fd)
	var b [8]byte
	pfd := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for {
		select {
		case <-s.closed:
			return
		default:
		}
		n, err := unix.Poll(pfd, 250)
		if err == unix.EINTR || n == 0 {
			continue
		}
		if err != nil {
			s.setErr(fmt.Errorf("poll: %w", err))
			return
		}
		if _, err := unix.Read(fd, b[:]); err != nil {
			if err == unix.EAGAIN || err == unix.EINTR {
				continue
			}
			s.setErr(fmt.Errorf("reading eventfd: %w", err))
			return
		}
		s.process()
	}
}

func (s *Stream) process() {
	s.mu.Lock()
	a := s.activation
	put32(a, 0, 2) // status = AWAKE
	binary.LittleEndian.PutUint64(a[40:], monotonicNS())
	put32(a, 4, binary.LittleEndian.Uint32(a[4:])&^2) // clear pending_sync
	var fr *Frame
	if io := s.io; io != nil {
		st := int32(binary.LittleEndian.Uint32(io))
		id := binary.LittleEndian.Uint32(io[4:])
		if st == statusHaveData && int(id) < len(s.buffers) {
			fr = s.frame(&s.buffers[id])
		}
		put32(io, 0, statusNeedData)
	}
	// The frame must be consumed before the producer's next cycle,
	// which can't start until we signal the driver below.
	if fr != nil && s.onFrame != nil {
		s.onFrame(fr)
	}
	put32(a, 8, 3) // state[0].status = NEED_DATA | HAVE_DATA
	now := monotonicNS()
	put32(a, 0, 3) // status = FINISHED
	binary.LittleEndian.PutUint64(a[48:], now)
	for _, t := range s.targets {
		if atomic.AddInt32((*int32)(unsafe.Pointer(&t.act[16])), -1) == 0 {
			put32(t.act, 0, 1) // TRIGGERED
			binary.LittleEndian.PutUint64(t.act[32:], now)
			var one [8]byte
			binary.LittleEndian.PutUint64(one[:], 1)
			unix.Write(t.fd, one[:])
		}
	}
	s.mu.Unlock()
}

// frame describes buffer b as a Frame. s.mu must be held.
func (s *Stream) frame(b *buffer) *Frame {
	fr := &Frame{Width: s.width, Height: s.height, Format: s.format}
	if b.chunk != nil && b.data != nil {
		off := binary.LittleEndian.Uint32(b.chunk) % uint32(len(b.data))
		size := min(binary.LittleEndian.Uint32(b.chunk[4:]), uint32(len(b.data))-off)
		stride := int(int32(binary.LittleEndian.Uint32(b.chunk[8:])))
		flags := binary.LittleEndian.Uint32(b.chunk[12:])
		if size > 0 && flags&chunkCorrupted == 0 && stride > 0 && int(size) >= stride*(s.height-1)+s.width*4 {
			fr.Data = b.data[off : off+size]
			fr.Stride = stride
		}
	}
	if h := b.metas[metaHeader]; len(h) >= 4 && binary.LittleEndian.Uint32(h)&headerCorrupted != 0 {
		fr.Data = nil
	}
	if d := b.metas[metaVideoDamage]; d != nil && fr.Data != nil {
		for o := 0; o+16 <= len(d); o += 16 {
			x, y := int(int32(binary.LittleEndian.Uint32(d[o:]))), int(int32(binary.LittleEndian.Uint32(d[o+4:])))
			w, h := int(binary.LittleEndian.Uint32(d[o+8:])), int(binary.LittleEndian.Uint32(d[o+12:]))
			if w == 0 || h == 0 {
				break
			}
			fr.Damage = append(fr.Damage, image.Rect(x, y, x+w, y+h))
		}
	}
	if c := b.metas[metaCursor]; len(c) >= 28 {
		fr.Cursor = parseCursor(c)
	}
	s.frames++
	return fr
}

func parseCursor(c []byte) *Cursor {
	id := binary.LittleEndian.Uint32(c)
	if id == 0 {
		return nil // no cursor information in this frame
	}
	i32 := func(o int) int { return int(int32(binary.LittleEndian.Uint32(c[o:]))) }
	cur := &Cursor{Visible: true, X: i32(8), Y: i32(12), HotX: i32(16), HotY: i32(20)}
	bo := int(binary.LittleEndian.Uint32(c[24:]))
	if bo == 0 || bo+20 > len(c) {
		return cur
	}
	bm := c[bo:]
	format := binary.LittleEndian.Uint32(bm)
	w, h := int(binary.LittleEndian.Uint32(bm[4:])), int(binary.LittleEndian.Uint32(bm[8:]))
	stride, po := int(int32(binary.LittleEndian.Uint32(bm[12:]))), int(binary.LittleEndian.Uint32(bm[16:]))
	if format == 0 {
		return cur // no new bitmap
	}
	if po == 0 || w == 0 || h == 0 {
		cur.Visible = false
		return cur
	}
	if stride < w*4 || po+stride*(h-1)+w*4 > len(bm) {
		return cur
	}
	out := make([]byte, w*h*4)
	for y := range h {
		row := bm[po+y*stride : po+y*stride+w*4]
		copy(out[y*w*4:], row)
	}
	if format == FormatRGBA || format == FormatRGBx {
		for i := 0; i < len(out); i += 4 {
			out[i], out[i+2] = out[i+2], out[i]
		}
	}
	cur.Bitmap, cur.Width, cur.Height = out, w, h
	return cur
}

// waitReady waits until the stream has received its first frame or
// fails.
func (s *Stream) waitReady(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := s.Err(); err != nil {
			return err
		}
		s.mu.Lock()
		n := s.frames
		s.mu.Unlock()
		if n > 0 {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return errors.New("pipewire: timed out waiting for the first frame")
}
