package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"github.com/devantler-tech/platform/kagent-runtime-services/internal/actorauth"
	"github.com/google/uuid"
	apiv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/api/v1"
	"google.golang.org/grpc"
)

type serviceConfig struct {
	Controller         string              `json:"controller"`
	ControllerTrust    string              `json:"controllerTrust"`
	ControllerIdentity string              `json:"controllerIdentity"`
	MemoryDirectory    string              `json:"memoryDirectory"`
	TLSCert            string              `json:"tlsCert"`
	TLSKey             string              `json:"tlsKey"`
	Agents             []actorauth.Binding `json:"agents"`

	// Enable only where the service can reach the private Coroot metrics store.
	EnableControlPlaneMetrics bool `json:"enableControlPlaneMetrics"`
}

var kubernetesName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) (runErr error) {
	if len(args) != 1 {
		return errors.New("usage: kagent-portfolio-memory /path/to/config.json")
	}
	cfg, err := readConfig(args[0])
	if err != nil {
		return err
	}
	store, err := openMemoryDirectory(cfg.MemoryDirectory)
	if err != nil {
		return err
	}
	defer func() { runErr = errors.Join(runErr, store.Close()) }()
	transport, err := actorauth.ProjectedControllerCredentials(cfg.Controller, actorauth.ControllerIdentityFiles{
		TrustBundle: cfg.ControllerTrust, CredentialBundle: cfg.ControllerIdentity,
	})
	if err != nil {
		return err
	}
	connection, err := grpc.NewClient("passthrough:///"+cfg.Controller,
		grpc.WithTransportCredentials(transport), grpc.WithNoProxy(), grpc.WithDisableRetry())
	if err != nil {
		return errors.New("cannot configure Actor verification")
	}
	defer func() { runErr = errors.Join(runErr, connection.Close()) }()
	client := actorauth.NewIssuerClient(cfg.ControllerTrust)
	defer client.CloseIdleConnections()
	verify, err := actorauth.NewVerifier(ctx, actorauth.SubstrateIssuer, portfolioMemoryAudience, client)
	if err != nil {
		return err
	}
	audit := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	var metrics *controlPlaneMetrics
	if cfg.EnableControlPlaneMetrics {
		metrics = newControlPlaneMetrics()
		defer metrics.client.CloseIdleConnections()
	}
	handler, err := newPortfolioMemoryTool(apiv1.NewAgentIdentityServiceClient(connection), verify, cfg.Agents, store, audit, metrics)
	if err != nil {
		return err
	}
	loadCertificate := func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		cert, err := tls.LoadX509KeyPair(cfg.TLSCert, cfg.TLSKey)
		if err != nil {
			return nil, errors.New("cannot load the shared memory TLS identity")
		}
		return &cert, nil
	}
	if _, err := loadCertificate(nil); err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", handler)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	server := &http.Server{
		Addr: ":8443", Handler: mux,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: loadCertificate},
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 12 * time.Second,
		WriteTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 64 << 10,
	}
	return serve(ctx, server)
}

func serve(ctx context.Context, server *http.Server) error {
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServeTLS("", "") }()
	select {
	case err := <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			return errors.New("shared memory could not serve requests")
		}
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			return errors.Join(errors.New("shared memory did not drain before its deadline"), server.Close())
		}
	}
	return nil
}

func readConfig(path string) (serviceConfig, error) {
	var cfg serviceConfig
	file, err := os.Open(path)
	if err != nil {
		return cfg, errors.New("cannot open the shared memory configuration")
	}
	defer func() { _ = file.Close() }()
	limited := &io.LimitedReader{R: file, N: (16 << 10) + 1}
	decoder := json.NewDecoder(limited)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF || limited.N == 0 {
		return cfg, errors.New("shared memory configuration must contain one known JSON record")
	}
	if _, err := actorauth.PrivateControllerHost(cfg.Controller); err != nil {
		return cfg, err
	}
	for _, path := range []string{cfg.ControllerTrust, cfg.ControllerIdentity, cfg.MemoryDirectory, cfg.TLSCert, cfg.TLSKey} {
		if !filepath.IsAbs(path) {
			return cfg, errors.New("shared memory identity and storage paths must be absolute")
		}
	}
	if len(cfg.Agents) == 0 {
		return cfg, errors.New("shared memory needs explicit Agent bindings")
	}
	names := make(map[string]bool, len(cfg.Agents))
	uids := make(map[string]bool, len(cfg.Agents))
	for _, agent := range cfg.Agents {
		name := agent.Namespace + "/" + agent.Agent
		id, err := uuid.Parse(agent.UID)
		if !kubernetesName.MatchString(agent.Namespace) || len(agent.Namespace) > 63 ||
			!kubernetesName.MatchString(agent.Agent) || len(agent.Agent) > 63 ||
			err != nil || id == uuid.Nil || id.String() != agent.UID ||
			names[name] || uids[agent.UID] {
			return cfg, errors.New("shared memory needs distinct Agent names and exact UIDs")
		}
		names[name], uids[agent.UID] = true, true
	}
	return cfg, nil
}
