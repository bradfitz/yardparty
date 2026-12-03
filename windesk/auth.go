//go:build windows

package windesk

import (
	"errors"
	"fmt"
	"strings"
	"unsafe"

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
// the account is the same user that owns the current process (and
// therefore the desktop being shared).
func Authenticate(domain, user, password string) error {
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

	tu, err := tok.GetTokenUser()
	if err != nil {
		return err
	}
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	if !windows.EqualSid(tu.User.Sid, me.User.Sid) {
		return ErrNotAuthorized
	}
	return nil
}
