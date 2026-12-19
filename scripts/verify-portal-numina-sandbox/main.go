// Verify the portal's Numina invoice path against the Numina SANDBOX company:
// the "invoice path" step of business-site's commerce acceptance (#1510).
//
// It runs the reviewed opt-in contract test (build tag numina_sandbox) from a
// pinned, signed commit on business-site's main branch. The test is compiled in a digest-pinned
// Go image without network access, then run in a scratch container that gets
// the projected sandbox key over standard input. Only fixed lines are printed:
// the test's output can hold provider identifiers.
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
	siteRepo    = "devantler-tech/business-site"
	candidate   = "e3d7ad9791f164b1a112d73c916c45a59103ffe9"
	goImage     = "docker.io/library/golang:1.27.5@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb"
	workflowRef = "devantler-tech/platform/.github/workflows/verify-portal-numina-sandbox.yaml@refs/heads/main"
	projection  = "portal-numina-sandbox"
	keyName     = "api-key"
	companyName = "company-id"
	namespace   = "business-site-dev"
	testName    = "TestSandboxInvoicePath"
	binary      = "numina-sandbox.test"
)

var (
	runIDPattern   = regexp.MustCompile(`^[1-9][0-9]{0,14}$`)
	companyPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	keyPattern     = regexp.MustCompile(`^[\x21-\x7e]{16,512}$`)
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 8*time.Minute)
	defer cancel()
	note, err := verify(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("Numina sandbox invoice path verified: contact, idempotent invoice, booking, exact total, unpaid not settled")
	fmt.Println(note)
}

func verify(ctx context.Context) (string, error) {
	runID := os.Getenv("GITHUB_RUN_ID")
	kubeconfig := os.Getenv("KUBECONFIG")
	if os.Getenv("GITHUB_WORKFLOW_REF") != workflowRef || os.Getenv("GITHUB_RUN_ATTEMPT") != "1" ||
		os.Getenv("GITHUB_EVENT_NAME") != "workflow_dispatch" || os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" ||
		kubeconfig == "" || !runIDPattern.MatchString(runID) {
		return "", errors.New("requires the protected first-attempt sandbox workflow")
	}
	if err := verifyCandidate(ctx); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "numina-sandbox-verification-")
	if err != nil {
		return "", errors.New("build workspace unavailable")
	}
	defer func() { _ = os.RemoveAll(dir) }()
	image := "numina-sandbox-verification:" + runID
	container := "numina-sandbox-verification-" + runID
	probe := container + "-probe"
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, _ = command(cleanup, "", nil, "docker", "container", "rm", "--force", container, probe)
		_, _ = command(cleanup, "", nil, "docker", "image", "rm", image)
	}()
	if err := buildImage(ctx, dir, image); err != nil {
		return "", err
	}
	listed, err := runTest(ctx, nil, image, probe, true, nil, "-test.list", "^"+testName+"$")
	if err != nil || strings.TrimSpace(string(listed)) != testName {
		return "", errors.New("could not launch the sandbox contract test before credential access")
	}

	if err := verifyCandidate(ctx); err != nil {
		return "", err
	}
	key, company, err := projectedKey(ctx, kubeconfig)
	if err != nil {
		return "", err
	}
	defer clear(key)
	env := []string{
		"NUMINA_SANDBOX_CONFIRM=sandbox",
		"NUMINA_SANDBOX_KEY_FILE=/dev/stdin",
		"NUMINA_SANDBOX_COMPANY_ID=" + company,
		// The production settings (external-secret-runtime.yaml): sales
		// account 1010 and U25, Danish sales VAT at 25 %. 1000 is a heading.
		"NUMINA_SANDBOX_SALES_ACCOUNT=1010",
		"NUMINA_SANDBOX_VAT_CODE=U25",
		"NUMINA_SANDBOX_VAT_PERCENT=25",
	}
	output, err := runTest(ctx, bytes.NewReader(key), image, container, false, env,
		"-test.run", "^"+testName+"$", "-test.v", "-test.count=1")
	defer clear(output)
	if err != nil {
		return "", testFailure(output, err)
	}
	note, err := verifyOutput(output)
	if err != nil {
		return "", err
	}
	return note, verifyCandidate(ctx)
}

// testFailure reports only fixed diagnostics, matched on the contract test's
// own fixed messages. The output itself may hold provider identifiers.
func testFailure(output []byte, runErr error) error {
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		switch exitErr.ExitCode() {
		case 125, 126, 127:
			return errors.New("could not start the sandbox contract test container")
		}
	}
	text := string(output)
	for _, known := range []struct{ marker, message string }{
		{"does not belong to NUMINA_SANDBOX_COMPANY_ID", "the projected key does not belong to the configured sandbox company"},
		{"the key lacks scope", "the projected key lacks an invoice or contact scope"},
		{"created a second invoice", "an idempotent retry created a second sandbox invoice"},
		{"does not reconcile", "the booked sandbox invoice did not reconcile"},
		{"reads as settled", "an unpaid sandbox invoice read as settled"},
		{"has no settlement breakdown", "the booked sandbox invoice has no settlement breakdown"},
		{"settlement breakdown is not zero", "an unpaid sandbox invoice's settlement breakdown was not zero and readable"},
		{"booking again changed the invoice number", "booking twice changed the sandbox invoice number"},
		{"missing from its contact's list", "the booked sandbox invoice was missing from its contact's list"},
	} {
		if strings.Contains(text, known.marker) {
			return errors.New(known.message)
		}
	}
	return errors.New("the sandbox contract test failed")
}

func verifyOutput(output []byte) (string, error) {
	text := string(output)
	if !strings.Contains(text, "--- PASS: "+testName) || !strings.Contains(text, "PASS invoice path") ||
		strings.Contains(text, "--- FAIL") {
		return "", errors.New("the sandbox contract test did not report a pass")
	}
	switch {
	case strings.Contains(text, "send: refused with 403"):
		return "Invoice mail: the sandbox refused to send (403), as documented; mail receipt stays a live gate", nil
	case strings.Contains(text, "send: accepted by the sandbox"):
		return "Invoice mail: the sandbox accepted the send request", nil
	}
	return "", errors.New("the sandbox contract test did not record the send outcome")
}

func verifyCandidate(ctx context.Context) error {
	var commit struct {
		SHA    string
		Commit struct {
			Verification struct{ Verified bool }
		}
	}
	var compare struct {
		Status string
		Base   struct {
			SHA string `json:"sha"`
		} `json:"merge_base_commit"`
	}
	if githubRead(ctx, "commits/"+candidate, &commit) != nil ||
		commit.SHA != candidate || !commit.Commit.Verification.Verified ||
		githubRead(ctx, "compare/"+candidate+"...main", &compare) != nil ||
		compare.Base.SHA != candidate || (compare.Status != "ahead" && compare.Status != "identical") {
		return errors.New("the pinned business-site commit is not a signed commit on main")
	}
	return nil
}

func githubRead(ctx context.Context, path string, target any) error {
	client := &http.Client{
		Timeout:       12 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/"+siteRepo+"/"+path, nil)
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
		"https://github.com/"+siteRepo+".git", candidate); err != nil {
		return errors.New("could not fetch the pinned candidate")
	}
	head, err := command(ctx, source, nil, "git", "rev-parse", "FETCH_HEAD")
	if err != nil || strings.TrimSpace(string(head)) != candidate {
		return errors.New("fetched candidate does not match the reviewed revision")
	}
	if _, err := command(ctx, source, nil, "git", "checkout", "--quiet", "--detach", candidate); err != nil {
		return errors.New("could not check out the pinned candidate")
	}
	// The module needs a newer Go than this repository's toolchain, so the
	// test binary is compiled in the pinned Go image. The package uses only the
	// standard library, so the build has no network and no module proxy.
	user := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	if _, err := command(ctx, "", nil, "docker", "run", "--rm", "--network", "none", "--user", user,
		"--volume", source+":/src:ro", "--volume", build+":/out", "--workdir", "/src/server",
		"--env", "HOME=/tmp", "--env", "GOPATH=/tmp/gopath", "--env", "GOCACHE=/tmp/gocache",
		"--env", "GOTOOLCHAIN=local", "--env", "GOPROXY=off", "--env", "GOFLAGS=-mod=readonly",
		"--env", "GOSUMDB=off", "--env", "CGO_ENABLED=0", "--env", "GOOS=linux", "--env", "GOARCH=amd64",
		goImage, "go", "test", "-c", "-tags", "numina_sandbox", "-trimpath",
		"-o", "/out/"+binary, "./internal/numina"); err != nil {
		return errors.New("could not build the pinned sandbox contract test")
	}
	ca, err := os.ReadFile("/etc/ssl/certs/ca-certificates.crt")
	if err != nil {
		return errors.New("runner CA bundle unavailable")
	}
	if err := writeTestContext(build, ca); err != nil {
		return err
	}
	if _, err := command(ctx, "", nil, "docker", "build", "--network", "none", "--tag", image, build); err != nil {
		return errors.New("could not build the disposable test image")
	}
	return nil
}

func writeTestContext(build string, ca []byte) error {
	// The production workflow has umask 077. Docker COPY preserves the
	// source modes, and the scratch image runs as a different, non-root UID.
	if err := os.Chmod(filepath.Join(build, binary), 0o555); err != nil {
		return errors.New("could not set the test executable permissions")
	}
	certificates := filepath.Join(build, "ca-certificates.crt")
	if err := os.WriteFile(certificates, ca, 0o600); err != nil {
		return errors.New("could not prepare the test CA bundle")
	}
	if err := os.Chmod(certificates, 0o444); err != nil {
		return errors.New("could not set the test CA bundle permissions")
	}
	dockerfile := "FROM scratch\nCOPY " + binary + " /" + binary + "\n" +
		"COPY ca-certificates.crt /etc/ssl/certs/ca-certificates.crt\nENTRYPOINT [\"/" + binary + "\"]\n"
	return os.WriteFile(filepath.Join(build, "Dockerfile"), []byte(dockerfile), 0o600)
}

func runTest(ctx context.Context, stdin io.Reader, image, name string, offline bool, env []string, args ...string) ([]byte, error) {
	options := []string{"run", "--rm", "--interactive", "--name", name, "--log-driver", "none",
		"--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--user", "65532:65532"}
	if offline {
		options = append(options, "--network", "none")
	}
	for _, value := range env {
		options = append(options, "--env", value)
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
		"GIT_TERMINAL_PROMPT=0",
	}
	return cmd.Output()
}

func projectedKey(ctx context.Context, kubeconfig string) ([]byte, string, error) {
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
		return nil, "", errors.New("expected Numina sandbox projection is unavailable")
	}
	ready := false
	for _, status := range external.Status.Conditions {
		if status.Type == "Ready" && status.Status == "True" && status.Reason == "SecretSynced" {
			ready = true
		}
	}
	if !ready {
		return nil, "", errors.New("sandbox credential is waiting for synchronization")
	}
	result, err = read("secret", projection)
	defer clear(result)
	if err != nil {
		return nil, "", errors.New("sandbox projection cannot be read")
	}
	return decodeKey(result, external.Metadata.UID)
}

func decodeKey(data []byte, owner string) ([]byte, string, error) {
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
		return nil, "", errors.New("sandbox projection could not be decoded")
	}
	key := secret.Data[keyName]
	company := string(secret.Data[companyName])
	references := secret.Metadata.OwnerReferences
	if len(references) != 1 || references[0].APIVersion != "external-secrets.io/v1" ||
		references[0].Kind != "ExternalSecret" || references[0].Name != projection ||
		!references[0].Controller || references[0].UID != owner || len(secret.Data) != 2 || !keyPattern.Match(key) || !companyPattern.MatchString(company) {
		for _, value := range secret.Data {
			clear(value)
		}
		return nil, "", errors.New("sandbox projection did not match its owner, API key and sandbox company ID")
	}
	return key, company, nil
}
