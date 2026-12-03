// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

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

	mu       sync.Mutex
	cache    map[string]*tls.Certificate // by domain
	fetching map[string]chan struct{}    // in-progress fetches, by domain
	fetchErr map[string]error            // result of the last fetch, by domain
	lastErr  string                      // last logged error, to avoid log spam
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
	// Don't hold up the handshake for long: if the certificate isn't
	// ready within a few seconds, use the fallback this time.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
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
// sent it via SNI and it's one of the node's cert domains. Fetching may
// take a long time when tailscaled has to obtain a new certificate (an
// ACME exchange with Let's Encrypt), so the fetch runs in the background
// and nodeCert only waits for it until ctx is done.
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
	// Refresh well before expiry; tailscaled renews certificates about a
	// month ahead.
	if cert != nil && time.Until(cert.Leaf.NotAfter) > 14*24*time.Hour {
		t.mu.Unlock()
		return cert, nil
	}
	if t.fetching == nil {
		t.fetching = make(map[string]chan struct{})
	}
	done, ok := t.fetching[domain]
	if !ok {
		done = make(chan struct{})
		t.fetching[domain] = done
		go t.fetch(domain, done)
	}
	t.mu.Unlock()

	select {
	case <-done:
	case <-ctx.Done():
		if cert != nil {
			return cert, nil // still valid, just due for a refresh
		}
		return nil, fmt.Errorf("certificate for %s not ready yet (fetching in background)", domain)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if c := t.cache[domain]; c != nil {
		return c, nil
	}
	return nil, fmt.Errorf("fetching certificate for %s: %v", domain, t.fetchErr[domain])
}

// fetch obtains domain's certificate from tailscaled and caches it,
// closing done when finished.
func (t *tsCerts) fetch(domain string, done chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	start := time.Now()
	c, err := t.fetchPair(ctx, domain)
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.fetching, domain)
	if t.fetchErr == nil {
		t.fetchErr = make(map[string]error)
	}
	t.fetchErr[domain] = err
	if err == nil {
		if t.cache == nil {
			t.cache = make(map[string]*tls.Certificate)
		}
		t.cache[domain] = c
		log.Printf("tailscale: got certificate for %s in %v (expires %v)", domain, time.Since(start).Round(time.Millisecond), c.Leaf.NotAfter.Format(time.DateOnly))
	} else {
		log.Printf("tailscale: fetching certificate for %s: %v", domain, err)
	}
	close(done)
}

func (t *tsCerts) fetchPair(ctx context.Context, domain string) (*tls.Certificate, error) {
	certPEM, keyPEM, err := t.lc.CertPair(ctx, domain)
	if err != nil {
		return nil, err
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
	return &c, nil
}

// prefetch starts fetching this node's certificate at startup so that it
// is usually ready by the time the first Tailscale peer connects.
func (t *tsCerts) prefetch() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := t.nodeCert(ctx, ""); err != nil {
		log.Printf("tailscale: prefetching certificate: %v", err)
	}
}

// tailscaleUser returns the Tailscale login name of the peer at addr,
// or an error if addr isn't a known Tailscale peer.
func tailscaleUser(lc *local.Client, addr string) (string, error) {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil || !isTailscaleIP(ap.Addr()) {
		return "", fmt.Errorf("%v is not a Tailscale address", addr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	who, err := lc.WhoIs(ctx, ap.String())
	if err != nil {
		return "", err
	}
	if who.UserProfile == nil {
		return "", errors.New("peer has no user (tagged node?)")
	}
	return who.UserProfile.LoginName, nil
}
