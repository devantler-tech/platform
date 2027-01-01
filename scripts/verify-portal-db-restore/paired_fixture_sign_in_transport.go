package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
)

const restoredSignInMount = "/run/fixture-sign-in"

func runRestoredSignInProbe(ctx context.Context, run string, inputs *os.Root) error {
	flow, err := restoredSignInOrigins(run)
	if err != nil {
		return err
	}
	mountedRun, runErr := pairedFixtureSeedFile(inputs, "run-id")
	password, passwordErr := pairedFixtureSeedFile(inputs, "customer-password")
	if runErr != nil || passwordErr != nil || mountedRun != run {
		return refusal{"fixture-sign-in-material"}
	}
	origins := [...]string{flow.portal, flow.broker, flow.provider}
	routes := make(restoredSignInRoutes, len(origins))
	for index, origin := range origins {
		phase := pairedEntryListeners[index].workload.phase
		address, addrErr := pairedFixtureSeedFile(inputs, phase+".address")
		ca, caErr := pairedFixtureSeedBytes(inputs, phase+"-ca.crt")
		ip, parseErr := netip.ParseAddr(address)
		if addrErr != nil || caErr != nil || parseErr != nil || ip.Zone() != "" || !ip.IsPrivate() {
			return refusal{"fixture-sign-in-route"}
		}
		host := strings.TrimPrefix(origin, "https://")
		target := net.JoinHostPort(ip.String(), strconv.Itoa(int(pairedEntryListeners[index].port)))
		transport, err := restoredSignInTLSTransport(host, target, ca)
		if err != nil {
			return refusal{"fixture-sign-in-trust"}
		}
		routes[host] = transport
		defer transport.CloseIdleConnections()
	}
	probeContext, stop := context.WithTimeout(ctx, 3*time.Minute)
	defer stop()
	if err := waitForRestoredSignInListeners(probeContext, routes, origins[:]); err != nil {
		return err
	}
	return flow.verify(probeContext, routes, password)
}

func waitForRestoredSignInListeners(ctx context.Context, routes http.RoundTripper, origins []string) error {
	ready, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	session := &http.Client{Transport: routes, Timeout: 3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()
	for _, origin := range origins {
		for {
			request, err := http.NewRequestWithContext(ready, http.MethodGet, origin+"/", nil)
			if err != nil {
				return refusal{"fixture-sign-in-listener"}
			}
			response, err := session.Do(request)
			if err == nil {
				_ = response.Body.Close()
				if response.StatusCode < http.StatusInternalServerError {
					break
				}
			}
			select {
			case <-ready.Done():
				return refusal{"fixture-sign-in-listener"}
			case <-ticker.C:
			}
		}
	}
	return nil
}

type restoredSignInRoutes map[string]*http.Transport

func (routes restoredSignInRoutes) RoundTrip(req *http.Request) (*http.Response, error) {
	transport := routes[req.URL.Host]
	if transport == nil || !restoredSignInOrigin(req.URL, "https://"+req.URL.Host) ||
		req.Host != "" && req.Host != req.URL.Host {
		return nil, errRefused
	}
	return transport.RoundTrip(req)
}

// Use only the admitted listener address and its own public CA. The original
// service name remains the TLS identity and HTTP authority.
func restoredSignInTLSTransport(host, target string, certificatePEM []byte) (*http.Transport, error) {
	block, remaining := pem.Decode(certificatePEM)
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(remaining)) != 0 {
		return nil, errRefused
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil || !certificate.IsCA {
		return nil, errRefused
	}
	roots := x509.NewCertPool()
	roots.AddCert(certificate)
	dialer := net.Dialer{Timeout: 4 * time.Second}
	return &http.Transport{
		DialContext: func(ctx context.Context, network, requested string) (net.Conn, error) {
			if network != "tcp" || requested != net.JoinHostPort(host, "443") {
				return nil, errRefused
			}
			return dialer.DialContext(ctx, network, target)
		},
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: host},
		TLSHandshakeTimeout: 4 * time.Second,
		// Checking a password takes about a second of processor time, and the
		// provider reserves only a tenth of a processor.
		ResponseHeaderTimeout:  30 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
	}, nil
}
