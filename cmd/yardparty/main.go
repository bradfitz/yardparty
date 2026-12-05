// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

// The yardparty command is an RDP server that shares the current desktop.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"flag"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	_ "net/http/pprof"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bradfitz/yardparty/rdp"
	"github.com/bradfitz/yardparty/spicedesk"
	"github.com/bradfitz/yardparty/synth"
	"tailscale.com/client/local"
)

var (
	listen      = flag.String("listen", ":3390", "address to listen on")
	useSynth    = flag.Bool("synth", false, "serve a synthetic test desktop instead of the real screen")
	verbose     = flag.Bool("v", false, "verbose protocol logging")
	noAuth      = flag.Bool("insecure-no-auth", false, "accept any credentials (testing only)")
	devListen   = flag.String("dev-listen", "", "if non-empty, a loopback address on which to also serve without authentication (testing only)")
	logFile     = flag.String("logfile", "", "if non-empty, append logs to this file")
	allowUsers  = flag.String("allow-users", "", "comma-separated Windows accounts (user or DOMAIN\\user), besides the desktop's owner, that may connect")
	noNLA       = flag.Bool("no-nla", false, "disable Network Level Authentication (CredSSP)")
	tsCert      = flag.Bool("tailscale-cert", true, "present this node's Tailscale HTTPS certificate to Tailscale peers, when available")
	synthResize = flag.Duration("synth-resize-every", 0, "with --synth, toggle the desktop size at this interval (testing)")
	captureMode = flag.String("capture", "auto", "screen capture method on Windows: auto (Desktop Duplication, falling back to GDI) or gdi")
	debugListen = flag.String("debug-listen", "", "if non-empty, a loopback address to serve Go pprof debug handlers on")
	synthSize   = flag.String("synth-size", "1280x800", "with --synth, the desktop size")
	tsUsers     = flag.String("tailscale-users", "", "comma-separated Tailscale login names allowed to connect from Tailscale peers without other credentials")
	expFlag     = flag.String("exp", "", "comma-separated debugging experiments")
	spiceAddr   = flag.String("spice", "", "if non-empty, serve the display of the SPICE server at this host:port (such as a QEMU VM's console) instead of this machine's screen; a SPICE password, if needed, comes from $YARDPARTY_SPICE_PASSWORD")
)

func main() {
	if runSubcommand(os.Args[1:]) {
		return
	}
	flag.Parse()
	if *logFile != "" {
		f, err := os.OpenFile(*logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			log.Fatal(err)
		}
		log.SetOutput(f)
		os.Stderr = f // so panics land in the log too
	}
	if *dumpCursor != "" {
		d, err := newPlatformDesktop()
		if err != nil {
			log.Fatal(err)
		}
		ps, ok := d.(rdp.PointerSource)
		if !ok {
			log.Fatal("desktop has no cursor")
		}
		st, err := ps.Pointer()
		if err != nil {
			log.Fatal(err)
		}
		if st.Shape == nil {
			log.Fatalf("no cursor shape (visible=%v)", st.Visible)
		}
		log.Printf("cursor %dx%d hot=%d,%d mono=%v noalpha=%v at %d,%d", st.Shape.Width, st.Shape.Height, st.Shape.HotX, st.Shape.HotY, st.Shape.BGRA == nil, st.Shape.NoAlpha, st.X, st.Y)
		if err := writeCursorPNG(st.Shape, *dumpCursor); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *debugListen != "" {
		go func() {
			ln, err := net.Listen("tcp", *debugListen)
			if err == nil && !ln.Addr().(*net.TCPAddr).IP.IsLoopback() {
				log.Fatalf("--debug-listen address %v is not loopback", ln.Addr())
			}
			if err != nil {
				log.Fatal(err)
			}
			log.Fatal(http.Serve(ln, nil))
		}()
	}
	newDesktop := newPlatformDesktop
	if *useSynth {
		newDesktop = newSynthDesktop
	}
	if *spiceAddr != "" {
		newDesktop = func() (rdp.Desktop, error) {
			return spicedesk.New(spicedesk.Options{Addr: *spiceAddr, Password: os.Getenv("YARDPARTY_SPICE_PASSWORD")})
		}
	}
	log.Fatal(serve(newDesktop))
}

// defaultExp is a comma-separated list of debugging experiments baked
// in at build time (go build -ldflags "-X main.defaultExp=..."), for
// testing the service without reinstalling it with new flags.
var defaultExp string

func newSynthDesktop() (rdp.Desktop, error) {
	w, h := 1280, 800
	fmt.Sscanf(*synthSize, "%dx%d", &w, &h)
	d := synth.New(w, h)
	if *synthResize > 0 {
		go func() {
			for range time.Tick(*synthResize) {
				d.ToggleSize()
			}
		}()
	}
	return d, nil
}

// serve runs the RDP server(s) configured by flags, getting a desktop
// for each authorized connection from newDesktop. It returns only on
// error.
func serve(newDesktop func() (rdp.Desktop, error)) error {
	cert, err := loadOrCreateCert()
	if err != nil {
		return err
	}
	tlsConfig := &tls.Config{Certificates: []tls.Certificate{cert}}
	if *tsCert {
		tc := &tsCerts{fallback: &cert}
		go tc.prefetch()
		tlsConfig = &tls.Config{GetCertificate: tc.GetCertificate}
	}
	newServer := func(requireAuth bool) *rdp.Server {
		var nla rdp.Authenticator
		if requireAuth && !*noNLA {
			nla = nlaAuthenticator()
		}
		return &rdp.Server{
			NLA:        nla,
			TLSConfig:  tlsConfig,
			Verbose:    *verbose,
			Experiment: *expFlag + "," + defaultExp,
			NewSession: func(ci *rdp.ConnInfo) (rdp.Desktop, error) {
				if requireAuth {
					if err := authorize(ci); err != nil {
						return nil, err
					}
				}
				return newDesktop()
			},
		}
	}
	errc := make(chan error, 2)
	if *devListen != "" {
		ln, err := net.Listen("tcp", *devListen)
		if err != nil {
			return err
		}
		if ap, ok := ln.Addr().(*net.TCPAddr); !ok || !ap.IP.IsLoopback() {
			return fmt.Errorf("--dev-listen address %v is not loopback", ln.Addr())
		}
		log.Printf("yardparty serving WITHOUT AUTH on %v", ln.Addr())
		go func() { errc <- newServer(false).Serve(ln) }()
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	log.Printf("yardparty listening on %v", ln.Addr())
	go func() { errc <- newServer(!*noAuth).Serve(ln) }()
	return <-errc
}

var tsLocal local.Client

// authorize decides whether a connection may control the desktop: a
// Tailscale peer whose login is in -tailscale-users is allowed
// regardless of its RDP credentials; otherwise the platform checks
// them.
func authorize(ci *rdp.ConnInfo) error {
	if *tsUsers != "" {
		user, err := tailscaleUser(&tsLocal, ci.RemoteAddr.String())
		if err == nil {
			for _, u := range strings.Split(*tsUsers, ",") {
				if u = strings.TrimSpace(u); u != "" && strings.EqualFold(u, user) {
					log.Printf("authorized %v as Tailscale user %s", ci.RemoteAddr, user)
					return nil
				}
			}
			log.Printf("Tailscale user %s (%v) is not in -tailscale-users", user, ci.RemoteAddr)
		}
	}
	return authenticate(ci)
}

func allowedUsers() []string {
	var out []string
	for _, u := range strings.Split(*allowUsers, ",") {
		if u = strings.TrimSpace(u); u != "" {
			out = append(out, u)
		}
	}
	return out
}

// loadOrCreateCert returns the server's TLS certificate, creating and
// saving a self-signed one on first use so that clients can remember it.
func loadOrCreateCert() (tls.Certificate, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return tls.Certificate{}, err
	}
	dir = filepath.Join(dir, "yardparty")
	certFile := filepath.Join(dir, "cert.pem")
	keyFile := filepath.Join(dir, "key.pem")
	if c, err := tls.LoadX509KeyPair(certFile, keyFile); err == nil {
		return c, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	host, _ := os.Hostname()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	kb, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return tls.Certificate{}, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb})
	if err := os.MkdirAll(dir, 0o700); err == nil {
		os.WriteFile(certFile, certPEM, 0o644)
		os.WriteFile(keyFile, keyPEM, 0o600)
	}
	return tls.X509KeyPair(certPEM, keyPEM)
}
