package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func startRcloneFixture(t *testing.T, binary, protocol, root string, args ...string) *url.URL {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	command := exec.CommandContext(ctx, binary, append([]string{"serve", protocol, root,
		"--addr=" + address, "--config=/dev/null", "--cache-dir=" + t.TempDir()}, args...)...)
	if err := command.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = command.Wait()
	})
	for retry := 0; retry < 100; retry++ {
		connection, err := net.DialTimeout("tcp", address, 10*time.Millisecond)
		if err == nil {
			_ = connection.Close()
			result, err := url.Parse("http://" + address)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("rclone fixture did not listen")
	return nil
}

func verifyFixtureReceipt(ctx context.Context, s *stateStore) (string, error) {
	receipt := *s
	receipt.object = privateReceipt
	digest, err := receipt.read(ctx, sha256.Size*2+1)
	if err != nil {
		return "", err
	}
	if len(digest) != sha256.Size*2+1 || digest[len(digest)-1] != '\n' {
		return "", errors.New("private recovery has no valid completion receipt")
	}
	candidate := *s
	candidate.object = privateCandidate
	actual, err := candidate.candidateDigest(ctx)
	if err != nil {
		return "", err
	}
	if string(digest[:len(digest)-1]) != actual {
		return "", errors.New("private recovery archive does not match its completion receipt")
	}
	return actual, nil
}

const recoveryFixtureNote = "unsaved role update"

func TestRcloneRecoveryWorker(t *testing.T) {
	mode := os.Getenv("LANE_STATE_RECOVERY_TEST_WORKER")
	if mode == "" {
		t.Skip("run by the pinned rclone integration fixture")
	}
	store, err := newStore(os.Getenv("LANE_STATE_RECOVERY_TEST_ENDPOINT"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 140*time.Second)
	defer cancel()
	switch mode {
	case "retain":
		retainErr := store.retainPrivateArchive(ctx, os.Getenv("LANE_STATE_RECOVERY_TEST_ARCHIVE"), io.Discard)
		marker := "recovery receipt verified\n"
		if os.Getenv("LANE_STATE_RECOVERY_TEST_LOST_RECEIPT_ACK") == "true" {
			if retainErr == nil || !strings.Contains(retainErr.Error(), "WebDAV returned HTTP 502") {
				t.Fatalf("the lost acknowledgement did not fail retention: %v", retainErr)
			}
			marker = "recovery acknowledgement lost\n"
		} else if retainErr != nil {
			t.Fatal(retainErr)
		}
		if _, err := os.Stdout.WriteString(marker); err != nil {
			t.Fatal(err)
		}
		// Hold this process until the parent simulates abrupt worker loss.
		_, err := io.Copy(io.Discard, os.Stdin)
		t.Fatalf("the original worker was not killed: %v", err)
	case "restore":
		if _, err := verifyFixtureReceipt(ctx, store); err != nil {
			t.Fatal(err)
		}
		archive, err := store.request(ctx, http.MethodGet, privateCandidate, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		recovered := t.TempDir()
		if err := errors.Join(restoreArchive(recovered, archive.Body), archive.Body.Close()); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(filepath.Join(recovered, "private.md")); err != nil || string(got) != recoveryFixtureNote {
			t.Fatalf("the replacement worker did not recover the role update: %v", err)
		}
	default:
		t.Fatal("invalid rclone recovery worker mode")
	}
}

func TestRclonePrivateCandidateSurvivesWorkerReplacement(t *testing.T) {
	t.Run("confirmed receipt", func(t *testing.T) {
		testRcloneWorkerReplacement(t, false)
	})
	t.Run("lost receipt acknowledgement", func(t *testing.T) {
		testRcloneWorkerReplacement(t, true)
	})
}

func testRcloneWorkerReplacement(t *testing.T, loseReceiptAck bool) {
	t.Helper()
	binary := os.Getenv("RCLONE_TEST_BINARY")
	if binary == "" {
		t.Skip("the pinned rclone fixture is available only in the integration run")
	}
	writerRoot := t.TempDir()
	for _, directory := range []string{"memory", "runs"} {
		if err := os.Mkdir(filepath.Join(writerRoot, directory), 0700); err != nil {
			t.Fatal(err)
		}
	}
	const report = "a redacted run receipt"
	if err := os.WriteFile(filepath.Join(writerRoot, "runs", "report.md"), []byte(report), 0600); err != nil {
		t.Fatal(err)
	}
	canonical := filepath.Join(writerRoot, "memory", "state.tar")
	if _, err := writeArchive(sourceFixture(t, map[string]string{"canonical.md": "committed"}), canonical); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(canonical)
	if err != nil {
		t.Fatal(err)
	}
	target := startRcloneFixture(t, binary, "webdav", writerRoot, "--user=role-fixture", "--pass=synthetic-fixture-only")
	proxy := &httputil.ReverseProxy{Rewrite: func(request *httputil.ProxyRequest) {
		request.SetURL(target)
		request.Out.SetBasicAuth("role-fixture", "synthetic-fixture-only")
	}}
	var lostReceiptAck atomic.Bool
	if loseReceiptAck {
		proxy.ModifyResponse = func(response *http.Response) error {
			if response.Request.Method == http.MethodPut && response.Request.URL.Path == privateReceipt &&
				(response.StatusCode == http.StatusCreated || response.StatusCode == http.StatusNoContent) &&
				lostReceiptAck.CompareAndSwap(false, true) {
				// WebDAV has committed the receipt before the proxy denies the acknowledgement.
				response.StatusCode = http.StatusBadGateway
			}
			return nil
		}
	}
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Basic kagent-credential-injected" {
			http.Error(w, "fixture role credential missing", http.StatusUnauthorized)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	defer gateway.Close()
	writer, err := newStore(gateway.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()

	// Represent an interrupted previous save. Its canonical lock stays held
	// while a separate recovery acquisition commits the pending archive.
	const lockBody = `<lockinfo xmlns="DAV:"><lockscope><exclusive/></lockscope><locktype><write/></locktype><owner>fixture</owner></lockinfo>`
	lockHeaders := http.Header{"Timeout": {"Infinite"}, "Content-Type": {"application/xml"}}
	r, err := writer.request(ctx, "LOCK", stateFolder, strings.NewReader(lockBody), lockHeaders)
	if err != nil {
		t.Fatal(err)
	}
	if err := closeResponse(r, http.StatusOK); err != nil {
		t.Fatal(err)
	}
	scratch := t.TempDir()
	candidate := filepath.Join(scratch, "pending.tar")
	if _, err := writeArchive(sourceFixture(t, map[string]string{"private.md": recoveryFixtureNote}), candidate); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	worker := func(mode string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, executable, "-test.run=^TestRcloneRecoveryWorker$")
		cmd.Env = append(cmd.Environ(),
			"LANE_STATE_RECOVERY_TEST_WORKER="+mode,
			"LANE_STATE_RECOVERY_TEST_ENDPOINT="+gateway.URL,
			"LANE_STATE_RECOVERY_TEST_ARCHIVE="+candidate)
		return cmd
	}
	originalWorker := worker("retain")
	expectedReceipt := "recovery receipt verified\n"
	if loseReceiptAck {
		originalWorker.Env = append(originalWorker.Env, "LANE_STATE_RECOVERY_TEST_LOST_RECEIPT_ACK=true")
		expectedReceipt = "recovery acknowledgement lost\n"
	}
	input, err := originalWorker.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := input.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			t.Errorf("close original worker input: %v", err)
		}
	}()
	output, err := originalWorker.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	originalWorker.Stderr = os.Stderr
	if err := originalWorker.Start(); err != nil {
		t.Fatal(err)
	}
	receipt, err := bufio.NewReader(output).ReadString('\n')
	killErr := originalWorker.Process.Kill()
	waitErr := originalWorker.Wait()
	if err != nil || receipt != expectedReceipt || killErr != nil || waitErr == nil {
		t.Fatalf("the original worker did not report the expected recovery outcome before being killed: %q, read %v, kill %v, wait %v", receipt, err, killErr, waitErr)
	}
	if lostReceiptAck.Load() != loseReceiptAck {
		t.Fatal("the receipt acknowledgement did not follow the expected proxy path")
	}
	if err := os.Remove(candidate); err != nil {
		t.Fatal(err)
	}
	if output, err := worker("restore").CombinedOutput(); err != nil {
		t.Fatalf("replacement worker could not reopen the retained archive: %v\n%s", err, output)
	}
	if got, err := os.ReadFile(canonical); err != nil || !bytes.Equal(got, original) {
		t.Fatalf("the canonical archive changed: %v", err)
	}
	r, err = writer.request(ctx, "LOCK", stateFolder, strings.NewReader(lockBody), lockHeaders)
	if err != nil {
		t.Fatal(err)
	}
	if err := closeResponse(r, http.StatusLocked); err != nil {
		t.Fatal(err)
	}

	readerRoot := t.TempDir()
	if err := os.Mkdir(filepath.Join(readerRoot, "runs"), 0700); err != nil {
		t.Fatal(err)
	}
	// The production reader sees only the PVC's runs/ subpath.
	if err := os.Link(filepath.Join(writerRoot, "runs", "report.md"), filepath.Join(readerRoot, "runs", "report.md")); err != nil {
		t.Fatal(err)
	}
	reader := startRcloneFixture(t, binary, "http", readerRoot, "--read-only")
	visible, err := http.Get(reader.String() + "/runs/report.md")
	if err != nil {
		t.Fatal(err)
	}
	if err := closeResponse(visible, http.StatusOK); err != nil {
		t.Fatal(err)
	}
	hidden, err := http.Get(reader.String() + privateCandidate)
	if err != nil {
		t.Fatal(err)
	}
	if err := closeResponse(hidden, http.StatusNotFound); err != nil {
		t.Fatal(err)
	}
	anonymous, err := http.Get(gateway.URL + privateCandidate)
	if err != nil {
		t.Fatal(err)
	}
	if err := closeResponse(anonymous, http.StatusUnauthorized); err != nil {
		t.Fatal(err)
	}
	corrupt, err := os.OpenFile(filepath.Join(writerRoot, "recovery", "pending.tar"), os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = corrupt.WriteAt([]byte("X"), 512)
	if err := errors.Join(err, corrupt.Close()); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyFixtureReceipt(ctx, writer); err == nil || err.Error() != "private recovery archive does not match its completion receipt" {
		t.Fatalf("changed bytes must fail receipt verification, got %v", err)
	}
}
