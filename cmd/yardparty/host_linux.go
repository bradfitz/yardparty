// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"errors"
	"flag"
	"os"
	"strings"

	"github.com/bradfitz/yardparty/fbdesk"
	"github.com/bradfitz/yardparty/gnomedesk"
	"github.com/bradfitz/yardparty/rdp"
	"github.com/bradfitz/yardparty/wldesk"
)

var (
	fbDevice      = flag.String("fb", "/dev/fb0", "Linux framebuffer device to share (when not using Wayland)")
	linuxBackend  = flag.String("backend", "auto", `Linux capture backend: "gnome" (Mutter remote desktop API), "wayland" (wlroots protocols), "fb" (framebuffer), or "auto" (GNOME under GNOME, else Wayland if $WAYLAND_DISPLAY is set, else framebuffer)`)
	waylandOutput = flag.String("wayland-output", "", "Wayland output (monitor) name to share; empty means the first")
)

func newPlatformDesktop() (rdp.Desktop, error) {
	switch b := *linuxBackend; {
	case b == "gnome" || b == "auto" && isGNOME():
		return gnomedesk.New(gnomedesk.Options{})
	case b == "wayland" || b == "auto" && os.Getenv("WAYLAND_DISPLAY") != "":
		return wldesk.New(wldesk.Options{Output: *waylandOutput})
	case b == "fb" || b == "auto":
		return fbdesk.New(*fbDevice)
	default:
		return nil, errors.New("unknown -backend " + b)
	}
}

// isGNOME reports whether this looks like a GNOME session.
func isGNOME() bool {
	for _, d := range strings.Split(os.Getenv("XDG_CURRENT_DESKTOP"), ":") {
		if strings.EqualFold(d, "GNOME") {
			return true
		}
	}
	return false
}

func authenticate(ci *rdp.ConnInfo) error {
	return errors.New("no local authentication on Linux yet; use -tailscale-users or -insecure-no-auth")
}

func nlaAuthenticator() rdp.Authenticator { return nil }

func runSubcommand(args []string) bool { return false }
