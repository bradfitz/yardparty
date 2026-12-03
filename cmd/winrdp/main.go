// The winrdp command is an RDP server that shares the current desktop.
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
	"log"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/tailscale/winrdp/rdp"
	"github.com/tailscale/winrdp/synth"
)

var (
	listen   = flag.String("listen", ":3390", "address to listen on")
	useSynth = flag.Bool("synth", false, "serve a synthetic test desktop instead of the real screen")
	verbose  = flag.Bool("v", false, "verbose protocol logging")
	noAuth   = flag.Bool("insecure-no-auth", false, "accept any credentials (testing only)")
)

func main() {
	flag.Parse()
	cert, err := loadOrCreateCert()
	if err != nil {
		log.Fatal(err)
	}
	srv := &rdp.Server{
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}},
		Verbose:   *verbose,
		NewSession: func(ci *rdp.ConnInfo) (rdp.Desktop, error) {
			if !*noAuth {
				if err := authenticate(ci); err != nil {
					return nil, err
				}
			}
			if *useSynth {
				return synth.New(1280, 800), nil
			}
			return newPlatformDesktop()
		},
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("winrdp listening on %v", ln.Addr())
	log.Fatal(srv.Serve(ln))
}

// loadOrCreateCert returns the server's TLS certificate, creating and
// saving a self-signed one on first use so that clients can remember it.
func loadOrCreateCert() (tls.Certificate, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return tls.Certificate{}, err
	}
	dir = filepath.Join(dir, "winrdp")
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
