//go:build darwin && cgo

package main

import (
	"errors"
	"log"

	"github.com/tailscale/winrdp/macdesk"
	"github.com/tailscale/winrdp/rdp"
)

func newPlatformDesktop() (rdp.Desktop, error) {
	if screen, ax := macdesk.Permissions(); !screen || !ax {
		log.Printf("macdesk: permissions: Screen Recording %v, Accessibility %v", screen, ax)
	}
	return macdesk.New()
}

func authenticate(ci *rdp.ConnInfo) error {
	return errors.New("no local authentication on macOS yet; use -tailscale-users or -insecure-no-auth")
}

func nlaAuthenticator() rdp.Authenticator { return nil }

func runSubcommand(args []string) bool { return false }
