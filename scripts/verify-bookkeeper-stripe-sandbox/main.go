// Verify the reviewed Bookkeeper candidate against one known Stripe sandbox fee.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	bookkeeperRepo = "devantler-tech/bookkeeper"
	candidate      = "2788c9398bb19638a1d648e89015559e75e702ed"
	workflowRef    = "devantler-tech/platform/.github/workflows/verify-bookkeeper-stripe-sandbox.yaml@refs/heads/main"
	projection     = "bookkeeper-stripe-sandbox"
	keyName        = "stripe-sandbox-api-key"
	namespace      = "business-site-dev"
	since          = "2026-12-13"
	until          = "2026-12-14"
)

var (
	runIDPattern = regexp.MustCompile(`^[1-9][0-9]{0,14}$`)
	testKey      = regexp.MustCompile(`^rk_test_[A-Za-z0-9]+$`)
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err := verify(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("Bookkeeper sandbox dry run verified one eligible fee and zero drafts")
}

func verify(ctx context.Context) error {
	runID := os.Getenv("GITHUB_RUN_ID")
	kubeconfig := os.Getenv("KUBECONFIG")
	if os.Getenv("GITHUB_WORKFLOW_REF") != workflowRef || os.Getenv("GITHUB_RUN_ATTEMPT") != "1" ||
		os.Getenv("GITHUB_EVENT_NAME") != "workflow_dispatch" || os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" ||
		kubeconfig == "" || !runIDPattern.MatchString(runID) {
		return errors.New("requires the protected first-attempt sandbox workflow")
	}
	if err := verifyCandidate(ctx); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "bookkeeper-verification-")
	if err != nil {
		return errors.New("build workspace unavailable")
	}
	defer func() { _ = os.RemoveAll(dir) }()
	image := "bookkeeper-stripe-verification:" + runID
	container := "bookkeeper-stripe-verification-" + runID
	probe := container + "-probe"
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, _ = command(cleanup, "", nil, "docker", "container", "rm", "--force", container, probe)
		_, _ = command(cleanup, "", nil, "docker", "image", "rm", image)
	}()
	if err := buildImage(ctx, dir, image); err != nil {
		return err
	}
	if _, err := runScanner(ctx, nil, image, probe, true, "sync-stripe-fees", "--help"); err != nil {
		return errors.New("could not launch the sandbox scanner before credential access")
	}

	if err := verifyCandidate(ctx); err != nil {
		return err
	}
	key, err := projectedKey(ctx, kubeconfig)
	if err != nil {
		return err
	}
	defer clear(key)
	output, err := runScanner(ctx, bytes.NewReader(key), image, container, false,
		"sync-stripe-fees", "--stripe-key-file", "/dev/stdin",
		"--since", since, "--until", until,
	)
	if err != nil {
		return scannerFailure(output, err)
	}
	if err := verifySummary(output); err != nil {
		return err
	}
	return verifyCandidate(ctx)
}

// Report only fixed diagnostics. Scanner output may contain private provider details.
func scannerFailure(output []byte, runErr error) error {
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		switch exitErr.ExitCode() {
		case 125, 126, 127:
			return errors.New("could not start the sandbox scanner container")
		}
	}

	const fallback = "sandbox scanner exited unsuccessfully"
	var entry struct {
		Level, Msg, Error string
	}
	if len(output) > 1024 || json.Unmarshal(output, &entry) != nil || entry.Level != "ERROR" {
		return errors.New(fallback)
	}
	switch entry.Msg {
	case "stripe sync refused: use a restricted Stripe key for the selected mode":
		return errors.New("sandbox scanner could not use the projected test key")
	case "stripe sync stopped":
		switch entry.Error {
		case "could not read the Stripe balance ledger: HTTP 401",
			"could not read the Stripe balance ledger: HTTP 403":
			return errors.New("sandbox balance ledger request received a Stripe refusal")
		case "could not read the Stripe balance ledger: HTTP 429":
			return errors.New("sandbox balance ledger request reached the Stripe rate limit")
		case "could not read the Stripe balance ledger":
			return errors.New("sandbox scanner could not reach the Stripe balance ledger")
		case "invalid page from the Stripe balance ledger":
			return errors.New("sandbox balance ledger page from Stripe was invalid")
		case "too many stripe transactions; use a shorter reporting window":
			return errors.New("sandbox balance ledger exceeded the verifier's limit")
		}
	}
	return errors.New(fallback)
}

func verifyCandidate(ctx context.Context) error {
	var pull struct {
		State string
		Head  struct {
			SHA  string
			Repo struct {
				FullName string `json:"full_name"`
			}
		}
	}
	var commit struct {
		SHA    string
		Commit struct {
			Verification struct{ Verified bool }
		}
	}
	if githubRead(ctx, "pulls/26", &pull) != nil || pull.State != "open" ||
		pull.Head.SHA != candidate || pull.Head.Repo.FullName != bookkeeperRepo ||
		githubRead(ctx, "commits/"+candidate, &commit) != nil ||
		commit.SHA != candidate || !commit.Commit.Verification.Verified {
		return errors.New("the signed Bookkeeper candidate is no longer the current pull request head")
	}
	return nil
}

func githubRead(ctx context.Context, path string, target any) error {
	client := &http.Client{
		Timeout:       12 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/"+bookkeeperRepo+"/"+path, nil)
	if err != nil {
		return err
	}
	request.Header.Set("Cache-Control", "no-cache")
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return errors.New("GitHub source check failed")
	}
	return json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(target)
}

func buildImage(ctx context.Context, dir, image string) error {
	source := filepath.Join(dir, "source")
	build := filepath.Join(dir, "image")
	if err := os.Mkdir(source, 0o700); err != nil {
		return err
	}
	if err := os.Mkdir(build, 0o700); err != nil {
		return err
	}
	if _, err := command(ctx, source, nil, "git", "init", "--quiet", "--template="); err != nil {
		return errors.New("could not initialize the candidate checkout")
	}
	if _, err := command(ctx, source, nil, "git", "fetch", "--quiet", "--depth=1", "--no-tags",
		"https://github.com/"+bookkeeperRepo+".git", candidate); err != nil {
		return errors.New("could not fetch the pinned candidate")
	}
	head, err := command(ctx, source, nil, "git", "rev-parse", "FETCH_HEAD")
	if err != nil || strings.TrimSpace(string(head)) != candidate {
		return errors.New("fetched candidate does not match the reviewed revision")
	}
	if _, err := command(ctx, source, nil, "git", "checkout", "--quiet", "--detach", candidate); err != nil {
		return errors.New("could not check out the pinned candidate")
	}
	if _, err := command(ctx, source, nil, "go", "build", "-mod=readonly", "-trimpath",
		"-o", filepath.Join(build, "bookkeeper"), "."); err != nil {
		return errors.New("could not build the pinned Bookkeeper candidate")
	}
	ca, err := os.ReadFile("/etc/ssl/certs/ca-certificates.crt")
	if err != nil {
		return errors.New("runner CA bundle unavailable")
	}
	if err := writeScannerContext(build, ca); err != nil {
		return err
	}
	if _, err := command(ctx, "", nil, "docker", "build", "--network", "none", "--tag", image, build); err != nil {
		return errors.New("could not build the disposable scanner image")
	}
	return nil
}

func writeScannerContext(build string, ca []byte) error {
	// The production workflow has umask 077. Docker COPY preserves the
	// source modes, and the scratch image runs as a different, non-root UID.
	if err := os.Chmod(filepath.Join(build, "bookkeeper"), 0o555); err != nil {
		return errors.New("could not set the scanner executable permissions")
	}
	certificates := filepath.Join(build, "ca-certificates.crt")
	if err := os.WriteFile(certificates, ca, 0o600); err != nil {
		return errors.New("could not prepare the scanner CA bundle")
	}
	if err := os.Chmod(certificates, 0o444); err != nil {
		return errors.New("could not set the scanner CA bundle permissions")
	}
	const dockerfile = "FROM scratch\nCOPY bookkeeper /bookkeeper\n" +
		"COPY ca-certificates.crt /etc/ssl/certs/ca-certificates.crt\nENTRYPOINT [\"/bookkeeper\"]\n"
	if err := os.WriteFile(filepath.Join(build, "Dockerfile"), []byte(dockerfile), 0o600); err != nil {
		return err
	}
	return nil
}

func runScanner(ctx context.Context, stdin io.Reader, image, name string, offline bool, args ...string) ([]byte, error) {
	options := []string{"run", "--rm", "--interactive", "--name", name, "--log-driver", "none",
		"--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--user", "65532:65532"}
	if offline {
		options = append(options, "--network", "none")
	}
	options = append(options, image)
	return command(ctx, "", stdin, "docker", append(options, args...)...)
}

func command(ctx context.Context, dir string, stdin io.Reader, executable string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Dir = dir
	cmd.Stdin = stdin
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0", "GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "GOPROXY=off",
		"GOSUMDB=off", "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64",
		"GOCACHE=" + filepath.Join(os.TempDir(), "bookkeeper-sandbox-build-cache"),
	}
	return cmd.Output()
}

func projectedKey(ctx context.Context, kubeconfig string) ([]byte, error) {
	read := func(kind, name string) ([]byte, error) {
		return command(ctx, "", nil, "kubectl", "--kubeconfig", kubeconfig, "--context", "admin@prod",
			"--request-timeout", "12s", "--namespace", namespace, "get", kind, name, "--output", "json")
	}
	var external struct {
		Metadata struct {
			UID        string
			Generation int64
		}
		Status struct {
			Binding               struct{ Name string }
			Conditions            []struct{ Type, Status, Reason string }
			SyncedResourceVersion string
		}
	}
	result, err := read("externalsecrets.external-secrets.io", projection)
	if err != nil || json.Unmarshal(result, &external) != nil || external.Metadata.UID == "" ||
		external.Metadata.Generation < 1 || external.Status.Binding.Name != projection ||
		!strings.HasPrefix(external.Status.SyncedResourceVersion, strconv.FormatInt(external.Metadata.Generation, 10)+"-") {
		return nil, errors.New("expected Stripe sandbox projection is unavailable")
	}
	ready := false
	for _, status := range external.Status.Conditions {
		if status.Type == "Ready" && status.Status == "True" && status.Reason == "SecretSynced" {
			ready = true
		}
	}
	if !ready {
		return nil, errors.New("sandbox credential is waiting for synchronization")
	}
	result, err = read("secret", projection)
	defer clear(result)
	if err != nil {
		return nil, errors.New("sandbox projection cannot be read")
	}
	return decodeKey(result, external.Metadata.UID)
}

func decodeKey(data []byte, owner string) ([]byte, error) {
	var secret struct {
		Metadata struct {
			OwnerReferences []struct {
				APIVersion, Kind, Name, UID string
				Controller                  bool
			}
		}
		Data map[string][]byte
	}
	if json.Unmarshal(data, &secret) != nil {
		return nil, errors.New("sandbox projection could not be decoded")
	}
	key := secret.Data[keyName]
	references := secret.Metadata.OwnerReferences
	if len(references) != 1 || references[0].APIVersion != "external-secrets.io/v1" ||
		references[0].Kind != "ExternalSecret" || references[0].Name != projection ||
		!references[0].Controller || references[0].UID != owner || len(secret.Data) != 1 || !testKey.Match(key) {
		for _, value := range secret.Data {
			clear(value)
		}
		return nil, errors.New("sandbox projection did not match its owner and single restricted test key")
	}
	return key, nil
}

func verifySummary(output []byte) error {
	var entry struct {
		Level, Msg string
		Summary    struct{ Eligible, Deferred, Drafted, Existing *int }
	}
	if json.Unmarshal(output, &entry) != nil || entry.Level != "INFO" || entry.Msg != "stripe sync finished" ||
		entry.Summary.Eligible == nil || *entry.Summary.Eligible != 1 ||
		entry.Summary.Deferred == nil || *entry.Summary.Deferred != 0 ||
		entry.Summary.Drafted == nil || *entry.Summary.Drafted != 0 ||
		entry.Summary.Existing == nil || *entry.Summary.Existing != 0 {
		return errors.New("scanner did not verify exactly one sandbox fee with zero drafts")
	}
	return nil
}
