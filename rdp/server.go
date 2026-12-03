// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package rdp

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// sendBufferSize is the TCP send buffer size for client connections.
// It bounds the latency added by queued output to about
// sendBufferSize/bandwidth (about 170ms at 6 MB/s), at the cost of capping
// throughput at sendBufferSize/RTT on high-latency links.
const sendBufferSize = 1 << 20

// Server is an RDP server that shares a Desktop with clients.
type Server struct {
	// TLSConfig is the TLS configuration used to secure connections. It
	// must contain a certificate or a GetCertificate func, which may use
	// ClientHelloInfo.Conn.RemoteAddr to pick a certificate per client.
	TLSConfig *tls.Config

	// NLA, if non-nil, enables Network Level Authentication (CredSSP)
	// for clients that support it. Clients that don't fall back to
	// TLS-only security, with credentials in the Client Info PDU.
	NLA Authenticator

	// NewSession authenticates a client and returns the desktop it
	// should see. Returning an error rejects the connection.
	NewSession func(*ConnInfo) (Desktop, error)

	// FrameInterval is the minimum time between screen captures. If zero,
	// 33ms is used.
	FrameInterval time.Duration

	// Logf, if non-nil, receives log output. Otherwise log.Printf is used.
	Logf func(format string, args ...any)

	// Verbose enables protocol-level debug logging.
	Verbose bool

	// Experiment is a comma-separated list of debugging knobs.
	Experiment string
}

func (s *Server) exp(name string) bool {
	for _, e := range strings.Split(s.Experiment, ",") {
		if e == name {
			return true
		}
	}
	return false
}

func (s *Server) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	} else {
		log.Printf(format, args...)
	}
}

// Serve accepts connections on ln and serves each in its own goroutine.
func (s *Server) Serve(ln net.Listener) error {
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go func() {
			err := s.ServeConn(c)
			if err != nil && !errors.Is(err, io.EOF) {
				s.logf("rdp: %v: %v", c.RemoteAddr(), err)
			} else {
				s.logf("rdp: %v: closed", c.RemoteAddr())
			}
		}()
	}
}

// conn is the state of one client connection.
type conn struct {
	s      *Server
	raw    net.Conn
	tc     *tls.Conn
	br     *bufio.Reader
	wmu    sync.Mutex // guards writes to tc
	userID uint16

	shareID uint32
	sp      sessionParams
	desk    Desktop
	nla     *nlaResult // non-nil if the client authenticated with NLA

	vchans map[uint16]*vchannel // static virtual channels by MCS channel ID
	clip   *cliprdr             // non-nil if clipboard sharing is active
	snd    *rdpsnd              // non-nil if audio output is active
	ctx    context.Context      // canceled when the connection ends
	dvc    *dvcManager          // non-nil if dynamic channels are active
	gfx    *gfxHandler          // non-nil if the graphics pipeline is offered
	early  uint16               // client's earlyCapabilityFlags

	demandedBPP int          // color depth in our Demand Active
	disp        *dispHandler // non-nil if Display Control is offered

	multifragMax uint32 // client's fast-path reassembly limit

	// Cursor state, owned by the frame loop except for lastMouse*, which
	// the read loop updates under mu.
	pt pointerTracker

	// reactivated receives a value each time the client finishes
	// connection finalization after a Deactivation-Reactivation
	// sequence (a desktop size change).
	reactivated chan struct{}

	// ackWake receives a value when the client acknowledges a GFX
	// frame; the frame loop only listens while throttled.
	ackWake chan struct{}

	reactivating atomic.Bool // for debug logging

	mu         sync.Mutex
	lastMouse  time.Time // when the client last sent mouse input
	lastMouseX int
	lastMouseY int
	suppressed bool // client asked us to stop sending output
	refresh    bool // client asked for a full refresh
	wake       chan struct{}
}

func (c *conn) vlogf(format string, args ...any) {
	if c.s.Verbose {
		c.s.logf("rdp: %v: "+format, append([]any{c.raw.RemoteAddr()}, args...)...)
	}
}

func (c *conn) write(b []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err := c.tc.Write(b)
	return err
}

// writeIO sends an MCS SendDataIndication on the I/O channel.
func (c *conn) writeIO(b []byte) error {
	return c.write(x224Data(sendDataIndication(ioChannelID, b)))
}

func (c *conn) writeData(pduType2 uint8, payload []byte) error {
	return c.writeIO(shareData(c.shareID, pduType2, payload))
}

// readMCS reads the next slow-path PDU and decodes it as a DomainMCSPDU.
func (c *conn) readMCS() (*domainPDU, error) {
	p, err := readTPKT(c.br)
	if err != nil {
		return nil, err
	}
	p, err = parseX224Data(p)
	if err != nil {
		return nil, err
	}
	return parseDomainPDU(p)
}

// ServeConn serves a single client connection until it disconnects.
func (s *Server) ServeConn(nc net.Conn) error {
	defer nc.Close()
	c := &conn{s: s, raw: nc, shareID: 0x103EA, wake: make(chan struct{}, 1), reactivated: make(chan struct{}, 1), ackWake: make(chan struct{}, 1)}
	// Keep the kernel send buffer small so that a slow link pushes back
	// on the frame loop quickly (and skipped frames merge into the next
	// one) instead of queueing seconds of frames. Clients like the
	// macOS Windows App suspend GFX frame acknowledgements, leaving TCP
	// as the only flow control.
	if tc, ok := nc.(*net.TCPConn); ok {
		tc.SetWriteBuffer(sendBufferSize)
		tc.SetNoDelay(true)
	}
	err := c.serve()
	if c.disp != nil {
		c.disp.close()
	}
	if c.desk != nil {
		c.desk.Close()
	}
	if c.nla != nil {
		c.nla.ctx.Close()
	}
	return err
}

func (c *conn) serve() error {
	nc := c.raw
	nc.SetDeadline(time.Now().Add(30 * time.Second))

	// X.224 connection request and security negotiation.
	p, err := readTPKT(nc)
	if err != nil {
		return err
	}
	cr, err := parseConnectionRequest(p)
	if err != nil {
		return err
	}
	c.vlogf("connection request: cookie=%q protocols=%#x", cr.cookie, cr.protocols)
	var selected uint32
	switch {
	case !cr.hasNegReq:
	case c.s.NLA != nil && cr.protocols&protocolHybrid != 0:
		selected = protocolHybrid
	case cr.protocols&protocolSSL != 0:
		selected = protocolSSL
	}
	if selected == 0 {
		code := uint32(negFailSSLRequired)
		if cr.protocols&protocolHybrid != 0 {
			code = negFailSSLNotAllowed
		}
		nc.Write(connectionFailure(code))
		return fmt.Errorf("no supported security protocol (client requested %#x)", cr.protocols)
	}
	if _, err := nc.Write(connectionConfirm(selected)); err != nil {
		return err
	}
	// Record which certificate the handshake presents; CredSSP binds to
	// its public key.
	cfg := c.s.TLSConfig.Clone()
	var presented *tls.Certificate
	if get := cfg.GetCertificate; get != nil {
		cfg.GetCertificate = func(hi *tls.ClientHelloInfo) (*tls.Certificate, error) {
			cert, err := get(hi)
			presented = cert
			return cert, err
		}
	}
	c.tc = tls.Server(nc, cfg)
	if err := c.tc.Handshake(); err != nil {
		return fmt.Errorf("TLS handshake: %w", err)
	}
	if presented == nil {
		if len(cfg.Certificates) == 0 {
			return errors.New("no TLS certificate")
		}
		presented = &cfg.Certificates[0]
	}
	c.br = bufio.NewReaderSize(c.tc, 64<<10)
	if selected == protocolHybrid {
		pub, err := subjectPublicKey(presented.Certificate[0])
		if err != nil {
			return err
		}
		c.nla, err = credSSP(c.br, c.tc, c.s.NLA, pub, c.vlogf)
		if err != nil {
			return err
		}
		c.vlogf("NLA complete: domain=%q user=%q", c.nla.domain, c.nla.user)
	}

	// MCS Connect Initial with GCC client data.
	p, err = readTPKT(c.br)
	if err != nil {
		return err
	}
	if p, err = parseX224Data(p); err != nil {
		return err
	}
	blocks, err := parseConnectInitial(p)
	if err != nil {
		return err
	}
	cd, err := parseClientData(blocks)
	if err != nil {
		return err
	}
	c.vlogf("client: name=%q build=%d size=%dx%d channels=%v depths=%#x early=%#x",
		cd.clientName, cd.clientBuild, cd.width, cd.height, cd.channels, cd.supportedColorDepths, cd.earlyCapabilityFlags)
	c.userID = uint16(firstVChannelID + len(cd.channels))
	c.early = cd.earlyCapabilityFlags
	c.vchans = make(map[uint16]*vchannel)
	for i, name := range cd.channels {
		id := uint16(firstVChannelID + i)
		c.vchans[id] = &vchannel{name: name, id: id, options: cd.channelOpts[i]}
	}
	if err := c.write(x224Data(connectResponse(serverData(cr.protocols, len(cd.channels))))); err != nil {
		return err
	}

	// Erect domain, attach user and channel joins, until the client sends
	// its Client Info PDU.
	var info *clientInfo
	for info == nil {
		d, err := c.readMCS()
		if err != nil {
			return err
		}
		switch d.choice {
		case mcsErectDomainRequest:
		case mcsAttachUserRequest:
			if err := c.write(x224Data(attachUserConfirm(c.userID))); err != nil {
				return err
			}
		case mcsChannelJoinRequest:
			c.vlogf("channel join %d", d.channelID)
			if err := c.write(x224Data(channelJoinConfirm(c.userID, d.channelID))); err != nil {
				return err
			}
		case mcsSendDataRequest:
			if d.channelID != ioChannelID {
				continue
			}
			if info, err = parseClientInfo(d.data); err != nil {
				return err
			}
		case mcsDisconnectProviderUlt:
			return io.EOF
		}
	}
	c.vlogf("client info: domain=%q user=%q haspass=%v flags=%#x", info.domain, info.user, info.password != "", info.flags)

	ci := &ConnInfo{
		RemoteAddr: nc.RemoteAddr(),
		ClientName: cd.clientName,
		Domain:     info.domain,
		User:       info.user,
		Password:   info.password,
		Width:      cd.width,
		Height:     cd.height,
	}
	if c.nla != nil {
		ci.NLA = c.nla.ctx
		ci.Domain, ci.User, ci.Password = c.nla.domain, c.nla.user, c.nla.password
	}
	desk, err := c.s.NewSession(ci)
	if err != nil {
		c.write(x224Data(disconnectProviderUltimatum()))
		return fmt.Errorf("session rejected for user %q: %w", info.user, err)
	}
	c.desk = desk
	c.s.logf("rdp: %v: session started for user %q (client %q)", nc.RemoteAddr(), info.user, cd.clientName)

	if err := c.writeIO(licenseValidClient()); err != nil {
		return err
	}

	frame, err := desk.Capture()
	if err != nil {
		return fmt.Errorf("initial capture: %w", err)
	}
	c.sp = sessionParams{width: frame.Width, height: frame.Height, bpp: chooseBPP(cd)}
	c.demandedBPP = c.sp.bpp
	c.sp.advCodecs = c.s.exp("advcodecs")
	switch {
	case c.s.exp("bpp16"):
		c.sp.bpp = 16
	case c.s.exp("bpp24"):
		c.sp.bpp = 24
	}
	if err := c.writeIO(demandActive(c.shareID, c.sp)); err != nil {
		return err
	}
	nc.SetDeadline(time.Time{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.ctx = ctx
	errc := make(chan error, 2)
	activated := make(chan struct{})
	frameDone := make(chan struct{})
	go func() {
		defer close(frameDone)
		select {
		case <-activated:
		case <-ctx.Done():
			return
		}
		errc <- c.frameLoop(ctx)
	}()
	go func() { errc <- c.readLoop(activated) }()
	err = <-errc
	cancel()
	nc.Close()
	// The frame loop uses the desktop's capture buffers, so it must exit
	// before ServeConn closes the desktop.
	<-frameDone
	return err
}

func chooseBPP(cd *clientData) int {
	// RNS_UD_CS_SUPPORT_DYNVC_GFX_PROTOCOL: the graphics pipeline needs a
	// 32bpp session. The macOS Windows App, set to 16-bit color, fails
	// GFX caps negotiation ("Pixel format 0 is not supported") otherwise.
	gfx := cd.earlyCapabilityFlags&0x0100 != 0
	switch {
	case cd.supportedColorDepths&rnsUD32BPPSupport != 0 && (gfx || cd.earlyCapabilityFlags&rnsUDCSWant32BPPSession != 0):
		return 32
	case cd.supportedColorDepths&rnsUD24BPPSupport != 0:
		return 24
	default:
		return 16
	}
}

// readLoop handles client PDUs after the Demand Active has been sent. It
// closes activated once the connection finalization sequence completes.
func (c *conn) readLoop(activated chan struct{}) error {
	sink := deskSink{c}
	isActive := false
	for {
		p, fast, hdr, err := readPDU(c.br)
		if err != nil {
			return err
		}
		if c.reactivating.Load() {
			c.vlogf("reactivating: got PDU fast=%v len=%d", fast, len(p))
		}
		if fast {
			if err := parseFastPathInput(hdr, p, sink); err != nil {
				return err
			}
			continue
		}
		if p, err = parseX224Data(p); err != nil {
			return err
		}
		d, err := parseDomainPDU(p)
		if err != nil {
			return err
		}
		if d.choice == mcsDisconnectProviderUlt {
			return io.EOF
		}
		if d.choice != mcsSendDataRequest {
			continue
		}
		if d.channelID != ioChannelID {
			if vc := c.vchans[d.channelID]; vc != nil {
				if err := vc.receive(d.data); err != nil {
					return err
				}
			}
			continue
		}
		r := &reader{b: d.data}
		r.u16() // totalLength
		pduType := r.u16() & 0xF
		r.u16() // pduSource
		if r.err != nil {
			return r.err
		}
		switch pduType {
		case pduTypeConfirmActive:
			ca, err := parseConfirmActive(r.b)
			if err != nil {
				return err
			}
			c.vlogf("confirm active: bpp=%d size=%dx%d inputFlags=%#x multifrag=%d pointerCache=%d", ca.bpp, ca.width, ca.height, ca.inputFlags, ca.multifragMax, ca.pointerCache)
			c.multifragMax = ca.multifragMax
			// The client may confirm a different color depth than we
			// demanded (the macOS Windows App confirms 16 when it plans
			// to use the graphics pipeline); legacy bitmaps must use it.
			if (ca.bpp == 16 || ca.bpp == 24 || ca.bpp == 32) && ca.bpp != c.sp.bpp {
				c.vlogf("client confirmed %dbpp instead of %d", ca.bpp, c.sp.bpp)
				c.sp.bpp = ca.bpp
			}
			c.vlogf("client codecs: %v surfaceCmds=%#x caps=%v", ca.codecs, ca.surfaceCmds, ca.capsSeen)
			c.pt.cache.size = min(max(ca.pointerCache, 1), 25)
		case pduTypeData:
			r.u32() // shareId
			r.u8()  // pad
			r.u8()  // streamId
			r.u16() // uncompressedLength
			pt2 := r.u8()
			r.u8()  // compressedType
			r.u16() // compressedLength
			if r.err != nil {
				return r.err
			}
			done, err := c.handleData(pt2, r.b, sink)
			if err != nil {
				return err
			}
			switch {
			case done && !isActive:
				isActive = true
				if err := c.startChannels(); err != nil {
					return err
				}
				close(activated)
			case done:
				select {
				case c.reactivated <- struct{}{}:
				default:
				}
			}
		}
	}
}

// handleData handles a share data PDU. It reports done=true when the
// client's Font List PDU (the end of connection finalization) arrives.
func (c *conn) handleData(pt2 uint8, p []byte, sink deskSink) (done bool, err error) {
	r := &reader{b: p}
	switch pt2 {
	case pduType2Synchronize:
		return false, c.writeData(pduType2Synchronize, synchronizePDU())
	case pduType2Control:
		switch r.u16() {
		case ctrlActionCooperate:
			return false, c.writeData(pduType2Control, controlPDU(ctrlActionCooperate, 0, 0))
		case ctrlActionRequestControl:
			return false, c.writeData(pduType2Control, controlPDU(ctrlActionGrantedControl, c.userID, serverChannelID))
		}
	case pduType2FontList:
		if err := c.writeData(pduType2FontMap, fontMapPDU()); err != nil {
			return false, err
		}
		c.vlogf("connection finalized")
		return true, nil
	case pduType2Input:
		return false, parseSlowPathInput(p, sink)
	case pduType2RefreshRect:
		c.mu.Lock()
		c.refresh = true
		c.mu.Unlock()
		c.poke()
	case pduType2SuppressOutput:
		allow := r.u8() != 0
		c.mu.Lock()
		c.suppressed = !allow
		c.refresh = c.refresh || allow
		c.mu.Unlock()
		c.vlogf("suppress output: %v", !allow)
		c.poke()
	case pduType2ShutdownRequest:
		return false, io.EOF
	default:
		c.vlogf("ignoring data PDU type %d", pt2)
	}
	return false, nil
}

// startChannels starts the virtual channel protocols the server supports
// once the connection is active.
func (c *conn) startChannels() error {
	for _, vc := range c.vchans {
		switch vc.name {
		case "cliprdr":
			if cb, ok := c.desk.(Clipboard); ok {
				c.clip = newCliprdr(c, vc, cb)
				if err := c.clip.start(); err != nil {
					return err
				}
			}
		case "rdpsnd":
			if src, ok := c.desk.(AudioSource); ok && !c.s.exp("noaudio") {
				c.snd = newRdpsnd(c, vc, src)
				if err := c.snd.begin(); err != nil {
					return err
				}
			}
		case "drdynvc":
			c.dvc = newDVCManager(c, vc)
			// RNS_UD_CS_SUPPORT_DYNVC_GFX_PROTOCOL. chooseBPP demanded
			// 32bpp for such clients, which GFX needs even if the client
			// then confirms a lower depth for legacy updates.
			if c.early&0x0100 != 0 && c.demandedBPP == 32 && !c.s.exp("nogfx") {
				c.gfx = &gfxHandler{c: c, nextFrame: 1}
				c.dvc.open(gfxChannelName, c.gfx)
			}
			if rz, ok := c.desk.(Resizer); ok && !c.s.exp("nodisp") {
				c.disp = &dispHandler{c: c, rz: rz}
				c.dvc.open(dispChannelName, c.disp)
			}
			if err := c.dvc.start(); err != nil {
				return err
			}
		}
	}
	return nil
}

// writeVChannel sends msg to the client on virtual channel vc.
func (c *conn) writeVChannel(vc *vchannel, msg []byte) error {
	for _, chunk := range vc.chunks(msg) {
		if err := c.write(x224Data(sendDataIndication(vc.id, chunk))); err != nil {
			return err
		}
	}
	return nil
}

func (c *conn) poke() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// frameLoop captures the desktop and sends changed regions to the client.
func (c *conn) frameLoop(ctx context.Context) error {
	interval := c.s.FrameInterval
	if interval == 0 {
		interval = 33 * time.Millisecond
	}
	var prev *Frame
	var lastClipPoll time.Time
	gfxGen := -1
	start := time.Now()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		c.mu.Lock()
		suppressed, refresh := c.suppressed, c.refresh
		c.refresh = false
		c.mu.Unlock()
		gfxOn := false
		if c.gfx != nil {
			gfxOn, _ = c.gfx.active()
		}
		// With GFX, don't capture while too many frames await the
		// client's acknowledgement; changes accumulate meanwhile.
		throttled := gfxOn && !c.gfx.canSend()
		if throttled {
			c.gfx.noteThrottled()
		}
		if gfxOn {
			c.gfx.maybeLogStats()
		}
		// A client that offers GFX expects no legacy bitmap updates, so
		// give it a moment to finish the GFX handshake first.
		if c.gfx != nil && !gfxOn && time.Since(start) < 3*time.Second {
			throttled = true
		}
		if !suppressed && !throttled && !c.s.exp("noframes") {
			if refresh {
				prev = nil
			}
			f, err := c.desk.Capture()
			if err != nil {
				return fmt.Errorf("capture: %w", err)
			}
			if f.Width != c.sp.width || f.Height != c.sp.height {
				if gfxOn && !c.s.exp("gfxreactivate") {
					// In a GFX session a size change is just a
					// ResetGraphics and a new surface (ensureSurface,
					// below). Deactivation-Reactivation would make the
					// macOS Windows App drop its dynamic channels
					// ("Data for non-existent channel").
					c.vlogf("desktop size changed from %dx%d to %dx%d; resetting graphics", c.sp.width, c.sp.height, f.Width, f.Height)
					c.sp.width, c.sp.height = f.Width, f.Height
					prev = nil
				} else {
					if err := c.resize(ctx, f.Width, f.Height); err != nil {
						return err
					}
					prev = nil
					continue
				}
			}
			if gfxOn {
				if err := c.gfx.ensureSurface(f.Width, f.Height); err != nil {
					return err
				}
				if _, gen := c.gfx.active(); gen != gfxGen {
					gfxGen, prev = gen, nil // new surface: send everything
				}
				if err := c.sendChangesGFX(prev, f); err != nil {
					return err
				}
			} else if err := c.sendChanges(prev, f); err != nil {
				return err
			}
			prev = cloneFrame(prev, f)
		}
		if !suppressed {
			if err := c.sendPointer(); err != nil {
				return err
			}
		}
		if c.clip != nil && time.Since(lastClipPoll) > 250*time.Millisecond {
			lastClipPoll = time.Now()
			if err := c.clip.poll(); err != nil {
				return err
			}
		}
		var ackWake chan struct{}
		if throttled {
			ackWake = c.ackWake
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		case <-c.wake:
		case <-ackWake:
		}
	}
}

// resize changes the session's desktop size with a Deactivation-Reactivation
// sequence ([MS-RDPBCGR] 1.3.1.3) and waits for the client to finish
// reactivating.
func (c *conn) resize(ctx context.Context, w, h int) error {
	c.vlogf("desktop size changed from %dx%d to %dx%d; reactivating", c.sp.width, c.sp.height, w, h)
	c.reactivating.Store(true)
	defer c.reactivating.Store(false)
	c.sp.width, c.sp.height = w, h
	if err := c.writeIO(deactivateAllPDU(c.shareID)); err != nil {
		return err
	}
	if err := c.writeIO(demandActive(c.shareID, c.sp)); err != nil {
		return err
	}
	// The client may have discarded its pointer cache and graphics
	// pipeline state; start over.
	c.pt = pointerTracker{cache: pointerCache{size: c.pt.cache.size}}
	if c.gfx != nil {
		c.gfx.resetSurface()
	}
	c.vlogf("reactivating: sent Deactivate All and Demand Active")
	select {
	case <-c.reactivated:
		c.vlogf("reactivated at %dx%d", w, h)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(30 * time.Second):
		return errors.New("client did not reactivate after desktop size change")
	}
}

// sendChangesGFX sends the tiles of cur that differ from prev as one GFX
// frame.
func (c *conn) sendChangesGFX(prev, cur *Frame) error {
	// Screen-to-screen moves (scrolling, window drags) become cheap
	// SurfaceToSurface copies. Applying them to prev, our model of the
	// client's surface, leaves only genuinely new pixels to send.
	var moves []Move
	if prev != nil && cur.DirtyValid && !c.s.exp("nomoves") {
		bounds := cur.Bounds()
		for _, m := range cur.Moves {
			src := m.Dst.Add(m.Src.Sub(m.Dst.Min))
			if m.Dst.Empty() || !m.Dst.In(bounds) || !src.In(bounds) {
				continue
			}
			prev.ApplyMove(m)
			moves = append(moves, m)
		}
	}
	rects := changedTiles(prev, cur)
	if len(rects) == 0 && len(moves) == 0 {
		return nil
	}
	// GFX surfaces are XRGB, so planar data carries no alpha plane
	// unless the gfxalpha experiment asks for one. Classic RemoteFX
	// (CAVIDEO) is off by default: the macOS Windows App rejects it
	// ("Invalid codec ID was used"); mstsc and FreeRDP accept it.
	photo := photoProgressive
	switch {
	case c.s.exp("rfx"):
		photo = photoRFX
	case c.s.exp("noprog"):
		photo = photoPlanar
	}
	st, err := c.gfx.sendFrame(cur, moves, rects, c.s.exp("gfxalpha"), photo)
	if prev == nil {
		c.vlogf("gfx full frame %dx%d: %d planar + %d RemoteFX/progressive tiles, %d bytes (%.1f%% of raw 32bpp)",
			cur.Width, cur.Height, st.planarTiles, st.rfxTiles, st.bytes, 100*float64(st.bytes)/float64(cur.Width*cur.Height*4))
	}
	return err
}

func (c *conn) sendChanges(prev, cur *Frame) error {
	rects := changedTiles(prev, cur)
	var us []fastPathUpdate
	total := 0
	for _, r := range rects {
		for _, u := range bitmapUpdates(cur, r, c.sp.bpp, !c.s.exp("noalphaplane")) {
			total += len(u.data)
			us = append(us, u)
		}
	}
	if prev == nil {
		c.vlogf("full frame %dx%d@%dbpp: %d tiles, %d bytes (%.1f%% of raw 32bpp)",
			cur.Width, cur.Height, c.sp.bpp, len(rects), total, 100*float64(total)/float64(cur.Width*cur.Height*4))
	}
	return c.sendUpdates(us)
}

// sendPointer sends any cursor shape or position changes to the client.
func (c *conn) sendPointer() error {
	ps, ok := c.desk.(PointerSource)
	if !ok {
		return nil
	}
	st, err := ps.Pointer()
	if err != nil {
		return nil // cursor info is best effort
	}
	c.mu.Lock()
	idle := time.Since(c.lastMouse) > 300*time.Millisecond
	c.pt.lastClientX, c.pt.lastClientY = c.lastMouseX, c.lastMouseY
	c.mu.Unlock()
	return c.sendUpdates(c.pt.updates(st, idle))
}

// sendUpdates sends fast-path updates, packing small ones into shared PDUs
// and fragmenting large ones.
func (c *conn) sendUpdates(us []fastPathUpdate) error {
	var batch []fastPathUpdate
	size := 3
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := c.write(fastPathPDU(batch...))
		batch, size = batch[:0], 3
		return err
	}
	for _, u := range us {
		if c.multifragMax != 0 && len(u.data) > int(c.multifragMax) {
			c.vlogf("dropping %d byte update (type %d) larger than client limit %d", len(u.data), u.code, c.multifragMax)
			continue
		}
		for _, f := range u.fragment() {
			if size+3+len(f.data) > maxFastPathUpdate {
				if err := flush(); err != nil {
					return err
				}
			}
			batch = append(batch, f)
			size += 3 + len(f.data)
		}
	}
	return flush()
}

// cloneFrame copies src into dst, reusing dst's buffer if possible. If
// dst already holds src's previous frame and src has valid dirty
// regions, only those regions are copied.
func cloneFrame(dst, src *Frame) *Frame {
	if dst != nil && len(dst.Pix) == len(src.Pix) && dst.Stride == src.Stride && src.DirtyValid {
		bounds := src.Bounds()
		for _, r := range src.Dirty {
			r = r.Intersect(bounds)
			for y := r.Min.Y; y < r.Max.Y; y++ {
				o := y*src.Stride + r.Min.X*4
				copy(dst.Pix[o:o+r.Dx()*4], src.Pix[o:])
			}
		}
		return dst
	}
	if dst == nil || len(dst.Pix) != len(src.Pix) {
		dst = &Frame{Pix: make([]byte, len(src.Pix))}
	}
	dst.Width, dst.Height, dst.Stride = src.Width, src.Height, src.Stride
	copy(dst.Pix, src.Pix)
	return dst
}

type deskSink struct{ c *conn }

func (s deskSink) key(e KeyEvent) { s.c.desk.Key(e) }
func (s deskSink) sync(f uint32)  { s.c.desk.SyncToggles(f) }

func (s deskSink) mouse(e MouseEvent) {
	if s.c.s.exp("logmouse") {
		s.c.s.logf("rdp: mouse %+v", e)
	}
	if !e.NoMove {
		s.c.mu.Lock()
		s.c.lastMouse = time.Now()
		s.c.lastMouseX, s.c.lastMouseY = e.X, e.Y
		s.c.mu.Unlock()
	}
	s.c.desk.Mouse(e)
}
