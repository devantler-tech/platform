package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const day = 24 * time.Hour

var now = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

func certificate(t *testing.T, left time.Duration) string {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now.Add(-day), NotAfter: now.Add(left)}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	return base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestCheckClaudeSignIn(t *testing.T) {
	issued := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := issued.AddDate(1, 0, 0)

	for _, tt := range []struct {
		name, issuedOn, want string
		today                time.Time
		status               int
	}{
		{"61 days", "2026-12-01\n", "OK, 61 days left", end.AddDate(0, 0, -61), 0},
		{"60 days", "2026-12-01\n", "RENEW NOW, 60 days left", end.AddDate(0, 0, -60).Add(23 * time.Hour), 1},
		{"expired", "2026-12-01\n", "RENEW NOW, sign-in expired", end, 1},
		{"missing", "", "UNKNOWN", end, 1},
		{"invalid", "invalid-date", "UNKNOWN", end, 1},
		{"future", "2028-01-01", "UNKNOWN", end, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "issued-on.txt")
			if tt.issuedOn != "" {
				if err := os.WriteFile(path, []byte(tt.issuedOn), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			var out strings.Builder
			status := checkClaudeSignIn(tt.today, path, &out)
			if status != tt.status || !strings.Contains(out.String(), tt.want) {
				t.Errorf("status %d, output %q", status, out.String())
			}
			if tt.issuedOn != "" && strings.Contains(out.String(), strings.TrimSpace(tt.issuedOn)) {
				t.Errorf("output includes the issue date: %q", out.String())
			}
		})
	}
}

func kubeConfig(ca, client string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Config
contexts:
- {name: other, context: {cluster: other, user: other}}
- {name: admin@prod, context: {cluster: prod, user: admin}}
clusters:
- {name: prod, cluster: {server: "https://example.invalid", certificate-authority-data: %q}}
users:
- {name: other, user: {client-certificate-data: private-value}}
- {name: admin, user: {client-certificate-data: %q, client-key-data: private-value}}
`, ca, client)
}

func talosConfig(ca, client string) string {
	return fmt.Sprintf("context: prod\ncontexts:\n  prod: {endpoints: [192.0.2.1], ca: %q, crt: %q, key: private-value}\n", ca, client)
}

func TestCheck(t *testing.T) {
	long, soon, over := certificate(t, 61*day), certificate(t, 59*day), certificate(t, -time.Hour)

	join := func(parts ...string) string {
		var all []byte

		for _, part := range parts {
			text, err := base64.StdEncoding.DecodeString(part)
			if err != nil {
				t.Fatal(err)
			}

			all = append(all, text...)
		}

		return base64.StdEncoding.EncodeToString(all)
	}
	damaged := base64.StdEncoding.EncodeToString([]byte("-----BEGIN CERTIFICATE-----\n!!!!\n-----END CERTIFICATE-----\n"))
	soonText, err := base64.StdEncoding.DecodeString(soon)
	if err != nil {
		t.Fatal(err)
	}
	cut := base64.StdEncoding.EncodeToString(soonText[:len(soonText)-30])

	for name, tc := range map[string]struct {
		kube, talos         string
		kubeWant, talosWant string
		status              int
	}{
		"both last":              {kubeConfig(long, long), talosConfig(long, long), "OK", "OK", 0},
		"client certificate":     {kubeConfig(long, soon), talosConfig(long, soon), "RENEW NOW", "RENEW NOW", 1},
		"authority certificate":  {kubeConfig(soon, long), talosConfig(soon, long), "RENEW NOW", "RENEW NOW", 1},
		"already expired":        {kubeConfig(long, over), talosConfig(long, long), "RENEW NOW", "OK", 1},
		"empty secrets":          {"", "", "UNKNOWN", "UNKNOWN", 1},
		"no client certificate":  {kubeConfig(long, ""), talosConfig(long, ""), "UNKNOWN", "UNKNOWN", 1},
		"no matching context":    {strings.ReplaceAll(kubeConfig(long, long), "admin@prod", "x"), "context: x\n", "UNKNOWN", "UNKNOWN", 1},
		"good then damaged":      {kubeConfig(long, join(long, damaged)), talosConfig(long, join(long, damaged)), "UNKNOWN", "UNKNOWN", 1},
		"damaged then good":      {kubeConfig(long, join(damaged, long)), talosConfig(long, join(damaged, long)), "UNKNOWN", "UNKNOWN", 1},
		"good then cut off":      {kubeConfig(long, join(long, cut)), talosConfig(long, join(long, cut)), "UNKNOWN", "UNKNOWN", 1},
		"two that last":          {kubeConfig(long, join(long, long)), talosConfig(join(long, long), long), "OK", "OK", 0},
		"second one ends soon":   {kubeConfig(long, join(long, soon)), talosConfig(join(long, soon), long), "RENEW NOW", "RENEW NOW", 1},
		"text that is not a key": {kubeConfig(long, "private-value"), "private-value: [", "UNKNOWN", "UNKNOWN", 1},
	} {
		t.Run(name, func(t *testing.T) {
			var out strings.Builder

			status := check(now, tc.kube, tc.talos, &out)
			lines := strings.Split(out.String(), "\n")

			if status != tc.status || !strings.HasPrefix(lines[0], "KUBE_CONFIG: "+tc.kubeWant) ||
				!strings.HasPrefix(lines[1], "TALOS_CONFIG: "+tc.talosWant) || len(lines) != 3 {
				t.Errorf("status %d, output:\n%s", status, out.String())
			}

			if strings.Contains(out.String(), "private-value") || strings.Contains(out.String(), "202") {
				t.Errorf("the output holds a value or a date:\n%s", out.String())
			}
		})
	}
}
