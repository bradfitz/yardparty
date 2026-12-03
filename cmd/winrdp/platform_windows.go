package main

import (
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/tailscale/winrdp/rdp"
	"github.com/tailscale/winrdp/windesk"
	"github.com/tailscale/winrdp/winsvc"
)

// runSubcommand handles the service-related subcommands. It reports
// whether args named one.
//
//	winrdp install [-grant-control=USER] [server flags...]
//	winrdp uninstall
//	winrdp service [server flags...]   (run by the service manager)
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
		if err := winsvc.Run(args[1:]); err != nil {
			log.Fatal(err)
		}
	default:
		return false
	}
	os.Exit(0)
	return true
}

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
