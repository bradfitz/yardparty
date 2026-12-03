package main

import (
	"errors"
	"flag"

	"github.com/tailscale/winrdp/fbdesk"
	"github.com/tailscale/winrdp/rdp"
)

var fbDevice = flag.String("fb", "/dev/fb0", "Linux framebuffer device to share")

func newPlatformDesktop() (rdp.Desktop, error) {
	return fbdesk.New(*fbDevice)
}

func authenticate(ci *rdp.ConnInfo) error {
	return errors.New("no local authentication on Linux yet; use -tailscale-users or -insecure-no-auth")
}

func nlaAuthenticator() rdp.Authenticator { return nil }

func runSubcommand(args []string) bool { return false }
