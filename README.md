# yardparty

Everybody's invited, including Windows Home!

yardparty is a pure-Go RDP server for sharing a computer's real screen,
keyboard and mouse: the console session, not a separate remote session.
It works with Microsoft's clients (mstsc and the Windows App) and
FreeRDP, and runs on machines that have no RDP server of their own,
like Windows Home, macOS and Linux desktops.

It is mainly meant as a library for programs that want to embed an RDP
server and bring their own authentication (such as checking a Tailscale
peer's identity), with a small command, `cmd/yardparty`, on top.

## Features

* TLS and NLA (CredSSP), with the protocol written from Microsoft's
  specifications.
* Graphics pipeline (MS-RDPEGFX) with planar, RemoteFX and RemoteFX
  Progressive codecs and ZGFX compression, plus legacy bitmap updates
  for older clients; frame acknowledgement for slow links.
* Cursor shapes, text clipboard in both directions, audio output and
  Display Control (resizing the client window resizes the remote
  desktop, where the platform allows it).

## Platforms

| Package | Platform | Capture | Input |
|---|---|---|---|
| `windesk`, `winsvc` | Windows (including Home) | Desktop Duplication (GDI fallback) | SendInput; runs as a service that follows the console session through sign-in and lock screens |
| `macdesk` | macOS (cgo) | ScreenCaptureKit | CGEvent |
| `gnomedesk` | GNOME (Mutter) | Mutter ScreenCast over PipeWire | Mutter RemoteDesktop D-Bus API |
| `wldesk` | wlroots Wayland compositors (labwc on Raspberry Pi OS, sway, Hyprland, Wayfire) | wlr-screencopy | virtual pointer and keyboard protocols |
| `fbdesk` | Linux framebuffer consoles | `/dev/fb0` | `/dev/uinput` |

Everything except macOS is pure Go and cross-compiles without cgo,
including the PipeWire client (package `pipewire`) and the Wayland
client in `wldesk`. KDE Plasma isn't supported yet.

## Using the command

```
go install github.com/bradfitz/yardparty/cmd/yardparty@latest
yardparty -listen :3390
```

On Windows, `yardparty install` sets it up as a service. On Linux,
`-backend` picks the capture method (`auto` by default). Run
`yardparty -help` for the rest.

## Using the library

Implement `rdp.Desktop` (or use one of the packages above) and run an
`rdp.Server`:

```go
srv := &rdp.Server{
	TLSConfig: tlsConfig,
	NewSession: func(ci *rdp.ConnInfo) (rdp.Desktop, error) {
		// Decide whether ci may connect, then:
		return wldesk.New(wldesk.Options{})
	},
}
log.Fatal(srv.Serve(ln))
```

## Status

Young, but working: tested against mstsc, the macOS Windows App and
FreeRDP on Windows 11, macOS 26, GNOME 46, sway, labwc (including on
a Raspberry Pi 4) and the Linux console. NOTES.md
collects protocol quirks, client bugs and platform details learned
along the way.

## License

BSD 3-Clause; see LICENSE.
