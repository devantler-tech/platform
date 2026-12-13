package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/netip"
	"os"
	"slices"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	talos "github.com/siderolabs/talos/pkg/machinery/client"
	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	"github.com/siderolabs/talos/pkg/machinery/role"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/durationpb"
)

const imageLeaseTTL = 45 * time.Minute

type imageLease struct {
	Schema        int    `json:"schema"`
	TargetID      string `json:"target_id"`
	TalosCADigest string `json:"talos_ca_sha256"`
	Expires       int64  `json:"expires_at_epoch"`
}

func lease(target, control, source, destination string, output io.Writer) error {
	address, err := netip.ParseAddr(control)
	if !targetPattern.MatchString(target) || err != nil || address.String() != control ||
		!netip.MustParsePrefix("10.0.0.0/8").Contains(address) {
		return errApproval
	}
	admin, err := readTalosConfig(source, target)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client, err := talos.New(ctx, talos.WithConfigContext(admin), talos.WithEndpoints(control))
	if err != nil {
		return errTarget
	}
	defer func() { _ = client.Close() }()
	config, info, err := requestImageLease(talos.WithNode(ctx, control), client.MachineClient, target, control, admin)
	if err != nil {
		return err
	}
	raw, err := config.Bytes()
	if err != nil {
		return errApproval
	}
	file, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return errApproval
	}
	_, writeErr := file.Write(raw)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(destination)
		return errApproval
	}
	return json.NewEncoder(output).Encode(info)
}

type leaseIssuer interface {
	GenerateClientConfiguration(context.Context, *machine.GenerateClientConfigurationRequest, ...grpc.CallOption) (
		*machine.GenerateClientConfigurationResponse, error)
}

func requestImageLease(ctx context.Context, issuer leaseIssuer, target, control string, admin *clientconfig.Context) (
	*clientconfig.Config, imageLease, error) {
	ca, source, err := credentials(admin, time.Now())
	if err != nil || !slices.Contains(source.Subject.Organization, string(role.Admin)) {
		return nil, imageLease{}, errApproval
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, imageLease{}, errApproval
	}
	response, err := issuer.GenerateClientConfiguration(ctx, &machine.GenerateClientConfigurationRequest{
		Roles: []string{string(role.Admin)}, CrtTtl: durationpb.New(imageLeaseTTL),
	}, grpc.MaxCallRecvMsgSize(65536))
	if err != nil || len(response.GetMessages()) != 1 {
		return nil, imageLease{}, errTarget
	}
	issued := response.GetMessages()[0]
	encode := base64.StdEncoding.EncodeToString
	selected := &clientconfig.Context{CA: encode(issued.GetCa()), Crt: encode(issued.GetCrt()), Key: encode(issued.GetKey()),
		Endpoints: []string{control}}
	now := time.Now()
	replyCA, certificate, err := credentials(selected, now)
	if err != nil || !bytes.Equal(ca, replyCA) || bytes.Equal(source.RawSubjectPublicKeyInfo, certificate.RawSubjectPublicKeyInfo) ||
		!slices.Equal(certificate.Subject.Organization, []string{string(role.Admin)}) ||
		certificate.NotAfter.After(now.Add(imageLeaseTTL)) || certificate.NotAfter.Sub(certificate.NotBefore) > imageLeaseTTL {
		return nil, imageLease{}, errApproval
	}
	if _, err := certificate.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: now,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return nil, imageLease{}, errApproval
	}
	config := &clientconfig.Config{Context: target, Contexts: map[string]*clientconfig.Context{target: selected}}
	return config, imageLease{Schema: 1, TargetID: target, TalosCADigest: digestBytes(ca),
		Expires: certificate.NotAfter.Unix()}, nil
}
