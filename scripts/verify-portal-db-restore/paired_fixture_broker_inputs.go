package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"time"
)

const (
	pairedFixtureBrokerDir        = "/run/fixture-dex"
	pairedFixtureBrokerSecret     = "paired-fixture-dex-serving"
	pairedFixturePortalOIDCSecret = "paired-fixture-portal-oidc"
	pairedFixturePortalAppName    = "portal-restore"
	pairedFixturePortalClientID   = "business-portal"
)

func pairedFixtureBrokerSecrets(binding pairedRestoreBinding, providerCA string, credential pairedFixtureDexCredentials) ([2]object, error) {
	run := binding.Run
	host := pairedFixtureHost(pairedFixtureDexServiceName, run)
	ca, cert, key, err := generateFixtureServingTLS(host, "Portal recovery broker CA")
	if err != nil {
		return [2]object{}, refusal{"fixture-broker-tls"}
	}
	var entropy [32]byte
	// crypto/rand.Read fills the buffer or terminates the process on entropy failure.
	rand.Read(entropy[:])
	portalSecret := base64.RawURLEncoding.EncodeToString(entropy[:])
	data, err := json.Marshal(pairedFixtureBrokerConfig(run, credential, portalSecret))
	if err != nil {
		return [2]object{}, refusal{"fixture-broker-config"}
	}
	namespace := pairedRestoreNamespace + run
	return [2]object{
		pairedFixtureSecret(binding, namespace, pairedFixtureBrokerSecret, "Opaque", map[string]string{
			"tls.crt": cert, "tls.key": key, "provider-ca.crt": providerCA, "dex.json": string(data),
		}),
		pairedFixtureSecret(binding, namespace, pairedFixturePortalOIDCSecret, "Opaque", map[string]string{
			"ca.crt": ca, "client-secret": portalSecret,
		}),
	}, nil
}

func pairedFixtureBrokerConfig(run string, credential pairedFixtureDexCredentials, portalSecret string) object {
	return object{
		"issuer":  "https://" + pairedFixtureHost(pairedFixtureDexServiceName, run),
		"storage": object{"type": "memory"},
		"web": object{
			"https": "0.0.0.0:5556", "tlsMinVersion": "1.2",
			"tlsCert": pairedFixtureBrokerDir + "/tls.crt", "tlsKey": pairedFixtureBrokerDir + "/tls.key",
		},
		"logger": object{"level": "warn"},
		"oauth2": object{
			"grantTypes": []string{"authorization_code"}, "responseTypes": []string{"code"}, "skipApprovalScreen": true,
			"pkce": object{"enforce": true, "codeChallengeMethodsSupported": []string{"S256"}},
		},
		"enablePasswordDB": false,
		"connectors": []any{object{
			"type": "oidc", "id": "customer-zitadel", "name": "Fictional account",
			"config": object{
				"issuer":   "https://" + pairedFixtureHost(pairedIdentityServiceName, run),
				"clientID": credential.ClientID, "clientSecret": credential.ClientSecret, "redirectURI": credential.Redirect,
				"rootCAs": []string{pairedFixtureBrokerDir + "/provider-ca.crt"}, "scopes": []string{"profile", "email"},
				"getUserInfo": true, "insecureSkipEmailVerified": false, "insecureSkipVerify": false, "pkceChallenge": "S256",
			},
		}},
		"staticClients": []any{object{
			"id": pairedFixturePortalClientID, "name": "Fictional portal", "secret": portalSecret,
			"redirectURIs": []string{"https://" + pairedFixtureHost(pairedFixturePortalAppName, run) + "/callback"},
		}},
	}
}

// Each run owns a new trust root. Only its public certificate and the signed
// leaf are kept in the fixture; the CA private key is never serialized.
func generateFixtureServingTLS(host, authority string) (ca, certificate, key string, err error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", "", err
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", "", err
	}
	now := time.Now()
	root := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: authority},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(24 * time.Hour),
		BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign, MaxPathLenZero: true,
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), DNSNames: []string{host},
		NotBefore: root.NotBefore, NotAfter: root.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	caDER, err := x509.CreateCertificate(rand.Reader, root, root, &caKey.PublicKey, caKey)
	if err != nil {
		return "", "", "", err
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, root, &leafKey.PublicKey, caKey)
	if err != nil {
		return "", "", "", err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		return "", "", "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})),
		string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})), nil
}
