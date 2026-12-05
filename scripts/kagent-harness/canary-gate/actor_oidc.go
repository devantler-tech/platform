package main

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

const substrateActorIssuer = "https://idp.ate-system.svc"

type actorTokenVerifier func(context.Context, string) bool

func newActorTokenVerifier(ctx context.Context, issuer string, client *http.Client) (actorTokenVerifier, error) {
	origin, err := url.Parse(issuer)
	if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil ||
		origin.Path != "" || origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" || client == nil {
		return nil, errors.New("expected the private HTTPS Actor issuer")
	}
	discovery, cancel := context.WithTimeout(oidc.ClientContext(ctx, client), 3*time.Second)
	defer cancel()
	provider, err := oidc.NewProvider(discovery, issuer)
	var metadata struct {
		Keys string `json:"jwks_uri"`
	}
	if err != nil || provider.Claims(&metadata) != nil || metadata.Keys != issuer+"/openid/v1/jwks" {
		return nil, errors.New("cannot establish the Substrate Actor issuer and key endpoint")
	}
	verifier := provider.VerifierContext(oidc.ClientContext(ctx, client), &oidc.Config{
		ClientID: claudeCanaryAudience, SupportedSigningAlgs: []string{"ES256", "RS256"},
	})
	return func(ctx context.Context, raw string) bool {
		token, err := verifier.Verify(ctx, raw)
		if err != nil {
			return false
		}
		actor, ok := strings.CutPrefix(token.Subject, "actor/")
		space, name, separated := strings.Cut(actor, "/")
		return ok && separated && space != "" && name != "" && !strings.Contains(name, "/")
	}, nil
}

func newIssuerClient(trustBundle string) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialTLSContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		roots, err := readServiceDNSTrust(trustBundle)
		if err != nil {
			return nil, err
		}
		dialer := tls.Dialer{Config: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
		return dialer.DialContext(ctx, network, address)
	}
	return &http.Client{
		Transport: transport, Timeout: 3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
