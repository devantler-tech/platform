package actorauth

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

// SubstrateIssuer is the private OIDC issuer for Substrate Actor tokens.
const SubstrateIssuer = "https://idp.ate-system.svc"

// Verifier checks an Actor token's signature, claims, and audience.
type Verifier func(context.Context, string) bool

// NewVerifier discovers the issuer's keys and creates a verifier for the required audience.
func NewVerifier(ctx context.Context, issuer, audience string, client *http.Client) (Verifier, error) {
	origin, err := url.Parse(issuer)
	if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil ||
		origin.Path != "" || origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" || client == nil || audience == "" {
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
		ClientID: audience, SupportedSigningAlgs: []string{"ES256", "RS256"},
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

// NewIssuerClient uses the projected CA for direct HTTPS requests to the issuer.
func NewIssuerClient(trustBundle string) *http.Client {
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
