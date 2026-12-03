package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"tailscale.com/client/local"
)

// tsCerts picks the TLS certificate for each connection: a real
// Tailscale (Let's Encrypt) certificate for this node when the client is
// a Tailscale peer and the tailnet has HTTPS enabled, otherwise the
// self-signed fallback.
type tsCerts struct {
	lc       local.Client
	fallback *tls.Certificate

	mu      sync.Mutex
	cache   map[string]*tls.Certificate // by domain
	lastErr string                      // last logged error, to avoid log spam
}

var (
	tailscaleV4 = netip.MustParsePrefix("100.64.0.0/10")
	tailscaleV6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

func isTailscaleIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return tailscaleV4.Contains(ip) || tailscaleV6.Contains(ip)
}

// GetCertificate implements tls.Config.GetCertificate.
func (t *tsCerts) GetCertificate(hi *tls.ClientHelloInfo) (*tls.Certificate, error) {
	ap, err := netip.ParseAddrPort(hi.Conn.RemoteAddr().String())
	if err != nil || !isTailscaleIP(ap.Addr()) {
		return t.fallback, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	who, err := t.lc.WhoIs(ctx, ap.String())
	if err != nil || who.Node == nil {
		t.logErr(fmt.Sprintf("tailscale: WhoIs(%v): %v; using self-signed certificate", ap, err))
		return t.fallback, nil
	}
	cert, err := t.nodeCert(ctx, hi.ServerName)
	if err != nil {
		t.logErr(fmt.Sprintf("tailscale: no certificate for peer %v (%s): %v; using self-signed certificate", ap, who.Node.Name, err))
		return t.fallback, nil
	}
	user := "?"
	if who.UserProfile != nil {
		user = who.UserProfile.LoginName
	}
	log.Printf("tailscale: presenting %s certificate to peer %s (%v, user %s)",
		cert.Leaf.Subject.CommonName, strings.TrimSuffix(who.Node.Name, "."), ap, user)
	return cert, nil
}

func (t *tsCerts) logErr(msg string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if msg != t.lastErr {
		t.lastErr = msg
		log.Print(msg)
	}
}

// nodeCert returns this node's certificate, for serverName if the client
// sent it via SNI and it's one of the node's cert domains.
func (t *tsCerts) nodeCert(ctx context.Context, serverName string) (*tls.Certificate, error) {
	st, err := t.lc.StatusWithoutPeers(ctx)
	if err != nil {
		return nil, err
	}
	if len(st.CertDomains) == 0 {
		return nil, errors.New("HTTPS certificates are not enabled for this tailnet")
	}
	domain := st.CertDomains[0]
	if serverName != "" && slices.Contains(st.CertDomains, serverName) {
		domain = serverName
	}

	t.mu.Lock()
	cert := t.cache[domain]
	t.mu.Unlock()
	// Refresh well before expiry; tailscaled renews certificates about a
	// month ahead.
	if cert != nil && time.Until(cert.Leaf.NotAfter) > 14*24*time.Hour {
		return cert, nil
	}

	certPEM, keyPEM, err := t.lc.CertPair(ctx, domain)
	if err != nil {
		return nil, fmt.Errorf("fetching certificate for %s: %w", domain, err)
	}
	c, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, err
	}
	if c.Leaf == nil {
		if c.Leaf, err = x509.ParseCertificate(c.Certificate[0]); err != nil {
			return nil, err
		}
	}
	t.mu.Lock()
	if t.cache == nil {
		t.cache = make(map[string]*tls.Certificate)
	}
	t.cache[domain] = &c
	t.mu.Unlock()
	return &c, nil
}
