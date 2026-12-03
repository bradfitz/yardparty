// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/bradfitz/yardparty/kdetrust"
	"github.com/godbus/dbus/v5"
)

// kdeSetup implements the "kde-setup" subcommand, which opts this
// program into KDE Plasma remote desktop access without consent
// dialogs; see package kdetrust.
func kdeSetup(args []string) {
	fs := flag.NewFlagSet("kde-setup", flag.ExitOnError)
	appID := fs.String("app-id", kdetrust.DefaultAppID, "app ID (reverse-DNS) for the .desktop file and the portal permission")
	system := fs.Bool("system", false, "install the .desktop file for all users (in /usr/local/share/applications; needs root)")
	userName := fs.String("user", "", "when run as root, the user to set up (default: the current user)")
	preauth := fs.Bool("preauthorize", false, "also pre-authorize the app ID for the portal's remote desktop access (Plasma 6.3+), so no consent dialog appears; needs the user's desktop session to be running")
	uninstall := fs.Bool("uninstall", false, "remove the .desktop file and the pre-authorization instead")
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: yardparty kde-setup [flags]\n\n"+
			"Lets yardparty use KWin's screencast and fake input protocols (Plasma\n"+
			"5.27 to 6.7 require a .desktop file listing them) and, with\n"+
			"-preauthorize, the xdg-desktop-portal without a consent dialog.\n\n")
		fs.PrintDefaults()
	}
	fs.Parse(args)

	exe, err := os.Executable()
	if err != nil {
		log.Fatal(err)
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}

	u, err := user.Current()
	if err != nil {
		log.Fatal(err)
	}
	if *userName != "" {
		if u, err = user.Lookup(*userName); err != nil {
			log.Fatal(err)
		}
	}
	dir := filepath.Join(u.HomeDir, ".local", "share", "applications")
	if *system {
		dir = "/usr/local/share/applications"
	}
	path := kdetrust.DesktopFilePath(dir, *appID)
	if *uninstall {
		if err := os.Remove(path); err == nil {
			fmt.Println("removed", path)
		} else if !os.IsNotExist(err) {
			log.Fatal(err)
		}
	} else {
		if path, err = kdetrust.InstallDesktopFile(dir, *appID, exe); err != nil {
			log.Fatal(err)
		}
		if !*system {
			chownToUser(path, u)
		}
		fmt.Println("wrote", path)
	}

	if *preauth || *uninstall {
		if err := asUser(u, func(conn *dbus.Conn) error {
			if *uninstall {
				return kdetrust.Revoke(conn, *appID)
			}
			return kdetrust.Preauthorize(conn, *appID)
		}); err != nil {
			if *uninstall {
				log.Printf("revoking pre-authorization: %v", err)
			} else {
				log.Fatalf("pre-authorizing: %v", err)
			}
		} else if *uninstall {
			fmt.Println("revoked portal pre-authorization for", *appID)
		} else {
			fmt.Println("pre-authorized", *appID, "for remote desktop access")
		}
	}
	if !*uninstall {
		fmt.Printf("\nStart yardparty from %s; KWin matches that path.\n", exe)
		fmt.Printf("For the portal to know the app ID on xdg-desktop-portal before 1.20,\n"+
			"run it as a systemd user unit named app-%s.service.\n", *appID)
	}
}

func chownToUser(path string, u *user.User) {
	if os.Getuid() != 0 {
		return
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	os.Chown(path, uid, gid)
	os.Chown(filepath.Dir(path), uid, gid)
}

// asUser runs f with a connection to u's session bus. D-Bus only lets a
// user connect to their own session bus, so when running as root for
// another user it re-runs this program as that user.
func asUser(u *user.User, f func(*dbus.Conn) error) error {
	if os.Getenv("YARDPARTY_KDE_SETUP_CHILD") == "" && os.Getuid() == 0 && u.Uid != "0" {
		uid, _ := strconv.Atoi(u.Uid)
		gid, _ := strconv.Atoi(u.Gid)
		exe, _ := os.Executable()
		cmd := exec.Command(exe, append([]string{"kde-setup"}, os.Args[2:]...)...)
		cmd.Env = append(os.Environ(),
			"YARDPARTY_KDE_SETUP_CHILD=1",
			"HOME="+u.HomeDir,
			fmt.Sprintf("DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/%d/bus", uid),
			fmt.Sprintf("XDG_RUNTIME_DIR=/run/user/%d", uid))
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}}
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("as user %s: %w", u.Username, err)
		}
		os.Exit(0) // the child did the rest
	}
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return fmt.Errorf("connecting to the session bus (is the user's desktop session running?): %w", err)
	}
	defer conn.Close()
	return f(conn)
}
