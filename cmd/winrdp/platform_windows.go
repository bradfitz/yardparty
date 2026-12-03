package main

import (
	"github.com/tailscale/winrdp/rdp"
	"github.com/tailscale/winrdp/windesk"
)

func newPlatformDesktop() (rdp.Desktop, error) {
	return windesk.New()
}

func authenticate(ci *rdp.ConnInfo) error {
	return windesk.Authenticate(ci.Domain, ci.User, ci.Password)
}
