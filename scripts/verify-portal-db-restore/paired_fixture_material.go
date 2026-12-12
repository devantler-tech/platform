package main

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"os"
	"strings"
)

type pairedFixtureIdentityMaterial struct {
	ca, certificate, privateKey, master string
}

func (m pairedFixtureIdentityMaterial) digest() string {
	h := sha256.New()
	for _, file := range []string{m.ca, m.certificate, m.privateKey, m.master} {
		sum := sha256.Sum256([]byte(file))
		_, _ = h.Write(sum[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Bind the archived provider's files to the exact run before provisioning
// Kubernetes resources. The provider will reuse this master key on restore.
func readPairedFixtureIdentityMaterial(root *os.Root, run string) (pairedFixtureIdentityMaterial, error) {
	master, err := pairedFixtureSeedFile(root, "identity-master")
	raw, decodeErr := hex.DecodeString(master)
	if err != nil || decodeErr != nil || len(raw) != 16 || !digits.MatchString(run) {
		return pairedFixtureIdentityMaterial{}, refusal{"fixture-identity-master"}
	}
	ca, caErr := pairedFixtureSeedFile(root, "identity-tls/ca.crt")
	cert, certErr := pairedFixtureSeedFile(root, "identity-tls/tls.crt")
	key, keyErr := pairedFixtureSeedFile(root, "identity-tls/tls.key")
	if caErr != nil || certErr != nil || keyErr != nil ||
		!validPairedFixtureIdentityTLS(ca, cert, key, pairedFixtureHost(pairedIdentityServiceName, run)) {
		return pairedFixtureIdentityMaterial{}, refusal{"fixture-identity-serving-trust"}
	}
	return pairedFixtureIdentityMaterial{ca: ca, certificate: cert, privateKey: key, master: master}, nil
}

func validPairedFixtureIdentityTLS(root, cert, key, hostname string) bool {
	caPEM, remaining := pem.Decode([]byte(root))
	if caPEM == nil || caPEM.Type != "CERTIFICATE" || strings.TrimSpace(string(remaining)) != "" {
		return false
	}
	ca, err := x509.ParseCertificate(caPEM.Bytes)
	if err != nil || !ca.IsCA || ca.CheckSignatureFrom(ca) != nil {
		return false
	}
	pair, err := tls.X509KeyPair([]byte(cert), []byte(key))
	if err != nil || len(pair.Certificate) != 1 {
		return false
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil || leaf.IsCA || len(leaf.DNSNames) != 1 || leaf.DNSNames[0] != hostname ||
		len(leaf.IPAddresses) != 0 || len(leaf.URIs) != 0 || len(leaf.EmailAddresses) != 0 {
		return false
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	_, err = leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: hostname})
	return err == nil
}
