package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/devantler-tech/platform/kagent-runtime-services/internal/actorauth"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

func TestVerifiesSubstrateActorTokenIndependently(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		issuer := "https://" + r.Host
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer": issuer, "jwks_uri": issuer + "/openid/v1/jwks",
				"id_token_signing_alg_values_supported": []string{"ES256"},
			})
		case "/openid/v1/jwks":
			_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{
				Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "test-key", Algorithm: "ES256", Use: "sig"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	trustBundle := filepath.Join(t.TempDir(), "ca.pem")
	trusted := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(trustBundle, trusted, 0600); err != nil {
		t.Fatal(err)
	}
	client := actorauth.NewIssuerClient(trustBundle)
	defer client.CloseIdleConnections()
	issuer := server.URL
	verify, err := actorauth.NewVerifier(t.Context(), issuer, claudeCanaryAudience, client)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	valid := jwt.Claims{
		Issuer: issuer, Subject: "actor/isolated/demo",
		Audience: jwt.Audience{"kagent-agent-info", claudeCanaryAudience},
		Expiry:   jwt.NewNumericDate(now.Add(time.Minute)), NotBefore: jwt.NewNumericDate(now.Add(-time.Minute)),
	}
	for _, test := range []struct {
		name        string
		change      func(*jwt.Claims)
		key         *ecdsa.PrivateKey
		wantAllowed bool
	}{
		{name: "signed actor for this gate", key: key, wantAllowed: true},
		{name: "signature from another key", key: otherKey},
		{name: "controller audience only", key: key, change: func(c *jwt.Claims) {
			c.Audience = jwt.Audience{"kagent-agent-info"}
		}},
		{name: "sibling service audience", key: key, change: func(c *jwt.Claims) {
			c.Audience = jwt.Audience{"kagent-agent-info", "portfolio-schedule-memory"}
		}},
		{name: "expired", key: key, change: func(c *jwt.Claims) {
			c.Expiry = jwt.NewNumericDate(now.Add(-time.Minute))
		}},
		{name: "not yet valid", key: key, change: func(c *jwt.Claims) {
			c.NotBefore = jwt.NewNumericDate(now.Add(10 * time.Minute))
		}},
		{name: "wrong issuer", key: key, change: func(c *jwt.Claims) {
			c.Issuer = "https://different-issuer.example.invalid"
		}},
		{name: "worker token", key: key, change: func(c *jwt.Claims) {
			c.Subject = "worker-for-actor/isolated/demo"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			claims := valid
			if test.change != nil {
				test.change(&claims)
			}
			signer, err := jose.NewSigner(
				jose.SigningKey{Algorithm: jose.ES256, Key: test.key},
				(&jose.SignerOptions{}).WithHeader(jose.HeaderKey("kid"), "test-key"),
			)
			if err != nil {
				t.Fatal(err)
			}
			token, err := jwt.Signed(signer).Claims(claims).Serialize()
			if err != nil {
				t.Fatal(err)
			}
			if got := verify(t.Context(), token); got != test.wantAllowed {
				t.Fatalf("token allowed = %t, want %t", got, test.wantAllowed)
			}
		})
	}
}
