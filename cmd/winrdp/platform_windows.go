package main

import (
	"github.com/tailscale/winrdp/rdp"
	"github.com/tailscale/winrdp/windesk"
)

func newPlatformDesktop() (rdp.Desktop, error) {
	return windesk.New()
}

func authenticate(ci *rdp.ConnInfo) error {
	if ci.NLA != nil {
		return windesk.AuthorizeNLA(ci.NLA, allowedUsers())
	}
	return windesk.Authenticate(ci.Domain, ci.User, ci.Password, allowedUsers())
}

func nlaAuthenticator() rdp.Authenticator { return windesk.SSPI{} }
