package actorauth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"google.golang.org/grpc/credentials"
)

// ControllerIdentityFiles names the projected ServiceDNS CA and client key pair.
type ControllerIdentityFiles struct {
	TrustBundle      string
	CredentialBundle string
}

// ProjectedControllerCredentials validates the projection and reloads it on each TLS handshake.
func ProjectedControllerCredentials(controller string, files ControllerIdentityFiles) (credentials.TransportCredentials, error) {
	host, err := PrivateControllerHost(controller)
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(files.TrustBundle) || !filepath.IsAbs(files.CredentialBundle) {
		return nil, errors.New("the projected controller trust and credential paths must be absolute")
	}
	// Substrate's ServiceDNS signer names the Service as name.namespace.svc.
	// Dialing its FQDN avoids ambiguous DNS search paths.
	serverName := host
	if strings.HasSuffix(host, ".svc.cluster.local") {
		serverName = strings.TrimSuffix(host, ".cluster.local")
	}
	transport := &projectedTLS{controller: controller, serverName: serverName, files: files}
	if _, err := transport.load(); err != nil {
		return nil, err
	}
	return transport, nil
}

// PrivateControllerHost checks the address and returns its fully qualified Service hostname.
func PrivateControllerHost(controller string) (string, error) {
	host, port, err := net.SplitHostPort(controller)
	portNumber, portErr := strconv.Atoi(port)
	if err != nil || portErr != nil || portNumber < 1 || portNumber > 65535 ||
		!strings.HasSuffix(host, ".svc.cluster.local") || strings.ContainsAny(host, "/?#@ \t\r\n") {
		return "", errors.New("expected a private controller hostname and port")
	}
	return host, nil
}

type projectedTLS struct {
	controller string
	serverName string
	files      ControllerIdentityFiles
}

func (c *projectedTLS) load() (*tls.Config, error) {
	roots, err := readServiceDNSTrust(c.files.TrustBundle)
	if err != nil {
		return nil, err
	}
	pem, err := os.ReadFile(c.files.CredentialBundle)
	if err != nil {
		return nil, errors.New("cannot read the projected controller client identity")
	}
	identity, err := tls.X509KeyPair(pem, pem)
	if err != nil {
		return nil, errors.New("the projected controller client identity is invalid")
	}
	return &tls.Config{
		RootCAs: roots, Certificates: []tls.Certificate{identity},
		ServerName: c.serverName, MinVersion: tls.VersionTLS12,
	}, nil
}

func readServiceDNSTrust(path string) (*x509.CertPool, error) {
	bundle, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("cannot read the ServiceDNS trust bundle")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(bundle) {
		return nil, errors.New("the ServiceDNS trust bundle has no CA certificate")
	}
	return roots, nil
}

func (c *projectedTLS) ClientHandshake(ctx context.Context, authority string, raw net.Conn) (net.Conn, credentials.AuthInfo, error) {
	if authority != c.serverName && authority != c.controller {
		return nil, nil, errors.New("the controller transport authority does not match the configured Service")
	}
	config, err := c.load()
	if err != nil {
		return nil, nil, err
	}
	return credentials.NewTLS(config).ClientHandshake(ctx, c.serverName, raw)
}

func (c *projectedTLS) ServerHandshake(net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return nil, nil, errors.New("controller credentials only support outgoing connections")
}

func (c *projectedTLS) Info() credentials.ProtocolInfo {
	return credentials.ProtocolInfo{SecurityProtocol: "tls"}
}

func (c *projectedTLS) Clone() credentials.TransportCredentials {
	cloned := *c
	return &cloned
}

func (c *projectedTLS) OverrideServerName(name string) error {
	if name != c.serverName {
		return errors.New("the configured controller TLS server name cannot be overridden")
	}
	return nil
}
