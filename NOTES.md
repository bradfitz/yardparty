# yardparty notes

Things learned while building a pure Go RDP server: protocol quirks,
client behavior and bugs, and Windows API details. Newest findings are
added to the relevant section.

## Clients tested

| Client | Version | Notes |
|---|---|---|
| FreeRDP (`xfreerdp3`) | 3.32.2 (Ubuntu 24.04) | Most lenient. Accepts things Microsoft clients reject (see below), so passing FreeRDP proves little. |
| mstsc.exe | Windows 11 26200 (client build 26100) | Reference client. Run it on the test host against a loopback listener; see `scripts/mstsc-test.sh`. |
| Windows App (macOS) | client build 68483 | Reports itself as client name e.g. "bradm4". |

## Testing quirks

* FreeRDP under Xvfb driven by `xdotool mousemove` sends the pointer
  position from *before* each warp, so the server always appears one
  move behind. It's the client: `-exp logmouse` shows what arrives.
  Clicks carry their own coordinates and are fine.
* Never type a password into a remote logon screen without first taking
  a screenshot that confirms which account's box has focus. In one
  test, after selecting another account on the lock screen (and seeing
  its box), typed text still went to the locked user's account, causing
  failed logon attempts on the real user's account.
* The SSH-over-tailcat test tunnel is DERP-relayed (about 1.2 MB/s),
  so the first full frame of a large desktop takes a few seconds;
  wait before sending input.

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

Confirmed on the Mac: with the alpha plane, colors are correct.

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

### NLA (CredSSP)

**Status:** a successful NLA logon (CredSSP v6) is verified with the
macOS Windows App and with FreeRDP (using the local test account
`rdptest`). The failure path is verified with FreeRDP (wrong password
gives ERRCONNECT_LOGON_FAILURE). A successful mstsc NLA logon is still
untested.

* We select PROTOCOL_HYBRID (not HYBRID_EX, which would also need the
  Early User Authorization Result PDU) when the client offers it.
* The security package is SSPI "Negotiate" on Windows (AcceptSecurityContext
  etc. via secur32.dll syscalls, no cgo). The client's final
  authentication token arrives in the same TSRequest as pubKeyAuth (and
  clientNonce for CredSSP v5+), and Negotiate may return a final
  output token (SPNEGO mechListMIC) that has to go back with our
  pubKeyAuth reply.
* Sealed CredSSP messages are signature followed by ciphertext.
  DecryptMessage with a SECBUFFER_STREAM + SECBUFFER_DATA pair handles
  this without knowing the trailer size.
* On bad credentials, sending TSRequest.errorCode = STATUS_LOGON_FAILURE
  (0xC000006D, as a negative 32-bit INTEGER) makes FreeRDP report
  ERRCONNECT_LOGON_FAILURE instead of a generic error.
* Our TLS certificate is ECDSA P-256. CredSSP's public key binding uses
  the certificate's subjectPublicKey BIT STRING contents.

### TLS certificates and Tailscale

* RDP clients connecting by IP send no SNI, so the certificate can't be
  chosen by server name alone. We choose per connection in
  GetCertificate using ClientHelloInfo.Conn.RemoteAddr: if it's a
  Tailscale IP and LocalAPI WhoIs knows the peer, present this node's
  cert (first of Status.CertDomains, or the SNI name if it matches one)
  from LocalAPI CertPair; otherwise the self-signed cert.
* CredSSP binds to the public key of the certificate actually presented
  on that connection, so the server records it during the handshake.
* Verified with FreeRDP `/cert:deny` against a Linux tailnet node:
  connecting by MagicDNS name gets the Let's Encrypt cert and is
  trusted. On the Windows host, the macOS Windows App connecting to
  tsurf.corp.ts.net got the Tailscale cert and completed NLA with it.
* The first CertPair on a node that never had a certificate took 34s
  (ACME issuance), longer than a client will wait in the TLS handshake.
  So certificates are fetched in the background (and prefetched at
  startup), and a handshake waits at most 3s before falling back to the
  self-signed cert.
* The Windows App connects to both the IPv4 and IPv6 Tailscale address
  in parallel and drops the loser right after the X.224 request.
* Pulling in tailscale.com/client/local grows the Windows binary from
  about 8.4 MB to 14.5 MB.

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

### Dynamic virtual channels and Display Control

* drdynvc: the server sends a Capabilities Request (we use version 2,
  which has priority charges but no compression), then Create Requests
  for the channels it offers; each DVC PDU travels as one static
  channel message (at most 1600 bytes), with DATA_FIRST + DATA for
  larger messages.
* Microsoft clients and FreeRDP don't send Bitmap Codecs or Surface
  Commands capability sets even when the server's Demand Active
  advertises them (tried with `-exp advcodecs`); richer codecs need the
  graphics pipeline (RDPGFX) over drdynvc instead.
* Display Control: after the server's Caps PDU, the client sends a
  Monitor Layout whenever its window size changes (FreeRDP needs
  `/dynamic-resolution` and only sends one on an actual window resize).
  The server applies the latest layout after 400ms of quiet, choosing
  the largest display mode that fits (a physical panel only has fixed
  modes), which triggers Deactivation-Reactivation. The original mode
  is restored (ChangeDisplaySettings(NULL)) when that client
  disconnects. Verified on the test host: a 1950x1230 request selected
  1920x1200 and disconnecting restored 2496x1664. Also verified by the
  user with the macOS Windows App.
* TODO: if the service stops (or is redeployed) while a client has
  changed the resolution, nothing restores it until the next
  Display Control client disconnects or a reboot.

### Graphics pipeline (RDPGFX)

* Clients with RNS_UD_CS_SUPPORT_DYNVC_GFX_PROTOCOL (0x100) in their
  earlyCapabilityFlags get the "Microsoft::Windows::RDS::Graphics"
  dynamic channel. The client speaks first (CapsAdvertise); FreeRDP
  3.32 offers 8.0 through 10.7, mstsc 8.0 through 10.6. We confirm 10.0
  with AVC_DISABLED (or 8.1/8.0 without AVC420), then send
  ResetGraphics (its PDU is always exactly 340 bytes), CreateSurface
  and MapSurfaceToOutput, then frames: StartFrame, WireToSurface1
  tiles, EndFrame.
* Every server-to-client GFX message must be wrapped in
  RDP_SEGMENTED_DATA (0xE0 single or 0xE1 multipart, segments up to
  65535 bytes) with an RDP8 bulk header byte; 0x04 (RDP8, not
  compressed) works with FreeRDP and mstsc.
* Planar data in WireToSurface1 is top-down (legacy bitmap updates are
  bottom-up) and needn't be padded to a multiple of 4 pixels.
* Clients acknowledge each frame (FrameAcknowledge); the server sends
  at most 3 unacknowledged frames, which bounds latency on slow links.
  A queueDepth of 0xFFFFFFFF means the client won't acknowledge.
* mstsc answered our drdynvc version 2 capabilities with version 3.
* The macOS Windows App's own log is the key debugging tool:
  ~/Library/Containers/com.microsoft.rdc.macos/Data/Library/Logs/Windows App/*.log
  names the failing function and reason (much better than 0x200d).
  Windows App can be installed with `brew install --cask windows-app`
  and driven with `open -a "Windows App" file.rdp` plus AppleScript
  (Accessibility permission) to answer its "Connect to ...?" sheet
  (unnamed buttons; the last one connects) and certificate sheet
  ("Continue"); see the test scripts described in the session notes.
* The Windows App's GFX decoder needs a 32bpp session: when it was set to
  16-bit color and we demanded 24bpp, caps negotiation failed with
  "Pixel format 0 is not supported" / "CreateOutput failed". If we
  demand 32bpp it works, even though the client still confirms 16bpp
  in Confirm Active (which then applies only to legacy updates).
* The Windows App rejects classic RemoteFX (CAVIDEO) in GFX: "Invalid
  codec ID was used" in DecodeWireToSurface1. It's off by default now
  (`-exp rfx` enables it for mstsc/FreeRDP).
* It accepts RemoteFX Progressive (codec 0x0009, sent with
  WireToSurface2 and a codec context ID; tiles are addressed on the
  whole surface). We send non-progressive "simple" tiles: the RemoteFX
  tile encoding with RLGR1, the original DWT (region flags 0, no
  Reduce-Extrapolate) and no sub-band diffing, so it reuses the
  RemoteFX encoder. Note RFX_COMPONENT_CODEC_QUANT orders the bands
  LL3, HL3, LH3, HH3, HL2, LH2, HH2, HL1, LH1, HH1 (HL before LH,
  unlike TS_RFX_CODEC_QUANT). This is the default photo codec now
  (`-exp noprog` for planar only). Verified with FreeRDP and (no decode
  errors; not yet visually) the macOS Windows App.
* The macOS Windows App disconnected with 0x200d when (a) it confirmed
  16bpp in Confirm Active while we kept sending legacy bitmaps at the
  24bpp we had demanded, and (b) the first full frame went out as
  legacy bitmap updates a moment before its GFX caps arrived. The
  server now adopts the client's confirmed color depth and holds
  frames for up to 3s while a GFX-capable client completes the GFX
  handshake. (That session's earlyCapabilityFlags were 0x7ad, without
  RNS_UD_CS_WANT_32BPP_SESSION; earlier sessions sent 0x7af.)

### Bulk compression (ZGFX) and lag on slow links

* Server-to-client GFX data can be RDP 8.0 bulk compressed (LZ77 over
  a 2.5 MB history shared across all of a channel's messages, with a
  static Huffman token table; [MS-RDPEGFX] 3.1.9.1). Every GFX client
  must decompress it, and Windows servers always use it. Our greedy
  hash-chain compressor took a scrolling console from 1.8 MB/s of
  planar output to 43-98 KB/s on the wire (20-40x), since scrolled
  text matches data already sent. Verified against a reference
  decoder and with the macOS Windows App.
* The compressor history must match the client's exactly, so messages
  must be compressed and sent in channel order under one lock.
* Lag over Wi-Fi was server-side: single-threaded tile encoding took
  50-170ms per busy 2496x1664 frame (now parallel), and frame sizes
  were large. The macOS Windows App suspends GFX frame
  acknowledgements (queueDepth 0xFFFFFFFF in its first ack), so TCP is
  the only flow control; a 256 KB send buffer cut throughput to
  ~2.5 MB/s without helping, so it's 1 MB.
* Desktop Duplication reports no move rectangles for console
  scrolling; moves (sent as SurfaceToSurface) rarely trigger.

### RemoteFX in the graphics pipeline (CAVIDEO)

* Tiles whose planar encoding is over 30% of raw are photographic and
  are sent with RemoteFX instead (lossy DWT): a photo-like 64x64 tile is
  about 7% of raw at about 37 dB PSNR; text and UI stay lossless planar.
  On the test host's 1856x1392 desktop with a large photo open, a full
  frame was 23.7% of raw with planar only and 8.2% with the hybrid (206
  of 638 tiles RemoteFX).
* mstsc rejects a CAVIDEO WireToSurface1 that carries many tiles
  across a surface-sized destRect (event log: "GfxEventDecodingW2S1PduFailed
  (error code 0x80070057)", disconnect reason 4360 = 0x1108), although
  FreeRDP accepts it. One tile per WireToSurface1, with the tile as the
  destRect and channel size 64x64, works with both.
* mstsc also requires the RemoteFX header blocks (sync, codec versions,
  channels, context) in every CAVIDEO message; without them it fails
  with 0x80004005. [MS-RDPRFX] allows repeating them.
* RLGR1 vs RLGR3 wasn't the problem (I first suspected mstsc's
  hardware decoder only took RLGR3); we use RLGR3 anyway, which is about
  5% larger than RLGR1.
* RLGR details that matter: when the input ends inside a zero run, the
  encoder must emit the full-run 0 bits, then a terminating 1 and the
  partial run length in k bits (the decoder keeps reading 0 bits as
  runs until it sees a 1). In RLGR3, the first value of a pair is
  written in bits.Len(sum) bits (the spec's "ceil(log2)" comment would
  give 0 bits for a sum of 1).
* Samples are fixed point with 5 fractional bits (like decoders), so
  the quantization shift for factor q is q-1 (the spec's real-valued
  scale is 2^(q-6)). The forward low-pass lifting step uses +1 rounding
  so it exactly inverts the decoder's even-sample step.
* mstsc's GFX event log entries (event 1404 and 226 in the RDPClient
  Operational log) name the failing PDU and HRESULT; much more useful
  than the generic disconnect reason.

### Desktop size changes in GFX sessions

* In a GFX session, a desktop size change is handled with just
  ResetGraphics plus a new surface, without Deactivation-Reactivation.
  With reactivation, the macOS Windows App drops its dynamic channels
  ("Data for non-existent channel id=1" in its log, and GFX output to a
  closed channel) and logs "Invalid source/destination pointers".
  FreeRDP, mstsc and the Windows App all resize their output on
  ResetGraphics alone. Legacy (non-GFX) sessions still use
  Deactivation-Reactivation.

### Desktop size changes

* Deactivation-Reactivation works with FreeRDP, mstsc and on real
  Windows resolution changes (ChangeDisplaySettings 2496x1664 to
  1920x1200 and back): server sends Deactivate All and a new Demand
  Active; the client replies with Confirm Active and repeats
  Synchronize, Control (cooperate, request control) and Font List,
  after which frames resume at the new size. The client resizes its
  window. We keep the same shareId.
* We reset our pointer cache tracking on reactivation in case the
  client discarded its cache.
* Once (not reproducible), a reactivation over the slow DERP-relayed
  SSH test tunnel took 22s before the client's Confirm Active arrived.
  Watch for this; it may be backlog, and it argues for flow control
  (bounded data in flight) for slow links.

### Pointers

* Without the Large Pointer capability, pointers are limited to 96x96.
* A 64x64 32bpp New Pointer update (16 KiB XOR mask) exceeds the 0x3FFF
  PDU limit, so it must be fragmented. With Windows display scaling
  above 100%, cursors are bigger than 32x32 (48x48 at 150%).
* FreeRDP handles fragmented pointer updates and the pointer cache.

### Clipboard (cliprdr)

* Static virtual channel chunks carry a CHANNEL_PDU_HEADER (total
  length, FIRST/LAST flags). If the client's CS_NET options for the
  channel include CHANNEL_OPTION_SHOW_PROTOCOL, server chunks must set
  CHANNEL_FLAG_SHOW_PROTOCOL. We advertise VCCAPS_NO_COMPR, so client
  chunks are never compressed.
* Server sends Clipboard Capabilities then Monitor Ready; the client
  replies with its capabilities and an initial Format List (empty from
  FreeRDP even when the X clipboard has text: it only announces
  changes made after connecting).
* We fetch CF_UNICODETEXT eagerly when the client announces it, rather
  than using delayed rendering, and announce local changes by polling
  GetClipboardSequenceNumber every 250ms. The sequence number returned
  after our own SetClipboardData suppresses echoing it back.

### Audio (rdpsnd)

* Server sends Formats (version 8, PCM 48 kHz and 44.1 kHz 16-bit
  stereo), the client answers with its formats (indices into *its*
  list are what wFormatNo refers to), the server sends Training, the
  client confirms, then audio flows as Wave2 PDUs (version >= 8) or
  WaveInfo+Wave pairs, 20 ms per block. Each block is confirmed; we
  drop audio when more than 25 blocks (500ms) are unconfirmed rather
  than add latency. FreeRDP (`/sound:sys:fake`) and the macOS Windows
  App both use version 8 and confirm every block.
* Windows capture: WASAPI loopback (AUDCLNT_STREAMFLAGS_LOOPBACK) on the
  default render endpoint, from the SYSTEM helper in the console
  session. The shared-mode mix format was 48 kHz stereo float32
  (WAVE_FORMAT_EXTENSIBLE). Loopback delivers no packets during
  silence.
* WAVEFORMATEX is 18 bytes in C, but the equivalent Go struct is padded
  to 20, so unsafe.Sizeof gives the wrong offset for the
  WAVEFORMATEXTENSIBLE fields that follow it (this misdetected float
  samples as integers).

## Windows notes

* Screen capture uses the DXGI Desktop Duplication API (part of every
  Windows 8+ edition, Home included), with GDI as the fallback. The
  COM interfaces are called through their vtables from Go (GUIDs and
  method indices from the SDK headers; note IID_IDXGIOutput1 is
  00cddea8-939b-4b83-a340-a685226666cc).
* Idle CPU with a client connected to a 2496x1664 desktop: GDI polling
  at 30 fps used 34% of a core. Desktop Duplication brought it to about
  2-3%, but only after:
  * using its dirty and move rects so the server compares and copies
    only changed regions (copying the whole 16 MB frame per tick alone
    cost about 7%);
  * copying only dirty regions to the staging texture
    (CopySubresourceRegion instead of CopyResource);
  * running AcquireNextFrame on its own thread with a long (1s)
    timeout instead of polling with timeout 0 from the frame loop: each
    AcquireNextFrame that returns without a frame costs several ms of
    CPU, so a 30 Hz poll alone used about 14%.
* Go's CPU profiler on Windows counts time blocked in syscalls, so a
  thread blocked in AcquireNextFrame shows up as cgocall samples; use
  per-thread TotalProcessorTime (Get-Process .Threads) to find real
  CPU use.
* Desktop Duplication works on the Winlogon desktop (UAC prompt) when
  the capture thread runs as SYSTEM and is attached to it; the
  duplication must be recreated after each desktop switch (it reports
  access lost).

* Running as the service's SYSTEM helper in the console session, the
  desktop thread follows the input desktop to Winlogon: the lock and
  logon screens are captured, and clicks reach them (verified on the
  test host with the console at the logon screen while the user's own
  session was attached to Microsoft RDP).
* The helper is started with a duplicated SYSTEM token whose
  TokenSessionId is set to the console session (CreateProcessAsUser,
  lpDesktop `winsta0\default`), inside a kill-on-close job object.
* The service owns the listener and all RDP state; the helper is only a
  capture/input agent (package deskipc over inherited anonymous pipes),
  so a helper restart on a console session change doesn't drop RDP
  connections: the service's proxy desktop serves the last frame until
  the new helper connects, then pulls a full frame from it.
* Verified on the test host with the macOS Windows App: signing out and
  back in (a new console session, so a new helper) keeps the RDP
  connection open.
* UAC works through the service: an elevation prompt raised by a
  process in the user's session appears on the secure desktop, is
  captured, and a remote click on Yes goes through, all within one RDP
  connection.
* An authorized-but-not-allowed user (valid NLA, not the console owner
  or in -allow-users) is disconnected right after Client Info; the
  client shows a generic error. TODO: send a Set Error Info PDU first
  so the client can show a meaningful message.
* When a user's session is attached to Microsoft RDP (Pro), the console
  gets a different, empty session (it was session 4 on the test host)
  showing the logon screen.
* Before the service existed, while the workstation was locked, the lock screen ran on the secure
  (Winlogon) desktop, which a process running as the user can't
  capture or send input to, and clients see a black screen with just
  a cursor. Unlocking at the keyboard fixes it. Supporting the lock
  screen, UAC prompts and pre-login access needs a SYSTEM service that
  can attach to the Winlogon desktop.
* A *disconnected* session (for example after its Microsoft RDP client
  disconnects) has no display, so GDI capture returns black too.

* Each thread is attached to one desktop (Default, or Winlogon for the
  lock screen, UAC and logon UI), and GDI capture, GetCursorInfo and
  SendInput only work on the thread's own desktop. windesk runs all of
  a Desktop's Win32 calls on one locked OS thread that follows the input
  desktop (OpenInputDesktop + SetThreadDesktop) and rebuilds its GDI
  state after a switch. As a normal user, OpenInputDesktop fails while
  Winlogon is active, so the thread stays on Default.
* A process started over SSH (tailcat's no-auth-ssh) runs in the
  interactive session (session 1), so GDI capture and SendInput work
  without a service.
* `Start-Process` with `-RedirectStandardError` keeps the SSH session
  open (the child inherits handles); log to a file instead (`-logfile`).
* Windows 11's scaled I-beam cursor is a color cursor with no alpha
  channel that uses classic AND/XOR inversion. Treating alpha==0 as
  transparent makes it invisible. Send such cursors with xorBpp=24 and
  the AND mask so the client applies (screen AND mask) XOR color.
* Setting the clipboard needs an owner window (with OpenClipboard(NULL),
  EmptyClipboard leaves no owner and SetClipboardData fails), and the
  owner's thread must pump messages, since other apps' clipboard calls
  send it messages synchronously. We use a message-only window on a
  dedicated locked thread that waits in MsgWaitForMultipleObjects.
* Cursor bitmaps with alpha are premultiplied; RDP pointers expect
  straight alpha.
* GDI DIB sections must not be freed while another goroutine may still
  be reading the frame. An earlier use-after-free crashed the server
  with an access violation in bytes.Equal.

## Platform backends

* The protocol (rdp), the helper protocol (deskipc) and the synthetic
  desktop are portable Go. Each OS supplies, in cmd/yardparty/host_$GOOS.go:
  newPlatformDesktop, authenticate, nlaAuthenticator and runSubcommand
  (see cmd/yardparty/host.go).
* Windows: windesk (DXGI/GDI capture, SendInput, WASAPI, clipboard,
  display modes) plus winsvc (service, SYSTEM helper) and SSPI NLA.
* Linux: fbdesk shares a framebuffer device (/dev/fb0, mmapped; any
  16/24/32 bpp layout via FBIOGET_VSCREENINFO) and injects input via
  /dev/uinput (absolute pointer + keyboard; RDP set-1 scancodes equal
  Linux key codes for basic keys, plus a table for E0 keys). Needs
  root (or the video group plus uinput access). Verified on an EC2 VM's
  simpledrm console framebuffer. There's no local password check or NLA
  on Linux yet; use -tailscale-users (authorize Tailscale peers by
  login, via LocalAPI WhoIs) or -insecure-no-auth.
* On modern Raspberry Pi OS with a desktop (KMS/Wayland), /dev/fb0 is
  fbdev emulation and won't show the desktop; fbdesk suits console and
  framebuffer kiosk apps. A DRM/KMS or Wayland capture backend would be
  needed for the desktop.
* macOS: macdesk (cgo + Objective-C): ScreenCaptureKit capture of the
  main display at its point size (so mouse coordinates map directly to
  global display coordinates), copying only ScreenCaptureKit's dirty
  rects; CGEvent input (PC scancode -> kVK table, Windows keys ->
  Command, tracked modifier flags, click state for double clicks,
  Unicode typing); NSPasteboard text clipboard. Needs the Screen
  Recording and Accessibility (TCC) permissions for the responsible
  process (when run over SSH, whatever launched the SSH server).
  Without Screen Recording, SCShareableContent fails with "The user
  declined TCCs for application, window, display capture".
  Processes started over tailcat SSH (tailcat runs in a detached
  screen session) aren't attributed to Terminal, so they lack the
  grant even though Terminal has it; `open -a Terminal x.command`
  launches the server with Terminal as the responsible process.
  macOS 15+ also periodically shows a "requesting to bypass the system
  private window picker" alert; capture works while it's pending.
* ScreenCaptureKit dirty rects are relative to the previous frame, so
  with several connections each Desktop keeps its own copy and
  accumulates dirty rects (otherwise a second client only ever gets
  deltas over black). Verified with the Windows App and FreeRDP
  connected at once: capture, clicks, double clicks (click state),
  drags, scrolling, typing, Cmd (Windows key) shortcuts and clipboard
  in both directions all work.
* macOS cursor shapes: [NSCursor currentSystemCursor] returns the
  system-wide cursor (from any app, even in a windowless process), and
  CGEventGetLocation(CGEventCreate(NULL)) its position. Rendered at one
  pixel per point to match the capture (the arrow comes out 28x40 with
  its shadow). Verified arrow and I-beam shapes in FreeRDP.
* macOS audio: the same SCStream captures system audio
  (capturesAudio, 48 kHz, 2 channels, excludesCurrentProcessAudio),
  delivered as float32 non-interleaved PCM in 10ms (960-frame)
  buffers. CMSampleBufferGetAudioBufferListWithRetainedBlockBuffer
  needs its size queried first; a fixed-size AudioBufferList fails
  with -12737 (kCMSampleBufferError_ArrayTooSmall). Capture works
  even with the output muted at volume 0. Like dirty rects, the audio
  is fanned out per connection (capped at one second per view).
* ScreenCaptureKit's first frame takes a moment; Capture waits up to
  3s for it rather than starting the session with a placeholder.
* The portable server (with -synth) also runs on macOS; the Mac's own
  Windows App connected to it over localhost with GFX, audio and
  Display Control working.

## Wayland (wldesk)

* wldesk speaks the Wayland wire protocol directly (no libwayland, no
  cgo): wlr-screencopy-unstable-v1 for capture into wl_shm buffers
  (memfd, fds passed with SCM_RIGHTS), zwlr_virtual_pointer_v1 and
  zwp_virtual_keyboard_v1 for input. Works with wlroots compositors
  (sway, labwc, Wayfire, Hyprland; Raspberry Pi OS uses labwc). GNOME
  and KDE need xdg-desktop-portal + PipeWire instead (not written).
* copy_with_damage holds the copy until the output changes, so the
  capture loop runs in its own goroutine and an idle desktop costs
  nothing (0.6% CPU idle with a blinking terminal cursor). The first
  copy is a plain copy (full frame); later damage is relative to this
  client's previous copy, so per-connection fan-out (package fanout,
  shared with macdesk) is needed.
* The virtual keyboard needs an XKB keymap before any key; we embed a
  US keymap (xkbcomp output of evdev+aliases(qwerty), pc+us+inet(evdev))
  and send evdev codes, so RDP scancodes map by position as usual.
* wlroots doesn't derive modifier state from a virtual keyboard's key
  events: without an explicit modifiers request, Shift+1 types "1".
  wldesk tracks depressed and locked XKB modifiers (Shift 0x1, Lock
  0x2, Control 0x4, Mod1/Alt 0x8, Mod2/NumLock 0x10, Mod4/Super 0x40).
* Tested on a Raspberry Pi 4 (Raspberry Pi OS on Debian 13, labwc
  0.20.2 with wlroots 0.20.2, 1600x900 HDMI) on 2026-12-03: wldesk
  captured the real desktop on the first try (running as the desktop
  user with XDG_RUNTIME_DIR=/run/user/1000 and WAYLAND_DISPLAY=wayland-0),
  and typing, clicks, window dragging and clipboard both ways worked.
  The first full frame took 132ms to encode on the Pi 4; later updates
  1 to 35ms. The test link was relayed at about 16 KB/s, so latency and
  frame rates from that session say nothing about real performance;
  measure again on a LAN. Still untested: scaled or rotated outputs,
  multiple monitors.
* fbdesk on the same Pi: with the desktop running on VT 7, chvt 2 shows
  the text console in /dev/fb0 (16bpp RGB565 at 1600x900 under KMS
  fbdev emulation), and fbdesk shared it, with uinput typing at the
  login prompt.
* Testing without a GPU or display: run sway headless with
  WLR_BACKENDS=headless WLR_LIBINPUT_NO_DEVICES=1 WLR_RENDERER=pixman
  and a private XDG_RUNTIME_DIR; grim confirms screencopy works. With
  the headless backend the cursor is software-rendered into the
  output, so it shows up in captures.
* Clipboard: zwlr_data_control_manager_v1 lets an unfocused client
  read and set the selection. Offers arrive as server-created objects
  (data_offer, then offer events listing MIME types, then selection);
  text is read by passing a pipe's write end in receive. Setting it
  means creating a source and answering its send events (which carry
  an fd, so the wire layer queues received fds in order). We see our
  own selection come back as a selection event and ignore it while our
  source is live; wlroots cancels the old source before announcing a
  new selection, so the ordering is reliable.
* Verified on sway 1.9 (wlroots 0.17) and labwc 0.7 with FreeRDP:
  capture, damage updates, typing with Shift and Ctrl shortcuts,
  clicks (focus between tiled windows), window dragging, wheel
  scrolling, and clipboard text both ways (with wl-copy/wl-paste).

## GNOME (gnomedesk) and PipeWire (pipewire)

* gnomedesk uses Mutter's own D-Bus APIs (org.gnome.Mutter.RemoteDesktop
  and .ScreenCast, as gnome-remote-desktop does) rather than the
  xdg-desktop-portal: no consent dialog, and it works in a headless
  session. Flow: RemoteDesktop.CreateSession, read its SessionId,
  ScreenCast.CreateSession({remote-desktop-session-id}),
  RecordMonitor("", {cursor-mode: 2 (metadata)}), RemoteDesktop
  Session.Start, then wait for the stream's PipeWireStreamAdded(node).
  Sessions belong to the D-Bus connection that created them (they
  vanish when it disconnects), so use a private connection.
* Input: NotifyPointerMotionAbsolute(stream path, x, y),
  NotifyPointerButton(evdev button), NotifyPointerAxisDiscrete,
  NotifyKeyboardKeycode(evdev code) and NotifyKeyboardKeysym, which
  makes Unicode typing possible (keysym = code point for Latin-1, else
  0x01000000 | code point). Unlike wlroots, Mutter tracks modifiers
  from the key events itself.
* Clipboard: EnableClipboard, then SelectionOwnerChanged signals; read
  with SelectionRead(mime) -> fd. Mutter sends the "mime-types" option
  as a one-element struct, signature (as), not a bare as. Setting:
  SetSelection({mime-types}), then answer SelectionTransfer(mime,
  serial) with SelectionWrite(serial) -> fd and SelectionWriteDone.
* package pipewire is a pure-Go PipeWire client (no libpipewire) that
  consumes a video stream: it creates a client-node with one input
  port, lets WirePlumber link it to the target (node.target +
  node.autoconnect, as pw_stream does), receives the negotiated Format
  (BGRx from Mutter when no modifier is offered, so shared memory
  rather than DMA-BUF), maps the buffers announced with add_mem, and
  runs the graph cycle by hand: on each eventfd wakeup it reads the
  spa_io_buffers area, consumes the frame, writes NEED_DATA, marks its
  activation FINISHED and decrements the driver's pending count,
  waking it when it reaches zero. Every Core.ping must be answered
  with pong, or nothing progresses. pipewire/PROTOCOL.md has the
  details, extracted from the PipeWire 1.0.5 source.
* A GStreamer trace is a handy reference: PIPEWIRE_DEBUG="4,mod.protocol-native:5,conn.protocol-native:5"
  gst-launch-1.0 pipewiresrc path=NODE ! ... logs every message with
  its POD contents.
* Mutter's frames carry VideoDamage metadata (applied directly to the
  fan-out screen) and cursor metadata (position, hotspot and, when it
  changes, an RGBA bitmap), so gnomedesk implements PointerSource.
* Open issue, seen on headless gnome-shell 46: the cursor metadata
  lags. A frame recorded for a pointer event still shows the cursor
  state from before the event, and no follow-up frame arrives until
  the next event, so after the mouse stops the client can show the
  previous cursor shape (an arrow over a text field, say). Re-sending
  the same position or nudging a pixel didn't help. Possibly specific
  to headless Mutter, where nothing repaints when only the cursor
  moves; check on a real GNOME desktop.
* Testing: dbus-run-session with pipewire, wireplumber and
  gnome-shell --headless --virtual-monitor 1280x800 --wayland, with a
  private XDG_RUNTIME_DIR. Apps launched from the overview often fail
  there (no systemd, no GPU); start foot directly with WAYLAND_DISPLAY.
* Verified with FreeRDP against headless GNOME 46 and PipeWire 1.0.5:
  capture with damage, typing (Shift, Super), clicks, cursor shapes
  (with the lag above) and clipboard both ways, including Unicode.
* KDE Plasma isn't supported yet; it needs the xdg-desktop-portal
  RemoteDesktop/ScreenCast portals (with a consent dialog), feeding the
  same pipewire package via OpenPipeWireRemote (ConnectVideoFD).

## KDE Plasma (portaldesk, kwindesk, kdetrust)

Two backends, from source reading of KWin, xdg-desktop-portal(-kde)
5.27.11 and 6.8.4 and testing on Plasma 5.27 (Ubuntu 24.04):

* portaldesk: the xdg-desktop-portal RemoteDesktop + ScreenCast
  portals (CreateSession, SelectDevices with persist_mode=2 and a
  saved restore_token, SelectSources, Start, OpenPipeWireRemote, then
  Notify* input). Every call answers through a Request object's
  Response signal at /org/freedesktop/portal/desktop/request/SENDER/TOKEN
  (SENDER = unique name without ':' and with '.' -> '_'); subscribe
  before calling. persist_mode/restore_token belong on SelectDevices;
  on SelectSources they're an error for remote desktop sessions.
  Works for any desktop with a RemoteDesktop portal (also GNOME).
* kwindesk: KWin's zkde_screencast_unstable_v1 (stream_output ->
  created(node) in the user's normal PipeWire daemon; bind at most
  version 5, since 6 deprecates created in favor of an object serial)
  and org_kde_kwin_fake_input (authenticate first; KWin approves it;
  pointer_motion_absolute in global logical coordinates, evdev buttons
  and keys, keyboard_keysym from version 6 = Plasma 6), plus the
  data-control clipboard (zwlr before KWin 6.4, ext from 6.4; same
  messages, so wlclient.DataControl handles both).
* KWin trust: from 5.27 through 6.7, KWin offers fake input and
  screencast only to clients whose /proc/PID/exe matches the first
  word of Exec= in a .desktop file (searched via KSycoca in
  applications/ under XDG_DATA_HOME and XDG_DATA_DIRS) listing them in
  X-KDE-Wayland-Interfaces. 5.27 also checks a sha256 of the binary,
  so restart the server after replacing it. Plasma 6.8 dropped the
  check for unsandboxed clients. Verified on 5.27: refused without the
  file, accepted right after "yardparty kde-setup" wrote it, with no
  KWin restart.
* Portal consent: Plasma 5.27's portal shows only a notification, no
  dialog, when the caller has no app ID, and can't persist remote
  desktop grants (no restore token comes back). Plasma 6 honors
  persistence. Plasma 6.3+ skips the dialog for app IDs pre-authorized
  in the permission store: SetPermission("kde-authorized", true,
  "remote-desktop", APPID, ["yes"]), as krdp's settings do.
  "yardparty kde-setup -preauthorize" does that (as the target user,
  on their session bus).
* App IDs for unsandboxed apps: xdg-desktop-portal 1.18 derives them
  from the systemd unit name (app-ID.service or app-ID-RAND.scope;
  dashes split launcher names, so IDs must be reverse-DNS without
  dashes); 1.20+ also accepts org.freedesktop.host.portal.Registry.Register
  as the connection's first call, and requires ID.desktop to exist.
  The same ID.desktop serves as KWin's trust file.
* Clipboard portal: only Plasma 6.4+; on older Plasma, portaldesk has
  no clipboard (kwindesk uses data-control instead).
* Testing headless is hard: KWin 5.27's virtual backend never emits
  outputChange, so its screencasts produce no frames (GStreamer gets
  none either); KWin 6's virtual backend needs a GPU render node for
  OpenGL (screencast needs GL) and the KDE portal refuses sessions
  without screencast. Nested KWin in headless sway rendered black on
  this GPU-less box. So frames, input and the Plasma 6 paths (dialog,
  restore token, pre-authorization) remain UNTESTED; test on real
  hardware (the Pi has a GPU and Debian trixie's Plasma 6.3).

## SPICE (spicedesk)

* spicedesk is a pure-Go SPICE client, so the desktop can be a QEMU
  VM's console from the firmware on (no guest software needed):
  yardparty -spice 127.0.0.1:5930. Start QEMU with
  -spice port=5930,addr=127.0.0.1,disable-ticketing=on and, for
  absolute mouse positioning, -device qemu-xhci -device usb-tablet.
  Protocol source: spice-protocol's protocol.h and spice-common's
  spice.proto (message numbers follow declaration order; base channel
  messages start at 1, channel-specific ones at 101, display drawing
  commands at 302).
* Each channel (main, display, inputs, cursor) is its own TCP
  connection: link header ("REDQ", version 2.2) + SpiceLinkMess with
  capabilities (auth selection, SPICE auth, mini header), reply with a
  1024-bit RSA public key (DER), then the auth mechanism and the
  RSA-OAEP(SHA-1) encrypted NUL-terminated password (sent even with
  ticketing disabled), then a 32-bit result. Messages then use the
  6-byte mini header. The server's set_ack(generation, window) must be
  answered with ack_sync and an ack every window messages.
* The main channel's init carries the session ID the other channels
  link with; send attach_channels, and mouse_mode_request(client) when
  the server supports client mode (it does when the VM has a USB tablet).
* The display channel accepts preferred_compression(OFF) (capability
  PREF_COMPRESSION), so QEMU sends uncompressed bitmaps without any
  -spice image-compression setting; JPEG images and MJPEG video
  streams are decoded with image/jpeg. Pointers in messages are 32-bit
  offsets from the message start. Bitmaps are bottom-up unless
  flagged TOP_DOWN.
* Keys are PC/AT set 1 scancodes as RDP sends them; extended keys are
  sent as 0xE0 | scancode<<8, releases set 0x80 on the scancode byte,
  Pause is 0x451DE1 / 0xC59DE1. Client-mode mouse positions are in
  surface coordinates (the guest's tablet saw exactly the scaled RDP
  positions); limit unacknowledged motion messages like spice-gtk
  (the server acks every 4).
* Verified with QEMU 8.2 (std VGA and QXL) booting TinyCore: SeaBIOS
  and iPXE text screens, the ISOLINUX menu (arrow keys and Enter), mode
  changes 720x400 -> 1024x768, typing at a shell, and absolute tablet
  events. (TinyCore's Xvesa only reads the PS/2 mouse, so it ignores
  the tablet.) Untested: the cursor channel with a QXL guest driver,
  and video streams.
* Testing gotcha: FreeRDP's window takes the desktop's size (720x400 in
  text mode), and with no window manager, X sends keys to the window
  under the pointer, so xdotool input outside it silently goes nowhere.
