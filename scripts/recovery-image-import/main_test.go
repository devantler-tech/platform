package main

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFixture(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPermitRequiresIndependentCurrentApproval(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "images.json")
	signature := filepath.Join(dir, "images.sig")
	approver := filepath.Join(dir, "approver.pem")
	signer := filepath.Join(dir, "signer.pem")
	newKey := func(path string) *rsa.PrivateKey {
		t.Helper()
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		public, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		writeFixture(t, path, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: public}))
		return key
	}
	key := newKey(approver)
	newKey(signer)
	now := time.Now().UTC().Truncate(time.Second)
	pin := strings.Repeat("a", 64)
	request := permit{
		Architecture: "arm64", ExpiresAt: now.Add(time.Hour).Format(time.RFC3339),
		Generation: pin, Images: []string{"mirror.example.invalid/dr/openbao@sha256:" + pin},
		NodeIP: "10.10.3.8", NodeName: "dr-test-worker-1", NodeUID: "a2345678-4321-4321-4321-1234567890ab",
		NotBefore: now.Add(-time.Hour).Format(time.RFC3339), Operation: "import_recovery_images",
		Schema: 1, TalosCADigest: pin, TargetConfigDigest: pin, TargetID: "dr-test",
	}
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(raw)
	signed, err := rsa.SignPSS(rand.Reader, key, crypto.SHA256, digest[:], &rsa.PSSOptions{SaltLength: 32})
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, path, raw)
	writeFixture(t, signature, signed)
	if verified, expiry, err := approvedPermit(path, signature, approver, signer, pin, now); err != nil ||
		verified.NodeIP != request.NodeIP || !expiry.Equal(now.Add(time.Hour)) {
		t.Fatal("valid independent approval refused", err)
	}
	for _, tt := range []struct {
		name       string
		key        string
		generation string
		now        time.Time
	}{
		{name: "same signing key", key: approver, generation: pin, now: now},
		{name: "other generation", key: signer, generation: strings.Repeat("b", 64), now: now},
		{name: "expired permit", key: signer, generation: pin, now: now.Add(time.Hour)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, _, err := approvedPermit(path, signature, approver, tt.key, tt.generation, tt.now); err == nil {
				t.Fatal("admitted invalid approval")
			}
		})
	}
	writeFixture(t, path, []byte(strings.Replace(string(raw), request.NodeIP, "10.10.3.9", 1)))
	if _, _, err := approvedPermit(path, signature, approver, signer, pin, now); err == nil {
		t.Fatal("admitted modified approval")
	}
}

func TestDirectTalosConfigRequiresBoundCAAndShortCertificate(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	certificate := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, certificate, certificate, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: private})
	encode := base64.StdEncoding.EncodeToString
	config := map[string]string{
		"ca": encode(certPEM), "crt": encode(certPEM), "key": encode(keyPEM),
	}
	path := filepath.Join(t.TempDir(), "talosconfig")
	writeConfig := func() {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"context": "dr-test", "contexts": map[string]any{"dr-test": config}})
		if err != nil {
			t.Fatal(err)
		}
		writeFixture(t, path, raw)
	}
	writeConfig()
	pin := digestBytes(certPEM)
	if verified, expiry, err := directTalosConfig(path, "dr-test", pin, now); err != nil ||
		verified.CA != config["ca"] || !expiry.Equal(certificate.NotAfter) {
		t.Fatal("valid direct Talos certificate refused", err)
	}
	if _, _, err := directTalosConfig(path, "dr-test", strings.Repeat("a", 64), now); err == nil {
		t.Fatal("admitted a different Talos CA")
	}
	if _, _, err := directTalosConfig(path, "dr-test", pin, certificate.NotAfter); err == nil {
		t.Fatal("admitted an expired Talos certificate")
	}
	config["proxy-url"] = "https://proxy.example.invalid"
	writeConfig()
	if _, _, err := directTalosConfig(path, "dr-test", pin, now); err == nil {
		t.Fatal("admitted a proxied Talos session")
	}
}

func TestStoragePermitSchemaRequiresExactlyOnePlanPin(t *testing.T) {
	pin := strings.Repeat("a", 64)
	for _, tt := range []struct {
		schema     int
		digest     string
		authorized bool
	}{
		{schema: 1, authorized: true},
		{schema: 1, digest: pin},
		{schema: 2},
		{schema: 2, digest: pin, authorized: true},
		{schema: 2, digest: "none"},
		{schema: 3, digest: pin},
	} {
		request := permit{Schema: tt.schema, StoragePlanDigest: tt.digest}
		if request.validSchema() != tt.authorized {
			t.Errorf("unexpected admission for schema %d with digest %q", tt.schema, tt.digest)
		}
	}
}
