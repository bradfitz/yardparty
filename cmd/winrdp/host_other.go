//go:build !windows && !linux && !(darwin && cgo)

package main

import (
	"errors"

	"github.com/tailscale/winrdp/rdp"
)

func newPlatformDesktop() (rdp.Desktop, error) {
	return nil, errors.New("screen capture is only supported on Windows; use --synth")
}

func authenticate(ci *rdp.ConnInfo) error {
	return errors.New("authentication is only supported on Windows; use --insecure-no-auth")
}

func nlaAuthenticator() rdp.Authenticator { return nil }

func runSubcommand(args []string) bool { return false }
