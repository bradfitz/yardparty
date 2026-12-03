// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package rdp

import (
	"context"
	"encoding/binary"
	"fmt"
	"sync"
	"time"
)

// This file implements audio output over the "rdpsnd" static virtual
// channel ([MS-RDPEA]): the desktop's sound is sent to the client as
// 16-bit stereo PCM.

// AudioSource is an optional interface a Desktop may implement to share
// its audio output.
type AudioSource interface {
	// ReadAudio returns the audio captured since the previous call as
	// interleaved little-endian 16-bit stereo PCM at 48000 Hz, or nil
	// if there is none.
	ReadAudio() ([]byte, error)
}

// rdpsnd PDU types.
const (
	sndClose        = 0x01
	sndWave         = 0x02
	sndWaveConfirm  = 0x05
	sndTraining     = 0x06
	sndFormats      = 0x07
	sndQualityMode  = 0x0C
	sndWave2        = 0x0D
	sndCapsAlive    = 0x00000001
	sndServerVer    = 8 // Wave2 needs version 8
	audioRate       = 48000
	audioBlockMS    = 20
	audioMaxPending = 25 // unconfirmed blocks (500ms) before dropping audio
)

// audioFormat is an AUDIO_FORMAT for 16-bit stereo PCM.
type audioFormat struct {
	rate int
}

func (f audioFormat) bytes() []byte {
	w := &writer{}
	w.u16(1) // WAVE_FORMAT_PCM
	w.u16(2) // channels
	w.u32(uint32(f.rate))
	w.u32(uint32(f.rate * 4)) // nAvgBytesPerSec
	w.u16(4)                  // nBlockAlign
	w.u16(16)                 // wBitsPerSample
	w.u16(0)                  // cbSize
	return w.b
}

var serverAudioFormats = []audioFormat{{48000}, {44100}}

type rdpsnd struct {
	c   *conn
	vc  *vchannel
	src AudioSource

	mu            sync.Mutex
	clientVersion uint16
	formatNo      int // index into the client's format list
	rate          int // sample rate of that format
	started       bool
	nextBlock     uint8
	pending       map[uint8]bool // unconfirmed blocks
	start         time.Time

	stSent, stDropped, stConfirmed int
	stSince                        time.Time
}

func newRdpsnd(c *conn, vc *vchannel, src AudioSource) *rdpsnd {
	r := &rdpsnd{c: c, vc: vc, src: src, formatNo: -1, pending: make(map[uint8]bool), start: time.Now()}
	vc.handler = r.handle
	return r
}

func sndPDU(typ uint8, body []byte) []byte {
	b := []byte{typ, 0, 0, 0}
	binary.LittleEndian.PutUint16(b[2:], uint16(len(body)))
	return append(b, body...)
}

// begin sends the server's formats and version.
func (r *rdpsnd) begin() error {
	w := &writer{}
	w.u32(0) // dwFlags
	w.u32(0) // dwVolume
	w.u32(0) // dwPitch
	w.u16(0) // wDGramPort
	w.u16(uint16(len(serverAudioFormats)))
	w.u8(0) // cLastBlockConfirmed
	w.u16(sndServerVer)
	w.u8(0) // bPad
	for _, f := range serverAudioFormats {
		w.bytes(f.bytes())
	}
	return r.c.writeVChannel(r.vc, sndPDU(sndFormats, w.b))
}

func (r *rdpsnd) handle(msg []byte) error {
	rd := &reader{b: msg}
	typ := rd.u8()
	rd.u8()  // bPad
	rd.u16() // BodySize
	switch typ {
	case sndFormats:
		flags := rd.u32()
		rd.u32() // dwVolume
		rd.u32() // dwPitch
		rd.u16() // wDGramPort
		n := int(rd.u16())
		rd.u8() // cLastBlockConfirmed
		ver := rd.u16()
		rd.u8() // bPad
		formatNo, rate := -1, 0
		for i := range n {
			tag, ch, sps := rd.u16(), rd.u16(), rd.u32()
			rd.u32() // nAvgBytesPerSec
			rd.u16() // nBlockAlign
			bits := rd.u16()
			rd.take(int(rd.u16()))
			if rd.err != nil {
				return fmt.Errorf("rdpsnd: short client formats")
			}
			if tag == 1 && ch == 2 && bits == 16 && (sps == audioRate || (sps == 44100 && rate != audioRate)) {
				formatNo, rate = i, int(sps)
			}
		}
		r.c.vlogf("rdpsnd: client version %d flags %#x, %d formats; using #%d (%d Hz)", ver, flags, n, formatNo, rate)
		if flags&sndCapsAlive == 0 || formatNo < 0 {
			return nil
		}
		r.mu.Lock()
		r.clientVersion, r.formatNo, r.rate = ver, formatNo, rate
		r.mu.Unlock()
		w := &writer{}
		w.u16(uint16(time.Since(r.start).Milliseconds()))
		w.u16(0) // wPackSize: no data
		return r.c.writeVChannel(r.vc, sndPDU(sndTraining, w.b))
	case sndTraining: // Training Confirm
		r.mu.Lock()
		start := !r.started && r.formatNo >= 0
		r.started = true
		r.mu.Unlock()
		if start {
			r.c.vlogf("rdpsnd: training confirmed; streaming audio")
			go r.stream(r.c.ctx)
		}
	case sndWaveConfirm:
		rd.u16() // wTimeStamp
		blk := rd.u8()
		r.mu.Lock()
		if r.pending[blk] {
			r.stConfirmed++
		}
		delete(r.pending, blk)
		r.mu.Unlock()
	case sndQualityMode:
	default:
		r.c.vlogf("rdpsnd: ignoring message type %d", typ)
	}
	return nil
}

// stream polls the audio source and sends it to the client until ctx
// is done.
func (r *rdpsnd) stream(ctx context.Context) {
	t := time.NewTicker(audioBlockMS * time.Millisecond)
	defer t.Stop()
	var buf []byte
	var rs Resampler
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		pcm, err := r.src.ReadAudio()
		if err != nil {
			r.c.vlogf("rdpsnd: reading audio: %v", err)
			return
		}
		r.mu.Lock()
		rate := r.rate
		r.mu.Unlock()
		if rate != audioRate {
			pcm = rs.Resample(pcm, audioRate, rate)
		}
		buf = append(buf, pcm...)
		block := rate * 4 * audioBlockMS / 1000
		for len(buf) >= block {
			if err := r.sendBlock(buf[:block]); err != nil {
				return
			}
			buf = buf[block:]
		}
		buf = append(buf[:0:0], buf...)
	}
}

func (r *rdpsnd) sendBlock(data []byte) error {
	r.mu.Lock()
	if r.stSince.IsZero() {
		r.stSince = time.Now()
	} else if el := time.Since(r.stSince); el > 10*time.Second {
		r.c.vlogf("rdpsnd stats: %d blocks sent, %d confirmed, %d dropped, %d pending", r.stSent, r.stConfirmed, r.stDropped, len(r.pending))
		r.stSent, r.stConfirmed, r.stDropped, r.stSince = 0, 0, 0, time.Now()
	}
	if len(r.pending) >= audioMaxPending {
		// The client is behind; drop audio rather than add latency.
		r.stDropped++
		r.mu.Unlock()
		return nil
	}
	r.stSent++
	blk := r.nextBlock
	r.nextBlock++
	r.pending[blk] = true
	ver, formatNo := r.clientVersion, r.formatNo
	ts := uint16(time.Since(r.start).Milliseconds())
	r.mu.Unlock()

	w := &writer{}
	w.u16(ts)
	w.u16(uint16(formatNo))
	w.u8(blk)
	w.zeros(3) // bPad
	if ver >= 8 {
		w.u32(uint32(time.Since(r.start).Milliseconds())) // dwAudioTimeStamp
		w.bytes(data)
		return r.c.writeVChannel(r.vc, sndPDU(sndWave2, w.b))
	}
	// WaveInfo carries the first 4 bytes; a Wave PDU the rest.
	w.bytes(data[:4])
	info := sndPDU(sndWave, w.b)
	binary.LittleEndian.PutUint16(info[2:], uint16(len(data)+8))
	if err := r.c.writeVChannel(r.vc, info); err != nil {
		return err
	}
	return r.c.writeVChannel(r.vc, append([]byte{0, 0, 0, 0}, data[4:]...))
}

// Resampler converts 16-bit stereo PCM between sample rates by linear
// interpolation, keeping its fractional position across calls.
type Resampler struct {
	pos      float64 // position in input frames relative to the next call's first frame
	lastL    int16
	lastR    int16
	haveLast bool
}

// Resample converts in from rate from to rate to.
func (rs *Resampler) Resample(in []byte, from, to int) []byte {
	n := len(in) / 4
	if n == 0 {
		return nil
	}
	frame := func(i int) (int16, int16) {
		if i < 0 {
			return rs.lastL, rs.lastR
		}
		return int16(binary.LittleEndian.Uint16(in[i*4:])), int16(binary.LittleEndian.Uint16(in[i*4+2:]))
	}
	step := float64(from) / float64(to)
	var out []byte
	pos := rs.pos
	for pos < float64(n-1) {
		i := int(pos)
		if pos < 0 {
			i = -1
		}
		f := pos - float64(i)
		l0, r0 := frame(i)
		l1, r1 := frame(i + 1)
		l := int16(float64(l0) + (float64(l1)-float64(l0))*f)
		r := int16(float64(r0) + (float64(r1)-float64(r0))*f)
		out = binary.LittleEndian.AppendUint16(out, uint16(l))
		out = binary.LittleEndian.AppendUint16(out, uint16(r))
		pos += step
	}
	rs.lastL, rs.lastR = frame(n - 1)
	rs.pos = pos - float64(n)
	return out
}
