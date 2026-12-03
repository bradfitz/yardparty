// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package rdp

import (
	"fmt"
	"strings"
)

// Share control PDU types ([MS-RDPBCGR] 2.2.8.1.1.1.1).
const (
	pduTypeDemandActive  = 0x1
	pduTypeConfirmActive = 0x3
	pduTypeDeactivateAll = 0x6
	pduTypeData          = 0x7
)

// Share data PDU types (pduType2).
const (
	pduType2Update               = 2
	pduType2Control              = 20
	pduType2Pointer              = 27
	pduType2Input                = 28
	pduType2Synchronize          = 31
	pduType2RefreshRect          = 33
	pduType2SuppressOutput       = 35
	pduType2ShutdownRequest      = 36
	pduType2ShutdownDenied       = 37
	pduType2FontList             = 39
	pduType2FontMap              = 40
	pduType2PersistentList       = 43
	pduType2SetErrorInfo         = 47
	pduType2FrameAcknowledge     = 56
	pduType2SetKeyboardIndicator = 41
)

// Control PDU actions.
const (
	ctrlActionRequestControl = 1
	ctrlActionGrantedControl = 2
	ctrlActionDetach         = 3
	ctrlActionCooperate      = 4
)

// Basic security header flags.
const (
	secInfoPkt    = 0x0040
	secLicensePkt = 0x0080
)

// Capability set types.
const (
	capGeneral         = 1
	capBitmap          = 2
	capOrder           = 3
	capPointer         = 8
	capShare           = 9
	capInput           = 13
	capFont            = 14
	capVirtualChan     = 20
	capMultifragment   = 26
	capLargePointer    = 27
	capSurfaceCommands = 28
	capBitmapCodecs    = 29
)

// shareControl wraps payload in a Share Control Header.
func shareControl(pduType uint16, payload []byte) []byte {
	w := &writer{}
	w.u16(uint16(6 + len(payload)))
	w.u16(pduType | 0x10)
	w.u16(serverChannelID)
	w.bytes(payload)
	return w.b
}

// shareData wraps payload in a Share Data Header inside a Share Control
// Header.
func shareData(shareID uint32, pduType2 uint8, payload []byte) []byte {
	w := &writer{}
	w.u32(shareID)
	w.u8(0)                         // pad1
	w.u8(1)                         // streamId: STREAM_LOW
	w.u16(uint16(4 + len(payload))) // uncompressedLength
	w.u8(pduType2)
	w.u8(0)  // generalCompressedType
	w.u16(0) // generalCompressedLength
	w.bytes(payload)
	return shareControl(pduTypeData, w.b)
}

// licenseValidClient is the server License Error PDU with
// STATUS_VALID_CLIENT, which tells the client that no licensing exchange is
// needed ([MS-RDPBCGR] 2.2.1.12.1.1).
func licenseValidClient() []byte {
	w := &writer{}
	w.u16(secLicensePkt)
	w.u16(0)
	w.u8(0xFF) // bMsgType: ERROR_ALERT
	w.u8(0x03) // flags: PREAMBLE_VERSION_3_0
	w.u16(16)  // wMsgSize
	w.u32(7)   // dwErrorCode: STATUS_VALID_CLIENT
	w.u32(2)   // dwStateTransition: ST_NO_TRANSITION
	w.u16(4)   // wBlobType: BB_ERROR_BLOB
	w.u16(0)   // wBlobLen
	return w.b
}

// clientInfo is the parsed Client Info PDU (TS_INFO_PACKET).
type clientInfo struct {
	flags    uint32
	domain   string
	user     string
	password string
}

const infoUnicode = 0x10

func parseClientInfo(p []byte) (*clientInfo, error) {
	r := &reader{b: p}
	flags := r.u16()
	r.u16() // flagsHi
	if flags&secInfoPkt == 0 {
		return nil, fmt.Errorf("rdp: expected Client Info PDU, got security flags %#x", flags)
	}
	r.u32() // CodePage
	ci := &clientInfo{flags: r.u32()}
	cbDomain := int(r.u16())
	cbUser := int(r.u16())
	cbPassword := int(r.u16())
	cbShell := int(r.u16())
	cbDir := int(r.u16())
	if ci.flags&infoUnicode == 0 {
		return nil, fmt.Errorf("rdp: non-Unicode Client Info not supported")
	}
	ci.domain = utf16String(r.take(cbDomain + 2))
	ci.user = utf16String(r.take(cbUser + 2))
	ci.password = utf16String(r.take(cbPassword + 2))
	r.take(cbShell + 2)
	r.take(cbDir + 2)
	if r.err != nil {
		return nil, fmt.Errorf("rdp: short Client Info PDU: %w", r.err)
	}
	// Some clients send "DOMAIN\user" or "user@domain" in the user field.
	if ci.domain == "" {
		if d, u, ok := strings.Cut(ci.user, `\`); ok {
			ci.domain, ci.user = d, u
		}
	}
	return ci, nil
}

// sessionParams are the negotiated parameters of the share.
type sessionParams struct {
	width, height int
	bpp           int
	advCodecs     bool // advertise Surface Commands and Bitmap Codecs
}

// demandActive builds the server Demand Active PDU.
func demandActive(shareID uint32, sp sessionParams) []byte {
	var caps [][]byte
	add := func(typ uint16, body []byte) {
		w := &writer{}
		w.u16(typ)
		w.u16(uint16(4 + len(body)))
		w.bytes(body)
		caps = append(caps, w.b)
	}

	w := &writer{}
	w.u16(1)      // osMajorType: OSMAJORTYPE_WINDOWS
	w.u16(3)      // osMinorType: OSMINORTYPE_WINDOWS_NT
	w.u16(0x0200) // protocolVersion
	w.u16(0)      // pad
	w.u16(0)      // generalCompressionTypes
	// extraFlags: FASTPATH_OUTPUT_SUPPORTED | LONG_CREDENTIALS_SUPPORTED |
	// NO_BITMAP_COMPRESSION_HDR.
	w.u16(0x0001 | 0x0004 | 0x0400)
	w.u16(0) // updateCapabilityFlag
	w.u16(0) // remoteUnshareFlag
	w.u16(0) // generalCompressionLevel
	w.u8(1)  // refreshRectSupport
	w.u8(1)  // suppressOutputSupport
	add(capGeneral, w.b)

	w = &writer{}
	w.u16(uint16(sp.bpp))
	w.u16(1) // receive1BitPerPixel
	w.u16(1) // receive4BitsPerPixel
	w.u16(1) // receive8BitsPerPixel
	w.u16(uint16(sp.width))
	w.u16(uint16(sp.height))
	w.u16(0) // pad
	w.u16(1) // desktopResizeFlag
	w.u16(1) // bitmapCompressionFlag
	w.u8(0)  // highColorFlags
	w.u8(0)  // drawingFlags
	w.u16(1) // multipleRectangleSupport
	w.u16(0) // pad
	add(capBitmap, w.b)

	w = &writer{}
	w.zeros(16) // terminalDescriptor
	w.u32(0)    // pad
	w.u16(1)    // desktopSaveXGranularity
	w.u16(20)   // desktopSaveYGranularity
	w.u16(0)    // pad
	w.u16(1)    // maximumOrderLevel
	w.u16(0)    // numberFonts
	w.u16(0x22) // orderFlags: NEGOTIATEORDERSUPPORT | COLORINDEXSUPPORT
	w.zeros(32) // orderSupport: no drawing orders
	w.u16(0)    // textFlags
	w.u16(0)    // orderSupportExFlags
	w.u32(0)    // pad
	w.u32(0)    // desktopSaveSize
	w.u16(0)    // pad
	w.u16(0)    // pad
	w.u16(0)    // textANSICodePage
	w.u16(0)    // pad
	add(capOrder, w.b)

	w = &writer{}
	w.u16(1)  // colorPointerFlag
	w.u16(25) // colorPointerCacheSize
	w.u16(25) // pointerCacheSize
	add(capPointer, w.b)

	w = &writer{}
	w.u16(serverChannelID)
	w.u16(0)
	add(capShare, w.b)

	w = &writer{}
	// inputFlags: SCANCODES | MOUSEX | FASTPATH_INPUT | UNICODE |
	// FASTPATH_INPUT2 | MOUSE_HWHEEL.
	w.u16(0x0001 | 0x0004 | 0x0008 | 0x0010 | 0x0020 | 0x0100)
	w.u16(0)    // pad
	w.u32(0)    // keyboardLayout
	w.u32(0)    // keyboardType
	w.u32(0)    // keyboardSubType
	w.u32(0)    // keyboardFunctionKey
	w.zeros(64) // imeFileName
	add(capInput, w.b)

	w = &writer{}
	w.u16(1) // fontSupportFlags: FONTSUPPORT_FONTLIST
	w.u16(0)
	add(capFont, w.b)

	w = &writer{}
	w.u32(0)    // flags: VCCAPS_NO_COMPR
	w.u32(1600) // VCChunkSize
	add(capVirtualChan, w.b)

	w = &writer{}
	w.u32(0x200000)
	add(capMultifragment, w.b)

	var combined []byte
	for _, c := range caps {
		combined = append(combined, c...)
	}
	src := []byte("RDP\x00")

	w = &writer{}
	w.u32(shareID)
	w.u16(uint16(len(src)))
	w.u16(uint16(4 + len(combined)))
	w.bytes(src)
	w.u16(uint16(len(caps)))
	w.u16(0) // pad
	w.bytes(combined)
	w.u32(0) // sessionId
	return shareControl(pduTypeDemandActive, w.b)
}

// confirmActive holds the parts of the client's Confirm Active PDU that
// the server uses.
type confirmActive struct {
	bpp           int
	width, height int
	multifragMax  uint32
	pointerCache  int
	inputFlags    uint16
	largePointer  bool
	codecs        []bitmapCodec // from the Bitmap Codecs capability set
	surfaceCmds   uint32        // cmdFlags from the Surface Commands capability set
	capsSeen      []uint16
}

func parseConfirmActive(p []byte) (*confirmActive, error) {
	r := &reader{b: p}
	r.u32() // shareId
	r.u16() // originatorId
	srcLen := int(r.u16())
	r.u16() // lengthCombinedCapabilities
	r.take(srcLen)
	n := int(r.u16())
	r.u16() // pad
	ca := &confirmActive{}
	for range n {
		typ := r.u16()
		l := int(r.u16())
		if r.err != nil || l < 4 {
			return nil, fmt.Errorf("rdp: malformed Confirm Active capabilities")
		}
		b := &reader{b: r.take(l - 4)}
		ca.capsSeen = append(ca.capsSeen, typ)
		switch typ {
		case capBitmap:
			ca.bpp = int(b.u16())
			b.skip(6)
			ca.width = int(b.u16())
			ca.height = int(b.u16())
		case capInput:
			ca.inputFlags = b.u16()
		case capPointer:
			b.u16() // colorPointerFlag
			ca.pointerCache = int(b.u16())
			if b.len() >= 2 {
				if n := int(b.u16()); n > 0 {
					ca.pointerCache = n
				}
			}
		case capMultifragment:
			ca.multifragMax = b.u32()
		case capLargePointer:
			ca.largePointer = b.u16()&1 != 0
		case capBitmapCodecs:
			n := int(b.u8())
			for range n {
				var c bitmapCodec
				copy(c.guid[:], b.take(16))
				c.id = b.u8()
				c.props = b.take(int(b.u16()))
				if b.err != nil {
					break
				}
				ca.codecs = append(ca.codecs, c)
			}
		case capSurfaceCommands:
			ca.surfaceCmds = b.u32()
		}
	}
	if r.err != nil {
		return nil, r.err
	}
	return ca, nil
}

func synchronizePDU() []byte {
	w := &writer{}
	w.u16(1) // messageType: SYNCMSGTYPE_SYNC
	w.u16(serverChannelID)
	return w.b
}

func controlPDU(action, grantID uint16, controlID uint32) []byte {
	w := &writer{}
	w.u16(action)
	w.u16(grantID)
	w.u32(controlID)
	return w.b
}

func fontMapPDU() []byte {
	w := &writer{}
	w.u16(0) // numberEntries
	w.u16(0) // totalNumEntries
	w.u16(3) // mapFlags: FONTMAP_FIRST | FONTMAP_LAST
	w.u16(4) // entrySize
	return w.b
}

func errorInfoPDU(code uint32) []byte {
	w := &writer{}
	w.u32(code)
	return w.b
}

// deactivateAllPDU builds the server Deactivate All PDU, which starts a
// Deactivation-Reactivation sequence.
func deactivateAllPDU(shareID uint32) []byte {
	w := &writer{}
	w.u32(shareID)
	w.u16(1) // lengthSourceDescriptor
	w.u8(0)  // sourceDescriptor
	return shareControl(pduTypeDeactivateAll, w.b)
}

// bitmapCodec is one entry of a Bitmap Codecs capability set.
type bitmapCodec struct {
	guid  [16]byte
	id    uint8
	props []byte
}

// Known bitmap codec GUIDs ([MS-RDPBCGR] 2.2.7.2.10.1.1), in the
// on-the-wire (little-endian GUID) byte order.
var codecNames = map[[16]byte]string{
	guidBytes(0x76772F12, 0xBD72, 0x4463, [8]byte{0xAF, 0xB3, 0xB7, 0x3C, 0x9C, 0x6F, 0x78, 0x86}): "RemoteFX",
	guidBytes(0xCA8D1BB9, 0x000F, 0x154F, [8]byte{0x58, 0x9F, 0xAE, 0x2D, 0x1A, 0x87, 0xE2, 0xD6}): "NSCodec",
	guidBytes(0x2744CCD4, 0x9D8A, 0x4E74, [8]byte{0x80, 0x3C, 0x0E, 0xCB, 0xEE, 0xA1, 0x9C, 0x54}): "RemoteFX-Image",
	guidBytes(0x9C4351A6, 0x3535, 0x42AE, [8]byte{0x91, 0x0C, 0xCD, 0xFC, 0xE5, 0x76, 0x0B, 0x58}): "Ignore",
	guidBytes(0x430C9EED, 0x1BAF, 0x4CE6, [8]byte{0x86, 0x9A, 0xCB, 0x8B, 0x37, 0xB6, 0x62, 0x37}): "JPEG",
}

func guidBytes(d1 uint32, d2, d3 uint16, d4 [8]byte) [16]byte {
	var g [16]byte
	g[0], g[1], g[2], g[3] = byte(d1), byte(d1>>8), byte(d1>>16), byte(d1>>24)
	g[4], g[5] = byte(d2), byte(d2>>8)
	g[6], g[7] = byte(d3), byte(d3>>8)
	copy(g[8:], d4[:])
	return g
}

func (c bitmapCodec) String() string {
	name, ok := codecNames[c.guid]
	if !ok {
		name = fmt.Sprintf("%x", c.guid)
	}
	return fmt.Sprintf("%s(id=%d,%dB props)", name, c.id, len(c.props))
}
