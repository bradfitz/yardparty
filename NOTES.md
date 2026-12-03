# winrdp notes

Things learned while building a pure Go RDP server: protocol quirks,
client behavior and bugs, and Windows API details. Newest findings are
added to the relevant section.

## Clients tested

| Client | Version | Notes |
|---|---|---|
| FreeRDP (`xfreerdp3`) | 3.32.2 (Ubuntu 24.04) | Most lenient. Accepts things Microsoft clients reject (see below), so passing FreeRDP proves little. |
| mstsc.exe | Windows 11 26200 (client build 26100) | Reference client. Run it on the test host against a loopback listener; see `scripts/mstsc-test.sh`. |
| Windows App (macOS) | client build 68483 | Reports itself as client name e.g. "bradm4". |

## Debugging Microsoft clients

* mstsc logs connection progress and disconnect reasons to the
  `Microsoft-Windows-TerminalServices-RDPClient/Operational` event log
  (event 1026 "disconnected (Reason= N)"). `Reason= 4612` is 0x1204,
  the generic "protocol error detected at the client", which the
  Windows App also shows as "Error code: 0x1204".
* `Reason= 263` events right after start are mstsc's first probe
  connection, which it drops when the certificate isn't trusted yet.
  After "Don't ask me again" is ticked once, they're harmless.
* mstsc launched with an `.rdp` file shows an "unknown publisher"
  warning every time; `mstsc /v:host:port` doesn't.
* With `enablecredsspsupport:i:0` plus `authentication level:i:0`,
  mstsc requested PROTOCOL_RDP (0x0, Standard RDP Security) only.
* If the server's desktop is at least as big as the client's screen,
  mstsc goes fullscreen even with `/w` and `/h`. Shadowing the same
  machine then produces an infinite hall of mirrors.

## Protocol quirks

### Fast-path output PDU size limit: 0x3FFF

The fast-path length field can express up to 0x7FFF bytes, but mstsc and
the macOS Windows App disconnect with 0x1204 on any fast-path output PDU
larger than 0x3FFF (16383) bytes. FreeRDP accepts them. Larger updates
must use fast-path fragmentation (FIRST/NEXT/LAST), which works.

This first looked like "Microsoft clients don't support uncompressed
32bpp bitmaps", but that was a coincidence: an uncompressed 32bpp 64x64
tile is 16384 bytes plus headers, just over the limit.

### Planar (RDP 6.0) codec: include the alpha plane

With the planar "no alpha" flag (0x20) set, the macOS Windows App
renders red and blue swapped, while mstsc and FreeRDP render it
correctly. Including an alpha plane (all 0xFF, which RLE-compresses to
a few bytes per scanline) avoids the problem. A raw (non-RLE) 64x64 tile
with alpha is 16386 bytes, so incompressible tiles get split into
strips.

TODO: confirm with the user that the alpha plane fixes the Mac colors.

### Multifragment Update capability

mstsc and the Windows App echo back the server's MaxRequestSize from
the Demand Active (we advertise 0x200000). FreeRDP sends its own
computed value.

### Security negotiation

* Clients request PROTOCOL_SSL | PROTOCOL_HYBRID | PROTOCOL_HYBRID_EX
  (0xB). Selecting PROTOCOL_SSL (TLS without NLA) works with all three
  clients.
* In TLS-only mode, the Windows App prompts for credentials and sends
  them in the Client Info PDU. mstsc sends an empty username and
  password (it expects the server to show a logon screen), so TLS-only
  mode can't authenticate mstsc users. That's a reason to implement NLA.

### MCS

* Channel IDs: I/O channel 1003, virtual channels 1004 and up. The user
  channel ID must not collide with them; we use 1004+len(channels).
* Clients join the user channel, then the I/O channel, then each
  virtual channel, and send Client Info right after the last join.

### Capabilities

* The client resizes its window to the desktop size in our Demand
  Active, but echoes its own requested size in Confirm Active.
* The Windows App's Confirm Active input flags are 0xb1 (no
  INPUT_FLAG_MOUSEX, so no X1/X2 buttons).

### Pointers

* Without the Large Pointer capability, pointers are limited to 96x96.
* A 64x64 32bpp New Pointer update (16 KiB XOR mask) exceeds the 0x3FFF
  PDU limit, so it must be fragmented. With Windows display scaling
  above 100%, cursors are bigger than 32x32 (48x48 at 150%).
* FreeRDP handles fragmented pointer updates and the pointer cache.

## Windows notes

* A process started over SSH (tailcat's no-auth-ssh) runs in the
  interactive session (session 1), so GDI capture and SendInput work
  without a service.
* `Start-Process` with `-RedirectStandardError` keeps the SSH session
  open (the child inherits handles); log to a file instead (`-logfile`).
* Windows 11's scaled I-beam cursor is a color cursor with no alpha
  channel that uses classic AND/XOR inversion. Treating alpha==0 as
  transparent makes it invisible. Send such cursors with xorBpp=24 and
  the AND mask so the client applies (screen AND mask) XOR color.
* Cursor bitmaps with alpha are premultiplied; RDP pointers expect
  straight alpha.
* GDI DIB sections must not be freed while another goroutine may still
  be reading the frame. An earlier use-after-free crashed the server
  with an access violation in bytes.Equal.
