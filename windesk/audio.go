// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build windows

package windesk

import (
	"encoding/binary"
	"fmt"
	"log"
	"math"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"github.com/bradfitz/yardparty/rdp"
	"golang.org/x/sys/windows"
)

// This file captures the session's audio output with WASAPI loopback
// capture of the default render device, converted to 16-bit stereo PCM
// at 48 kHz for rdp.AudioSource.

var (
	ole32                = windows.NewLazySystemDLL("ole32.dll")
	procCoInitializeEx   = ole32.NewProc("CoInitializeEx")
	procCoUninitialize   = ole32.NewProc("CoUninitialize")
	procCoCreateInstance = ole32.NewProc("CoCreateInstance")
	procCoTaskMemFree    = ole32.NewProc("CoTaskMemFree")
)

var (
	clsidMMDeviceEnumerator = windows.GUID{Data1: 0xbcde0395, Data2: 0xe52f, Data3: 0x467c, Data4: [8]byte{0x8e, 0x3d, 0xc4, 0x57, 0x92, 0x91, 0x69, 0x2e}}
	iidIMMDeviceEnumerator  = windows.GUID{Data1: 0xa95664d2, Data2: 0x9614, Data3: 0x4f35, Data4: [8]byte{0xa7, 0x46, 0xde, 0x8d, 0xb6, 0x36, 0x17, 0xe6}}
	iidIAudioClient         = windows.GUID{Data1: 0x1cb9ad4c, Data2: 0xdbfa, Data3: 0x4c32, Data4: [8]byte{0xb1, 0x78, 0xc2, 0xf5, 0x68, 0xa7, 0x03, 0xb2}}
	iidIAudioCaptureClient  = windows.GUID{Data1: 0xc8adbd64, Data2: 0xe71e, Data3: 0x48a0, Data4: [8]byte{0xa4, 0xde, 0x18, 0x5c, 0x39, 0x5c, 0xd3, 0x17}}
	subtypeIEEEFloat        = windows.GUID{Data1: 0x00000003, Data2: 0x0000, Data3: 0x0010, Data4: [8]byte{0x80, 0x00, 0x00, 0xaa, 0x00, 0x38, 0x9b, 0x71}}
)

// Vtable indices, from the SDK headers.
const (
	vtEnumGetDefaultAudioEndpoint = 4
	vtDeviceActivate              = 3
	vtClientInitialize            = 3
	vtClientGetMixFormat          = 8
	vtClientStart                 = 10
	vtClientStop                  = 11
	vtClientGetService            = 14
	vtCaptureGetBuffer            = 3
	vtCaptureReleaseBuffer        = 4
	vtCaptureGetNextPacketSize    = 5
)

const (
	coinitMultithreaded      = 0x0
	clsctxAll                = 0x17
	eRender                  = 0
	eConsole                 = 0
	audclntSharemodeShared   = 0
	audclntStreamflagsLoopbk = 0x00020000
	audclntBufferflagsSilent = 0x2
	waveFormatPCM            = 1
	waveFormatIEEEFloat      = 3
	waveFormatExtensible     = 0xFFFE
	audioBufferMax           = 48000 * 4 // keep at most 1s of audio
)

type waveFormatEx struct {
	FormatTag      uint16
	Channels       uint16
	SamplesPerSec  uint32
	AvgBytesPerSec uint32
	BlockAlign     uint16
	BitsPerSample  uint16
	CbSize         uint16
}

// audioCapture runs loopback capture on its own thread.
type audioCapture struct {
	mu   sync.Mutex
	buf  []byte // captured 48 kHz stereo s16 PCM not yet read
	err  error
	stop chan struct{}
}

func (d *Desktop) audio() *audioCapture {
	d.audioOnce.Do(func() {
		d.ac = &audioCapture{stop: make(chan struct{})}
		go d.ac.loop()
	})
	return d.ac
}

// ReadAudio implements rdp.AudioSource.
func (d *Desktop) ReadAudio() ([]byte, error) {
	ac := d.audio()
	ac.mu.Lock()
	defer ac.mu.Unlock()
	b := ac.buf
	ac.buf = nil
	return b, nil
}

func (ac *audioCapture) loop() {
	runtime.LockOSThread()
	procCoInitializeEx.Call(0, coinitMultithreaded)
	defer procCoUninitialize.Call()
	lastErr := ""
	for {
		err := ac.captureOnce()
		select {
		case <-ac.stop:
			return
		default:
		}
		if err != nil && err.Error() != lastErr {
			lastErr = err.Error()
			log.Printf("windesk: audio capture: %v; retrying", err)
		}
		time.Sleep(2 * time.Second) // device change or no device: retry
	}
}

// captureOnce captures from the current default device until an error
// (such as the device changing).
func (ac *audioCapture) captureOnce() error {
	var enum com
	if hr, _, _ := procCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)), 0, clsctxAll,
		uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)), uintptr(unsafe.Pointer(&enum))); hr != 0 {
		return fmt.Errorf("CoCreateInstance(MMDeviceEnumerator): %#x", uint32(hr))
	}
	defer enum.release()
	var dev com
	if hr := enum.call(vtEnumGetDefaultAudioEndpoint, eRender, eConsole, uintptr(unsafe.Pointer(&dev))); hr != 0 {
		return fmt.Errorf("GetDefaultAudioEndpoint: %#x", hr)
	}
	defer dev.release()
	var client com
	if hr := dev.call(vtDeviceActivate, uintptr(unsafe.Pointer(&iidIAudioClient)), clsctxAll, 0, uintptr(unsafe.Pointer(&client))); hr != 0 {
		return fmt.Errorf("Activate(IAudioClient): %#x", hr)
	}
	defer client.release()
	var pwfx uintptr
	if hr := client.call(vtClientGetMixFormat, uintptr(unsafe.Pointer(&pwfx))); hr != 0 {
		return fmt.Errorf("GetMixFormat: %#x", hr)
	}
	defer procCoTaskMemFree.Call(pwfx)
	wf := *(*waveFormatEx)(sysPtr(pwfx))
	isFloat := wf.FormatTag == waveFormatIEEEFloat
	if wf.FormatTag == waveFormatExtensible && wf.CbSize >= 22 {
		// WAVEFORMATEXTENSIBLE: the 18-byte WAVEFORMATEX (which Go pads
		// to 20 bytes, so don't use unsafe.Sizeof), Samples (2),
		// dwChannelMask (4), SubFormat.
		const waveFormatExSize = 18
		sub := *(*windows.GUID)(sysPtr(pwfx + waveFormatExSize + 6))
		isFloat = sub == subtypeIEEEFloat
	}
	if !(isFloat && wf.BitsPerSample == 32) && wf.BitsPerSample != 16 && wf.BitsPerSample != 32 {
		return fmt.Errorf("unsupported mix format: tag %#x, %d bits", wf.FormatTag, wf.BitsPerSample)
	}
	const bufferDuration = 2000000 // 200ms in 100ns units
	if hr := client.call(vtClientInitialize, audclntSharemodeShared, audclntStreamflagsLoopbk, bufferDuration, 0, pwfx, 0); hr != 0 {
		return fmt.Errorf("IAudioClient.Initialize: %#x", hr)
	}
	var capture com
	if hr := client.call(vtClientGetService, uintptr(unsafe.Pointer(&iidIAudioCaptureClient)), uintptr(unsafe.Pointer(&capture))); hr != 0 {
		return fmt.Errorf("GetService(IAudioCaptureClient): %#x", hr)
	}
	defer capture.release()
	if hr := client.call(vtClientStart); hr != 0 {
		return fmt.Errorf("IAudioClient.Start: %#x", hr)
	}
	defer client.call(vtClientStop)
	log.Printf("windesk: capturing audio: %d Hz, %d channels, %d-bit %s", wf.SamplesPerSec, wf.Channels, wf.BitsPerSample, map[bool]string{true: "float", false: "integer"}[isFloat])

	var rs rdp.Resampler
	ch := int(wf.Channels)
	for {
		select {
		case <-ac.stop:
			return nil
		case <-time.After(10 * time.Millisecond):
		}
		for {
			var frames uint32
			if hr := capture.call(vtCaptureGetNextPacketSize, uintptr(unsafe.Pointer(&frames))); hr != 0 {
				return fmt.Errorf("GetNextPacketSize: %#x", hr)
			}
			if frames == 0 {
				break
			}
			var data uintptr
			var flags uint32
			if hr := capture.call(vtCaptureGetBuffer, uintptr(unsafe.Pointer(&data)), uintptr(unsafe.Pointer(&frames)),
				uintptr(unsafe.Pointer(&flags)), 0, 0); hr != 0 {
				return fmt.Errorf("GetBuffer: %#x", hr)
			}
			pcm := make([]byte, 0, frames*4)
			if flags&audclntBufferflagsSilent != 0 || data == 0 {
				pcm = pcm[:frames*4]
			} else {
				src := unsafe.Slice((*byte)(sysPtr(data)), int(frames)*int(wf.BlockAlign))
				for i := range int(frames) {
					fr := src[i*int(wf.BlockAlign):]
					l := sample(fr, 0, wf.BitsPerSample, isFloat)
					r := l
					if ch > 1 {
						r = sample(fr, 1, wf.BitsPerSample, isFloat)
					}
					pcm = binary.LittleEndian.AppendUint16(pcm, uint16(l))
					pcm = binary.LittleEndian.AppendUint16(pcm, uint16(r))
				}
			}
			capture.call(vtCaptureReleaseBuffer, uintptr(frames))
			if wf.SamplesPerSec != 48000 {
				pcm = rs.Resample(pcm, int(wf.SamplesPerSec), 48000)
			}
			ac.mu.Lock()
			ac.buf = append(ac.buf, pcm...)
			if over := len(ac.buf) - audioBufferMax; over > 0 {
				ac.buf = ac.buf[over&^3:] // nobody is reading; keep the newest
			}
			ac.mu.Unlock()
		}
	}
}

// sample returns channel c of a frame as a 16-bit sample.
func sample(fr []byte, c int, bits uint16, isFloat bool) int16 {
	switch {
	case isFloat:
		v := math.Float32frombits(binary.LittleEndian.Uint32(fr[c*4:]))
		return int16(max(-1, min(1, v)) * 32767)
	case bits == 16:
		return int16(binary.LittleEndian.Uint16(fr[c*2:]))
	default: // 32-bit integer
		return int16(int32(binary.LittleEndian.Uint32(fr[c*4:])) >> 16)
	}
}
