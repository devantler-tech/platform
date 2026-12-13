package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	"google.golang.org/grpc"
)

type fixtureIssuer struct {
	t     *testing.T
	reply *machine.GenerateClientConfiguration
}

func (i fixtureIssuer) GenerateClientConfiguration(_ context.Context,
	request *machine.GenerateClientConfigurationRequest, _ ...grpc.CallOption) (
	*machine.GenerateClientConfigurationResponse, error) {
	i.t.Helper()
	if !slices.Equal(request.GetRoles(), []string{"os:admin"}) || request.GetCrtTtl().AsDuration() != 45*time.Minute {
		i.t.Fatal("certificate request exceeded the native import privilege or lifetime")
	}
	return &machine.GenerateClientConfigurationResponse{Messages: []*machine.GenerateClientConfiguration{i.reply}}, nil
}

func TestLeaseVerifiesCAPrivilegeLifetimeAndNewKey(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	pair := func(template, issuer *x509.Certificate, signer *ecdsa.PrivateKey) ([]byte, []byte, *ecdsa.PrivateKey) {
		t.Helper()
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		if issuer == nil {
			issuer, signer = template, key
		}
		certDER, err := x509.CreateCertificate(rand.Reader, template, issuer, &key.PublicKey, signer)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}),
			pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), key
	}
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Hour),
		NotAfter: now.Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	ca, _, caKey := pair(caTemplate, nil, nil)
	clientPair := func(id int64, ttl time.Duration, roles ...string) *machine.GenerateClientConfiguration {
		t.Helper()
		template := &x509.Certificate{SerialNumber: big.NewInt(id), NotBefore: now.Add(-time.Minute),
			NotAfter: now.Add(ttl - time.Minute), KeyUsage: x509.KeyUsageDigitalSignature,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
		template.Subject.Organization = roles
		cert, key, _ := pair(template, caTemplate, caKey)
		return &machine.GenerateClientConfiguration{Ca: ca, Crt: cert, Key: key}
	}
	bootstrap := clientPair(2, 6*time.Hour, "os:admin")
	encode := base64.StdEncoding.EncodeToString
	admin := &clientconfig.Context{CA: encode(bootstrap.Ca), Crt: encode(bootstrap.Crt), Key: encode(bootstrap.Key)}
	short := clientPair(3, 45*time.Minute, "os:admin")
	cfg, info, err := requestImageLease(t.Context(), fixtureIssuer{t, short}, "dr-lease", "10.10.3.8", admin)
	if err != nil || info.TargetID != "dr-lease" || info.TalosCADigest != digestBytes(ca) ||
		info.Expires != now.Add(44*time.Minute).Unix() || cfg.Context != "dr-lease" ||
		!slices.Equal(cfg.Contexts[cfg.Context].Endpoints, []string{"10.10.3.8"}) {
		t.Fatal("valid isolated image lease refused", err)
	}
	unboundCA := clientPair(4, 45*time.Minute, "os:admin")
	unboundCA.Ca = []byte("unrelated CA")
	for _, tt := range []struct {
		name  string
		reply *machine.GenerateClientConfiguration
	}{
		{"wrong CA", unboundCA},
		{"overlong lease", clientPair(5, time.Hour, "os:admin")},
		{"extra privilege", clientPair(6, 45*time.Minute, "os:admin", "os:impersonator")},
		{"insufficient privilege", clientPair(7, 45*time.Minute, "os:operator")},
		{"reused bootstrap credential", bootstrap},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, _, err := requestImageLease(t.Context(), fixtureIssuer{t, tt.reply}, "dr-lease", "10.10.3.8", admin); err == nil {
				t.Fatal("accepted an unbound certificate")
			}
		})
	}
}
