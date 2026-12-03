// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

// Package kdetrust sets up KDE Plasma to let a remote desktop program
// capture the screen and inject input without asking the user each
// time. Everything here is opt-in, meant for an installer:
//
//   - A .desktop file whose X-KDE-Wayland-Interfaces key lists KWin's
//     restricted screencast and fake input protocols. KWin from Plasma
//     5.27 through 6.7 offers those protocols only to programs whose
//     executable matches such a file's Exec line (Plasma 6.8 offers them
//     to any unsandboxed program). The same file names the program's app
//     ID for the xdg-desktop-portal.
//   - Pre-authorization of that app ID for the portal's remote desktop
//     access (Plasma 6.3 and later), through the permission store, as
//     KDE's own krdp settings do, so the portal shows no consent dialog.
package kdetrust

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/godbus/dbus/v5"
)

// DefaultAppID is the app ID used by default. App IDs are reverse-DNS
// names; the portal's systemd unit parsing treats dashes as separators,
// so they must not contain any.
const DefaultAppID = "io.github.bradfitz.yardparty"

var validAppID = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)+$`)

// Interfaces are KWin's restricted Wayland interfaces the program needs.
var Interfaces = []string{"zkde_screencast_unstable_v1", "org_kde_kwin_fake_input"}

// DesktopFile returns the contents of the .desktop file for appID,
// whose executable is exe (an absolute path).
func DesktopFile(appID, exe string) []byte {
	var b bytes.Buffer
	b.WriteString("[Desktop Entry]\n")
	b.WriteString("Type=Application\n")
	b.WriteString("Name=yardparty\n")
	b.WriteString("Comment=Remote desktop server (RDP)\n")
	fmt.Fprintf(&b, "Exec=%s\n", exe)
	b.WriteString("NoDisplay=true\n")
	b.WriteString("Terminal=false\n")
	b.WriteString("Categories=Network;RemoteAccess;\n")
	b.WriteString("X-KDE-Wayland-Interfaces=")
	for i, s := range Interfaces {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(s)
	}
	b.WriteString("\n")
	return b.Bytes()
}

// DesktopFilePath returns where the .desktop file for appID goes in the
// applications directory dir (such as /usr/share/applications or
// ~/.local/share/applications).
func DesktopFilePath(dir, appID string) string {
	return filepath.Join(dir, appID+".desktop")
}

// InstallDesktopFile writes the .desktop file for appID into dir. exe
// must be the absolute path of the real executable (KWin compares it
// with /proc/PID/exe after resolving symlinks).
func InstallDesktopFile(dir, appID, exe string) (string, error) {
	if !validAppID.MatchString(appID) {
		return "", fmt.Errorf("kdetrust: invalid app ID %q (want reverse-DNS, no dashes)", appID)
	}
	if !filepath.IsAbs(exe) {
		return "", fmt.Errorf("kdetrust: executable path %q is not absolute", exe)
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := DesktopFilePath(dir, appID)
	if err := os.WriteFile(path, DesktopFile(appID, exe), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// Permission store coordinates of KDE's remote desktop pre-authorization
// (xdg-desktop-portal-kde 6.3+).
const (
	permBus   = "org.freedesktop.impl.portal.PermissionStore"
	permPath  = "/org/freedesktop/impl/portal/PermissionStore"
	permIface = "org.freedesktop.impl.portal.PermissionStore"
	permTable = "kde-authorized"
	permID    = "remote-desktop"
)

// Preauthorize records in the permission store, over conn (the target
// user's session bus), that appID may use remote desktop without a
// consent dialog. It has an effect on Plasma 6.3 and later.
func Preauthorize(conn *dbus.Conn, appID string) error {
	if !validAppID.MatchString(appID) {
		return fmt.Errorf("kdetrust: invalid app ID %q", appID)
	}
	return conn.Object(permBus, permPath).Call(permIface+".SetPermission", 0,
		permTable, true, permID, appID, []string{"yes"}).Err
}

// Revoke removes appID's pre-authorization.
func Revoke(conn *dbus.Conn, appID string) error {
	return conn.Object(permBus, permPath).Call(permIface+".DeletePermission", 0,
		permTable, permID, appID).Err
}

// IsPreauthorized reports whether appID is pre-authorized.
func IsPreauthorized(conn *dbus.Conn, appID string) (bool, error) {
	var perms map[string][]string
	var data dbus.Variant
	if err := conn.Object(permBus, permPath).Call(permIface+".Lookup", 0, permTable, permID).Store(&perms, &data); err != nil {
		return false, err
	}
	for _, p := range perms[appID] {
		if p == "yes" {
			return true, nil
		}
	}
	return false, nil
}
