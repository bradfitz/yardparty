// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"errors"
	"flag"
	"log"
	"os"
	"strings"

	"github.com/bradfitz/yardparty/fbdesk"
	"github.com/bradfitz/yardparty/gnomedesk"
	"github.com/bradfitz/yardparty/kdetrust"
	"github.com/bradfitz/yardparty/kwindesk"
	"github.com/bradfitz/yardparty/portaldesk"
	"github.com/bradfitz/yardparty/rdp"
	"github.com/bradfitz/yardparty/wldesk"
)

var (
	fbDevice      = flag.String("fb", "/dev/fb0", "Linux framebuffer device to share (when not using Wayland)")
	linuxBackend  = flag.String("backend", "auto", `Linux capture backend: "gnome" (Mutter remote desktop API), "kwin" (KWin's own protocols; see "yardparty kde-setup"), "portal" (xdg-desktop-portal), "wayland" (wlroots protocols), "fb" (framebuffer), or "auto" (GNOME under GNOME; under KDE, KWin if it trusts this program, else the portal; else Wayland if $WAYLAND_DISPLAY is set, else framebuffer)`)
	portalAppID   = flag.String("portal-app-id", kdetrust.DefaultAppID, "with the portal backend, app ID to register with the portal (matching \"yardparty kde-setup\"); empty to skip")
	restoreToken  = flag.String("portal-restore-token", portaldesk.DefaultRestoreTokenFile(), "with the portal backend, file holding the portal's restore token, so access granted once isn't asked for again; empty to ask every time")
	waylandOutput = flag.String("wayland-output", "", "Wayland output (monitor) name to share; empty means the first")
)

func newPlatformDesktop() (rdp.Desktop, error) {
	switch b := *linuxBackend; {
	case b == "gnome" || b == "auto" && isDesktop("GNOME"):
		return gnomedesk.New(gnomedesk.Options{})
	case b == "kwin":
		return kwindesk.New(kwindesk.Options{})
	case b == "auto" && isDesktop("KDE"):
		d, err := kwindesk.New(kwindesk.Options{})
		if err == nil {
			return d, nil
		}
		log.Printf("%v; using the portal", err)
		return newPortalDesktop()
	case b == "portal":
		return newPortalDesktop()
	case b == "wayland" || b == "auto" && os.Getenv("WAYLAND_DISPLAY") != "":
		return wldesk.New(wldesk.Options{Output: *waylandOutput})
	case b == "fb" || b == "auto":
		return fbdesk.New(*fbDevice)
	default:
		return nil, errors.New("unknown -backend " + b)
	}
}

func newPortalDesktop() (rdp.Desktop, error) {
	return portaldesk.New(portaldesk.Options{RestoreTokenFile: *restoreToken, AppID: *portalAppID})
}

// isDesktop reports whether $XDG_CURRENT_DESKTOP names desktop.
func isDesktop(desktop string) bool {
	for _, d := range strings.Split(os.Getenv("XDG_CURRENT_DESKTOP"), ":") {
		if strings.EqualFold(d, desktop) {
			return true
		}
	}
	return false
}

func authenticate(ci *rdp.ConnInfo) error {
	return errors.New("no local authentication on Linux yet; use -tailscale-users or -insecure-no-auth")
}

func nlaAuthenticator() rdp.Authenticator { return nil }

func runSubcommand(args []string) bool {
	if len(args) > 0 && args[0] == "kde-setup" {
		kdeSetup(args[1:])
		return true
	}
	return false
}
