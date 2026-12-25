package actorauth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestIssuerVerifiesSignedActorAudience(t *testing.T) {
	const audience = "portfolio-schedule-memory"
	const actor = "actor/agents/scheduled-engineer"
	key := newIssuerTestKey(t)
	base64URL := base64.RawURLEncoding
	issuer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var response any
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			origin := "https://" + r.Host
			response = map[string]any{
				"issuer": origin, "jwks_uri": origin + "/openid/v1/jwks",
				"id_token_signing_alg_values_supported": []string{"ES256"},
			}
		case "/openid/v1/jwks":
			response = map[string]any{"keys": []map[string]string{{
				"kty": "EC", "kid": "actor-key", "use": "sig", "alg": "ES256", "crv": "P-256",
				"x": base64URL.EncodeToString(key.X.FillBytes(make([]byte, 32))),
				"y": base64URL.EncodeToString(key.Y.FillBytes(make([]byte, 32))),
			}}}
		default:
			http.NotFound(w, r)
			return
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Errorf("write issuer fixture: %v", err)
		}
	}))
	t.Cleanup(issuer.Close)

	trust := filepath.Join(t.TempDir(), "issuer-ca.pem")
	if err := os.WriteFile(trust, pem.EncodeToMemory(&pem.Block{
		Type: "CERTIFICATE", Bytes: issuer.Certificate().Raw,
	}), 0o600); err != nil {
		t.Fatal(err)
	}
	client := NewIssuerClient(trust)
	t.Cleanup(client.CloseIdleConnections)
	verify, err := NewVerifier(t.Context(), issuer.URL, audience, client)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, tc := range []struct {
		name, audience, subject string
		key                     *ecdsa.PrivateKey
		expiry                  time.Time
		want                    bool
	}{
		{"approved Actor", audience, actor, key, now.Add(time.Hour), true},
		{"different service audience", "repository-broker", actor, key, now.Add(time.Hour), false},
		{"different subject type", audience, "user/agents/scheduled-engineer", key, now.Add(time.Hour), false},
		{"expired token", audience, actor, key, now.Add(-time.Hour), false},
		{"different signing key", audience, actor, newIssuerTestKey(t), now.Add(time.Hour), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := signIssuerTestActor(t, tc.key, issuer.URL, tc.audience, tc.subject, tc.expiry)
			if got := verify(t.Context(), token); got != tc.want {
				t.Errorf("verify = %t, want %t", got, tc.want)
			}
		})
	}
}

func newIssuerTestKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func signIssuerTestActor(t *testing.T, key *ecdsa.PrivateKey, issuer, audience, subject string, expiry time.Time) string {
	t.Helper()
	claims, err := json.Marshal(map[string]any{
		"iss": issuer, "aud": []string{audience}, "sub": subject, "exp": expiry.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	base64URL := base64.RawURLEncoding
	header := base64URL.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256","kid":"actor-key"}`))
	unsigned := header + "." + base64URL.EncodeToString(claims)
	digest := sha256.Sum256([]byte(unsigned))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	var signature [64]byte
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return unsigned + "." + base64URL.EncodeToString(signature[:])
}
