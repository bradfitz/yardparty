//go:build windows

package windesk

import (
	"errors"
	"fmt"
	"strings"
	"unsafe"

	"github.com/tailscale/winrdp/rdp"
	"golang.org/x/sys/windows"
)

var procLogonUserW = windows.NewLazySystemDLL("advapi32.dll").NewProc("LogonUserW")

const (
	logon32LogonNetwork    = 3
	logon32ProviderDefault = 0
)

// ErrNotAuthorized is returned by Authenticate when the credentials are
// valid but belong to a user who may not control this desktop.
var ErrNotAuthorized = errors.New("user is not authorized to control this desktop")

// Authenticate verifies a Windows username and password and checks that
// the account may control this desktop (see authorizeToken).
func Authenticate(domain, user, password string, allowed []string) error {
	if d, u, ok := strings.Cut(user, `\`); ok && domain == "" {
		domain, user = d, u
	}
	if domain == "" && !strings.Contains(user, "@") {
		domain = "."
	}
	up, err := windows.UTF16PtrFromString(user)
	if err != nil {
		return err
	}
	pp, err := windows.UTF16PtrFromString(password)
	if err != nil {
		return err
	}
	var dp *uint16
	if domain != "" {
		if dp, err = windows.UTF16PtrFromString(domain); err != nil {
			return err
		}
	}
	var tok windows.Token
	r, _, e := procLogonUserW.Call(
		uintptr(unsafe.Pointer(up)), uintptr(unsafe.Pointer(dp)), uintptr(unsafe.Pointer(pp)),
		logon32LogonNetwork, logon32ProviderDefault, uintptr(unsafe.Pointer(&tok)))
	if r == 0 {
		return fmt.Errorf("logon failed: %w", e)
	}
	defer tok.Close()

	return authorizeToken(tok, allowed)
}

// AuthorizeNLA checks that the user who authenticated with NLA (via the
// SSPI Authenticator) may control this desktop.
func AuthorizeNLA(sc rdp.SecurityContext, allowed []string) error {
	c, ok := sc.(*sspiContext)
	if !ok {
		return fmt.Errorf("unexpected security context type %T", sc)
	}
	tok, err := c.token()
	if err != nil {
		return err
	}
	defer tok.Close()
	return authorizeToken(tok, allowed)
}

// authorizeToken reports whether the user of tok is the user that owns
// this process (and therefore the shared desktop) or is named in allowed
// (as "user" or "DOMAIN\user", case-insensitively).
func authorizeToken(tok windows.Token, allowed []string) error {
	tu, err := tok.GetTokenUser()
	if err != nil {
		return err
	}
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	if windows.EqualSid(tu.User.Sid, me.User.Sid) {
		return nil
	}
	if len(allowed) > 0 {
		if account, domain, _, err := tu.User.Sid.LookupAccount(""); err == nil {
			for _, a := range allowed {
				if strings.EqualFold(a, account) || strings.EqualFold(a, domain+`\`+account) {
					return nil
				}
			}
		}
	}
	return ErrNotAuthorized
}
