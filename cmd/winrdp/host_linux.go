package main

import (
	"errors"
	"flag"
	"os"

	"github.com/tailscale/winrdp/fbdesk"
	"github.com/tailscale/winrdp/rdp"
	"github.com/tailscale/winrdp/wldesk"
)

var (
	fbDevice      = flag.String("fb", "/dev/fb0", "Linux framebuffer device to share (when not using Wayland)")
	linuxBackend  = flag.String("backend", "auto", `Linux capture backend: "wayland", "fb" (framebuffer), or "auto" (Wayland if $WAYLAND_DISPLAY is set)`)
	waylandOutput = flag.String("wayland-output", "", "Wayland output (monitor) name to share; empty means the first")
)

func newPlatformDesktop() (rdp.Desktop, error) {
	switch b := *linuxBackend; {
	case b == "wayland" || b == "auto" && os.Getenv("WAYLAND_DISPLAY") != "":
		return wldesk.New(wldesk.Options{Output: *waylandOutput})
	case b == "fb" || b == "auto":
		return fbdesk.New(*fbDevice)
	default:
		return nil, errors.New("unknown -backend " + b)
	}
}

func authenticate(ci *rdp.ConnInfo) error {
	return errors.New("no local authentication on Linux yet; use -tailscale-users or -insecure-no-auth")
}

func nlaAuthenticator() rdp.Authenticator { return nil }

func runSubcommand(args []string) bool { return false }
