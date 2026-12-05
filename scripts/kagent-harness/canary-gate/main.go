package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	apiv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/api/v1"
	"google.golang.org/grpc"
)

const workloadIdentityProxy = "http://anthropic-proxy.kagent-credentials.svc.cluster.local:8080"

type serviceConfig struct {
	Controller         string    `json:"controller"`
	ControllerTrust    string    `json:"controllerTrust"`
	ControllerIdentity string    `json:"controllerIdentity"`
	SchedulerToken     string    `json:"schedulerToken"`
	AgentUID           string    `json:"agentUid"`
	RuntimeRevision    string    `json:"runtimeRevision"`
	ScheduleID         string    `json:"scheduleId"`
	ScheduleOwner      string    `json:"scheduleOwner"`
	First              time.Time `json:"first"`
	Second             time.Time `json:"second"`
	ReceiptDirectory   string    `json:"receiptDirectory"`
	TLSCert            string    `json:"tlsCert"`
	TLSKey             string    `json:"tlsKey"`
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) (runErr error) {
	if len(args) != 1 {
		return errors.New("usage: kagent-canary-gate /path/to/config.json")
	}
	cfg, err := readConfig(args[0])
	if err != nil {
		return err
	}
	receiptStore, err := os.OpenRoot(cfg.ReceiptDirectory)
	if err != nil {
		return errors.New("cannot open the configured receipt directory")
	}
	defer func() { runErr = errors.Join(runErr, receiptStore.Close()) }()
	directory, err := receiptStore.Open(".")
	if err != nil {
		return errors.New("cannot inspect the configured receipt directory")
	}
	if err := errors.Join(checkReceiptDirectory(directory), directory.Close()); err != nil {
		return err
	}

	transport, err := projectedControllerCredentials(cfg.Controller, ControllerIdentityFiles{
		TrustBundle: cfg.ControllerTrust, CredentialBundle: cfg.ControllerIdentity,
	})
	if err != nil {
		return err
	}
	if _, err := transport.load(); err != nil {
		return err
	}
	target := "passthrough:///" + cfg.Controller
	options := []grpc.DialOption{
		grpc.WithTransportCredentials(transport), grpc.WithNoProxy(), grpc.WithDisableRetry(),
	}
	actor, err := grpc.NewClient(target, options...)
	if err != nil {
		return errors.New("cannot configure Actor verification")
	}
	defer func() { runErr = errors.Join(runErr, actor.Close()) }()
	scheduler, err := grpc.NewClient(target, append(options, grpc.WithPerRPCCredentials(readerCredential{path: cfg.SchedulerToken}))...)
	if err != nil {
		return errors.New("cannot configure scheduler verification")
	}
	defer func() { runErr = errors.Join(runErr, scheduler.Close()) }()

	issuerClient := newIssuerClient(cfg.ControllerTrust)
	defer issuerClient.CloseIdleConnections()
	verify, err := newActorTokenVerifier(ctx, substrateActorIssuer, issuerClient)
	if err != nil {
		return err
	}
	binding := scheduleBinding{
		namespace: "agentic-engineer", agent: "agent-improver-claude-api",
		agentUID: cfg.AgentUID, revision: cfg.RuntimeRevision, owner: cfg.ScheduleOwner,
		scheduleID: cfg.ScheduleID, promptHash: sha256.Sum256([]byte(claudeCanaryPrompt)),
	}
	first, second := binding, binding
	first.scheduledFor, second.scheduledFor = cfg.First, cfg.Second
	service := gate{
		actors: apiv1.NewAgentIdentityServiceClient(actor), schedules: apiv1.NewScheduledRunServiceClient(scheduler),
		verifyActor: verify, bindings: []scheduleBinding{first, second},
	}
	send, err := newClaudeMessagesSender(workloadIdentityProxy)
	if err != nil {
		return err
	}
	handler, err := service.claudeCanaryHandler(receiptStore, time.Now, send)
	if err != nil {
		return err
	}

	// Reload the projected certificate on each new connection so rotation
	// does not interrupt an approved run.
	loadCertificate := func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		cert, err := tls.LoadX509KeyPair(cfg.TLSCert, cfg.TLSKey)
		if err != nil {
			return nil, errors.New("cannot load the gate's TLS identity")
		}
		return &cert, nil
	}
	if _, err := loadCertificate(nil); err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("POST /v1/messages", handler)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	server := &http.Server{
		Addr: ":8443", Handler: mux, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: loadCertificate},
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: claudeCanaryWindow + 15*time.Second, IdleTimeout: 30 * time.Second,
		MaxHeaderBytes: 64 << 10,
	}
	return serve(ctx, server)
}

func serve(ctx context.Context, server *http.Server) error {
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServeTLS("", "") }()
	select {
	case err := <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			return errors.New("the private TLS gate could not serve requests")
		}
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), claudeCanaryWindow+15*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			return errors.Join(errors.New("the private TLS gate did not drain before its deadline"), server.Close())
		}
	}
	return nil
}

func readConfig(path string) (serviceConfig, error) {
	var cfg serviceConfig
	file, err := os.Open(path)
	if err != nil {
		return cfg, errors.New("cannot open canary configuration")
	}
	// The file is read-only, so a close error cannot affect this read.
	defer func() { _ = file.Close() }()
	limited := &io.LimitedReader{R: file, N: (16 << 10) + 1}
	decoder := json.NewDecoder(limited)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF || limited.N == 0 {
		return cfg, errors.New("canary configuration must contain one known JSON record")
	}
	host, err := controllerHostname(cfg.Controller)
	digest, hexErr := hex.DecodeString(cfg.RuntimeRevision)
	if err != nil || !strings.HasSuffix(host, ".svc.cluster.local") ||
		!validExecutionID(cfg.AgentUID) || !validExecutionID(cfg.ScheduleID) ||
		hexErr != nil || len(digest) != sha256.Size || cfg.ScheduleOwner == "" {
		return cfg, errors.New("canary configuration is missing an exact private controller or execution binding")
	}
	for _, path := range []string{
		cfg.ControllerTrust, cfg.ControllerIdentity, cfg.SchedulerToken, cfg.ReceiptDirectory, cfg.TLSCert, cfg.TLSKey,
	} {
		if !filepath.IsAbs(path) {
			return cfg, errors.New("canary identity and receipt paths must be absolute")
		}
	}
	return cfg, nil
}

func controllerHostname(controller string) (string, error) {
	host, port, err := net.SplitHostPort(controller)
	portNumber, portErr := strconv.Atoi(port)
	if err != nil || portErr != nil || portNumber < 1 || portNumber > 65535 ||
		host == "" || strings.ContainsAny(host, "/?#@ \t\r\n") {
		return "", errors.New("expected a private controller hostname and port")
	}
	return host, nil
}

type readerCredential struct{ path string }

func (c readerCredential) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, err := os.Open(c.path)
	if err != nil {
		return nil, errors.New("scheduler reader credential unavailable")
	}
	const tokenLimit = 64 << 10
	content, err := io.ReadAll(io.LimitReader(file, tokenLimit+1))
	token := strings.TrimSpace(string(content))
	if errors.Join(err, file.Close()) != nil || len(content) > tokenLimit || token == "" || strings.ContainsAny(token, " \t\r\n\x00") {
		return nil, errors.New("scheduler reader credential unavailable")
	}
	return map[string]string{"authorization": "Bearer " + token}, nil
}

func (readerCredential) RequireTransportSecurity() bool { return true }
