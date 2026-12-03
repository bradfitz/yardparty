// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package main

// Each supported OS provides, in host_$GOOS.go:
//
//	// newPlatformDesktop returns the desktop to share.
//	func newPlatformDesktop() (rdp.Desktop, error)
//
//	// authenticate checks the credentials of a connection that NLA
//	// didn't already verify (or the NLA identity) and decides whether
//	// it may control the desktop.
//	func authenticate(ci *rdp.ConnInfo) error
//
//	// nlaAuthenticator returns the NLA (CredSSP) security package, or
//	// nil if the platform has none.
//	func nlaAuthenticator() rdp.Authenticator
//
//	// runSubcommand handles OS-specific subcommands (such as service
//	// management), reporting whether args named one.
//	func runSubcommand(args []string) bool
//
// The protocol itself (package rdp) and everything it needs is
// portable Go.
