// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"strings"

	"github.com/bradfitz/yardparty/deskipc"
	"github.com/bradfitz/yardparty/rdp"
	"github.com/bradfitz/yardparty/windesk"
	"github.com/bradfitz/yardparty/winsvc"
)

// runSubcommand handles the service-related subcommands. It reports
// whether args named one.
//
//	yardparty install [-grant-control=USER] [server flags...]
//	yardparty uninstall
//	yardparty service [server flags...]   (run by the service manager)
//	yardparty helper -ipc R,W -logfile F  (run by the service)
func runSubcommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "install":
		rest := args[1:]
		var controlUser string
		if len(rest) > 0 && strings.HasPrefix(rest[0], "-grant-control=") {
			controlUser = strings.TrimPrefix(rest[0], "-grant-control=")
			rest = rest[1:]
		}
		if err := winsvc.Install(rest, controlUser); err != nil {
			log.Fatalf("install: %v", err)
		}
		fmt.Printf("installed and started service %q; logs in %s\n", winsvc.Name, winsvc.StateDir())
	case "uninstall":
		if err := winsvc.Uninstall(); err != nil {
			log.Fatalf("uninstall: %v", err)
		}
		fmt.Printf("uninstalled service %q\n", winsvc.Name)
	case "service":
		if !winsvc.IsService() {
			log.Fatal("the service subcommand is run by the Windows service manager; use install")
		}
		flag.CommandLine.Parse(args[1:])
		err := winsvc.Run(func(hub *deskipc.Hub) error {
			return serve(hub.NewDesktop)
		})
		if err != nil {
			log.Fatal(err)
		}
	case "helper":
		runHelper(args[1:])
	default:
		return false
	}
	os.Exit(0)
	return true
}

func newPlatformDesktop() (rdp.Desktop, error) {
	windesk.UseGDI = *captureMode == "gdi"
	windesk.Verbose = *verbose
	return windesk.New()
}

func authenticate(ci *rdp.ConnInfo) error {
	if ci.NLA != nil {
		return windesk.AuthorizeNLA(ci.NLA, allowedUsers())
	}
	return windesk.Authenticate(ci.Domain, ci.User, ci.Password, allowedUsers())
}

func nlaAuthenticator() rdp.Authenticator { return windesk.SSPI{} }

// runHelper runs the service's helper: it serves the console session's
// desktop to the service over the inherited pipe handles named by -ipc,
// and exits when the service closes the pipe.
func runHelper(args []string) {
	fs := flag.NewFlagSet("helper", flag.ExitOnError)
	ipc := fs.String("ipc", "", "read,write pipe handles inherited from the service")
	logFile := fs.String("logfile", "", "log file")
	fs.Parse(args)
	if *logFile != "" {
		if f, err := os.OpenFile(*logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			log.SetOutput(f)
			os.Stderr = f
		}
	}
	var rh, wh uintptr
	if _, err := fmt.Sscanf(*ipc, "%d,%d", &rh, &wh); err != nil {
		log.Fatalf("helper: bad -ipc %q", *ipc)
	}
	r := os.NewFile(rh, "ipc-in")
	w := os.NewFile(wh, "ipc-out")
	desk, err := windesk.New()
	if err != nil {
		log.Fatalf("helper: %v", err)
	}
	log.Printf("helper %d serving desktop", os.Getpid())
	err = deskipc.Serve(struct {
		io.Reader
		io.Writer
	}{r, w}, desk)
	log.Printf("helper %d exiting: %v", os.Getpid(), err)
	desk.Close()
	os.Exit(0)
}
