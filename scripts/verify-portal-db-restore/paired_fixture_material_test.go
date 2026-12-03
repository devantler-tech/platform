package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPairedFixtureIdentityMaterialRequiresExactPrivateTrust(t *testing.T) {
	for _, fault := range []string{"", "different hostname", "different server key", "invalid master key"} {
		t.Run(fault, func(t *testing.T) {
			dir := t.TempDir()
			writeFixtureNativeIdentityMaterial(t, dir, fixturePairedRun, fault)
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = root.Close() }()
			_, err = readPairedFixtureIdentityMaterial(root, fixturePairedRun)
			if (err == nil) != (fault == "") {
				t.Fatal("the runtime material did not distinguish an exact run-bound certificate from a refusal")
			}
		})
	}
}

func writeFixtureNativeIdentityMaterial(t *testing.T, dir, run, fault string) {
	t.Helper()
	caPublic, caPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serverPublic, serverPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	root := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Fixture CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	host := "accounts-restore.portal-recovery-" + run + ".svc.cluster.local"
	if fault == "different hostname" {
		host = "accounts.devantler.tech"
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "Fixture identity"},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Minute),
		DNSNames: []string{host}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	caDER, err := x509.CreateCertificate(rand.Reader, root, root, caPublic, caPrivate)
	if err != nil {
		t.Fatal(err)
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, root, serverPublic, caPrivate)
	if err != nil {
		t.Fatal(err)
	}
	if fault == "different server key" {
		serverPrivate = caPrivate
	}
	key, err := x509.MarshalPKCS8PrivateKey(serverPrivate)
	if err != nil {
		t.Fatal(err)
	}
	master := strings.Repeat("a", 32)
	if fault == "invalid master key" {
		master = strings.Repeat("z", 32)
	}
	if err := os.Mkdir(filepath.Join(dir, "identity-tls"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"identity-master":      []byte(master),
		"identity-tls/ca.crt":  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		"identity-tls/tls.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
		"identity-tls/tls.key": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
