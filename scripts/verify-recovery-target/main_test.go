package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

const (
	fixtureUID  = "12345678-4321-4321-4321-1234567890ab"
	systemJSON  = `{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"kube-system","uid":"` + fixtureUID + `"},"status":{"phase":"Active"}}`
	absentJSON  = `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"NotFound","code":404,"details":{"name":"flux-system","kind":"namespaces"}}`
	privateUID  = "12345678-4321-4321-4321-1234567890cd"
	privateJSON = `{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"platform-recovery-workloads","uid":"` + privateUID + `"},"status":{"phase":"Active"}}`
)

func TestTargetFileRequiresExactCanonicalIdentity(t *testing.T) {
	config := targetConfig{
		CAPEM: []byte("fixture"), Endpoint: "https://10.42.0.5:6443", KubeSystemUID: fixtureUID, Schema: 1, TargetID: "dr-fixture",
	}
	good, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readTarget("dr-fixture", bytes.NewReader(good)); err != nil {
		t.Fatal(err)
	}
	if _, err := readTarget("dr-other", bytes.NewReader(good)); err == nil {
		t.Fatal("accepted another target ID")
	}
	alias := bytes.Replace(good, []byte(`"endpoint":`), []byte(`"Endpoint":`), 1)
	duplicate := bytes.Replace(good, []byte(`"endpoint":`), []byte(`"endpoint":"https://10.0.0.1:6443","endpoint":`), 1)
	for _, invalid := range [][]byte{alias, duplicate, append(bytes.Clone(good), '\n')} {
		if _, err := readTarget("dr-fixture", bytes.NewReader(invalid)); err == nil {
			t.Fatal("accepted a noncanonical target")
		}
	}
	for _, invalid := range []string{
		"https://8.8.8.8:6443", "https://cluster.example:6443", "http://10.1.1.1:6443", "https://10.1.1.1",
		"https://foo@10.1.1.1:6443", "https://10.1.1.1:6443/", "https://10.1.1.1:6443?other",
		"https://[fd00::1%25other]:6443", "https://10.1.1.1:0",
	} {
		if privateAPI(invalid) {
			t.Errorf("accepted %q", invalid)
		}
	}
	if !privateAPI("https://[fd00::1]:6443") {
		t.Fatal("refused private IPv6")
	}
}

func TestColdTargetReadbackOverMutualTLS(t *testing.T) {
	now := time.Now()
	makeCert := func(serial int64, usage x509.ExtKeyUsage, lifetime time.Duration, parent *x509.Certificate, signer ed25519.PrivateKey) (tls.Certificate, ed25519.PrivateKey) {
		t.Helper()
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		cert := &x509.Certificate{
			SerialNumber: big.NewInt(serial), NotBefore: now.Add(-time.Minute), NotAfter: now.Add(lifetime),
			Subject:     pkix.Name{CommonName: "dr-fixture-reader"},
			ExtKeyUsage: []x509.ExtKeyUsage{usage},
		}
		if parent == nil {
			cert.IsCA, cert.BasicConstraintsValid, cert.KeyUsage = true, true, x509.KeyUsageCertSign
			cert.ExtKeyUsage = nil
			parent, signer = cert, key
		} else if usage == x509.ExtKeyUsageServerAuth {
			cert.IPAddresses = []net.IP{net.ParseIP("10.42.0.5")}
		}
		der, err := x509.CreateCertificate(rand.Reader, cert, parent, pub, signer)
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, key
	}
	issuer, issuerKey := makeCert(1, x509.ExtKeyUsageAny, 24*time.Hour, nil, nil)
	wrongIssuer, _ := makeCert(2, x509.ExtKeyUsageAny, 24*time.Hour, nil, nil)
	serverCert, _ := makeCert(3, x509.ExtKeyUsageServerAuth, time.Hour, issuer.Leaf, issuerKey)
	clientCert, _ := makeCert(4, x509.ExtKeyUsageClientAuth, time.Hour, issuer.Leaf, issuerKey)
	longLivedCert, _ := makeCert(5, x509.ExtKeyUsageClientAuth, 6*time.Hour, issuer.Leaf, issuerKey)
	if err := verifySubject(clientCert.Leaf, "dr-fixture-reader"); err != nil {
		t.Fatal(err)
	}
	if err := verifySubject(clientCert.Leaf, "dr-fixture-worker"); err == nil {
		t.Fatal("accepted the reader certificate as the restore identity")
	}
	withGroup := *clientCert.Leaf
	withGroup.Subject.Names = append([]pkix.AttributeTypeAndValue{}, clientCert.Leaf.Subject.Names...)
	withGroup.Subject.Names = append(withGroup.Subject.Names, pkix.AttributeTypeAndValue{Type: []int{2, 5, 4, 10}, Value: "system:masters"})
	if err := verifySubject(&withGroup, "dr-fixture-reader"); err == nil {
		t.Fatal("accepted an unexpected group in the certificate")
	}
	serverPool := x509.NewCertPool()
	serverPool.AddCert(issuer.Leaf)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: issuer.Leaf.Raw})
	caWrong := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: wrongIssuer.Leaf.Raw})
	if _, err := newClient(ca, longLivedCert, now); err == nil {
		t.Fatal("accepted a long-lived machine certificate")
	}

	for _, tc := range []struct {
		name        string
		uid         string
		ca          []byte
		status      int
		body        string
		ready       bool
		afterSystem bool
	}{
		{"cold target", fixtureUID, ca, 404, absentJSON, true, true},
		{"replacement cluster", "aaaaaaaa-4321-4321-4321-1234567890ab", ca, 404, absentJSON, false, false},
		{"wrong CA", fixtureUID, caWrong, 404, absentJSON, false, false},
		{"already bootstrapped", fixtureUID, ca, 200, `{"kind":"Namespace"}`, false, true},
		{"forbidden", fixtureUID, ca, 403, absentJSON, false, true},
		{"proxy 404", fixtureUID, ca, 404, "page not found", false, true},
		{"wrong namespace 404", fixtureUID, ca, 404, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"NotFound","code":404,"details":{"name":"another","kind":"namespaces"}}`, false, true},
		{"redirect", fixtureUID, ca, 307, absentJSON, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fluxReads := make(chan struct{}, 2)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if len(r.TLS.VerifiedChains) == 0 || r.Method != http.MethodGet {
					t.Error("expected authenticated read-only access")
				}
				switch r.URL.Path {
				case "/api/v1/namespaces/kube-system":
					_, _ = io.WriteString(w, systemJSON)
				case "/api/v1/namespaces/flux-system":
					fluxReads <- struct{}{}
					w.Header().Set("Location", "/unexpected-redirect")
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
				case "/api/v1/namespaces/platform-recovery-workloads":
					_, _ = io.WriteString(w, privateJSON)
				default:
					t.Error("unexpected Kubernetes request")
				}
			}))
			server.Config.ErrorLog = log.New(io.Discard, "", 0)
			server.TLS = &tls.Config{
				Certificates: []tls.Certificate{serverCert},
				ClientAuth:   tls.RequireAndVerifyClientCert,
				ClientCAs:    serverPool,
			}
			server.StartTLS()
			defer server.Close()

			t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
			config := targetConfig{Endpoint: "https://10.42.0.5:6443", KubeSystemUID: tc.uid}
			client, err := newClient(tc.ca, clientCert, now)
			if err != nil {
				t.Fatal(err)
			}
			defer client.CloseIdleConnections()
			transport := client.Transport.(*http.Transport)
			transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				if addr != "10.42.0.5:6443" {
					t.Errorf("unexpected address %q", addr)
				}
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			}
			if err := checkTarget(client, config); (err == nil) != tc.ready {
				t.Fatalf("readback result %v, want ready %t", err, tc.ready)
			}
			if got := len(fluxReads); got > 1 || (got == 1) != tc.afterSystem {
				t.Fatalf("read flux-system %d times", got)
			}
			if tc.name == "cold target" {
				if err := checkActivationTarget(client, config, privateUID); err != nil {
					t.Fatal(err)
				}
				if err := checkActivationTarget(client, config, fixtureUID); err == nil {
					t.Fatal("accepted a replacement private namespace UID")
				}
				if got := len(fluxReads); got != 1 {
					t.Fatalf("the activator must never query the flux-system namespace: got %d reads", got)
				}
			}
		})
	}
}
