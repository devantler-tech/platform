package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type forbiddenReader struct{}

func (forbiddenReader) Read([]byte) (int, error) { panic("disabled command read input") }

func TestDisabledCommandNeedsNoCredentialOrNetwork(t *testing.T) {
	var output bytes.Buffer
	code := command(nil, forbiddenReader{}, &output, func(string) (githubAPI, error) {
		t.Fatal("disabled publisher loaded credentials")
		return nil, errQuarantined
	})
	if code != 0 || !strings.Contains(output.String(), "disabled") {
		t.Fatal("publisher enabled by default")
	}
}
func TestInvocationAndInputErrorsNeverEchoCanaries(t *testing.T) {
	for _, args := range [][]string{{"--private-canary"}, {"--installation-id", "private-canary"}, {"--enabled", "--state-dir", "/state", "--token-file", "/missing"}} {
		var output bytes.Buffer
		code := command(args, strings.NewReader(`{"route":"private-canary"}`), &output, func(string) (githubAPI, error) {
			t.Fatal("unsafe input reached credential factory")
			return nil, errQuarantined
		})
		if code != 2 || strings.Contains(output.String(), "private-canary") {
			t.Fatal("unsafe invocation was accepted or echoed")
		}
	}
}

func TestCommandReadsObservationFromInitContainerFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "observation.json")
	payload := `{"route":"mail-drift-check","state":"firing","observedAt":"2026-10-24T20:00:00Z","complete":true}`
	if err := os.WriteFile(path, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
	pipe := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(pipe, 0600); err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(dir, "symlink")
	if err := os.Symlink(path, symlink); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		path string
		want string
	}{
		{"regular file", path, "Publisher credential is unavailable.\n"},
		{"absent file", filepath.Join(dir, "private-canary"), "invalid alert observation\n"},
		{"directory", dir, "invalid alert observation\n"},
		{"named pipe", pipe, "invalid alert observation\n"},
		{"symlink", symlink, "invalid alert observation\n"},
		{"relative file", "observation.json", "Publisher deployment facts are incomplete.\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			args := []string{"--enabled", "--state-dir", dir, "--token-file", filepath.Join(dir, "missing-token"), "--observation-file", test.path}
			var output bytes.Buffer
			code := command(args, forbiddenReader{}, &output, func(string) (githubAPI, error) {
				t.Fatal("invalid credentials reached the remote factory")
				return nil, errQuarantined
			})
			if code != 2 || output.String() != test.want {
				t.Fatalf("code=%d output=%q", code, output.String())
			}
		})
	}
}

func TestPublisherTokenCredentials(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "token")
	projected := filepath.Join(dir, "projected-token")
	if err := os.WriteFile(target, []byte(fixtureInstallationToken+"\n"), 0440); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, projected); err != nil {
		t.Fatal(err)
	}
	if token, err := loadPublisherToken(projected); err != nil || token != fixtureInstallationToken {
		t.Fatal("a Kubernetes-style projected token was refused")
	}
	for _, invalid := range []string{
		"ghp_" + strings.Repeat("x", 50),
		fixtureInstallationToken + "\nInjected: true",
		fixtureInstallationToken + "\n\n",
		"ghs_" + strings.Repeat("x", 1021),
	} {
		path := filepath.Join(t.TempDir(), "malformed")
		if err := os.WriteFile(path, []byte(invalid), 0400); err != nil {
			t.Fatal(err)
		}
		if _, err := loadPublisherToken(path); !errors.Is(err, errQuarantined) {
			t.Fatal("accepted a malformed credential")
		}
	}
	if err := os.Chmod(target, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadPublisherToken(projected); !errors.Is(err, errQuarantined) {
		t.Fatal("accepted a credential readable by other users")
	}
	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadPublisherToken(fifo); !errors.Is(err, errQuarantined) {
		t.Fatal("accepted a credential sourced from a pipe")
	}
}

// This forwarder exists only in the test binary. Production keeps its fixed
// HTTPS origin and exposes no URL override. Test requests traverse the actual
// SDK and HTTP client before reaching the local fake server.
type fixtureForwarder struct {
	target *url.URL
	base   http.RoundTripper
}

func (f fixtureForwarder) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != "api.github.com" {
		return nil, errQuarantined
	}
	clone := req.Clone(req.Context())
	clone.URL.Scheme = f.target.Scheme
	clone.URL.Host = f.target.Host
	clone.Host = f.target.Host
	clone.RequestURI = ""
	return f.base.RoundTrip(clone)
}
func processRemote(t *testing.T, address, token string) *githubRemote {
	t.Helper()
	target, err := url.Parse(address)
	if err != nil || target.Hostname() != "127.0.0.1" {
		t.Fatal("invalid fixture server")
	}
	base := &http.Transport{Proxy: nil}
	forwarder := fixtureForwarder{target: target, base: base}
	remote, err := newGitHubRemote(token, forwarder)
	if err != nil {
		t.Fatal(err)
	}
	return remote
}

func TestPublisherProcessHelper(t *testing.T) {
	if os.Getenv("ALERT_PUBLISHER_TEST_HELPER") != "1" {
		return
	}
	code := command([]string{"--enabled", "--state-dir", os.Getenv("ALERT_PUBLISHER_TEST_STATE"), "--token-file", os.Getenv("ALERT_PUBLISHER_TEST_TOKEN_FILE")}, os.Stdin, os.Stderr, func(token string) (githubAPI, error) {
		return processRemote(t, os.Getenv("ALERT_PUBLISHER_TEST_SERVER"), token), nil
	})
	os.Exit(code)
}

func TestSeparateProcessesShareOneDurableIncident(t *testing.T) {
	fake := &fakeGitHubHTTP{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clone := r.Clone(r.Context())
		clone.URL.Scheme = "https"
		clone.URL.Host = "api.github.com"
		response, err := fake.RoundTrip(clone)
		if err != nil {
			http.Error(w, "fixture unavailable", 500)
			return
		}
		defer func() {
			if err := response.Body.Close(); err != nil {
				t.Errorf("close fake response: %v", err)
			}
		}()
		for key, values := range response.Header {
			w.Header()[key] = values
		}
		w.WriteHeader(response.StatusCode)
		_, _ = io.Copy(w, response.Body)
	}))
	defer server.Close()
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "fixture.token")
	if err := os.WriteFile(tokenPath, []byte(fixtureInstallationToken), 0400); err != nil {
		t.Fatal(err)
	}
	obs, err := json.Marshal(observation{Route: "cnpg-degraded", State: "firing", ObservedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPublisherProcessHelper$")
			cmd.Env = append(os.Environ(), "ALERT_PUBLISHER_TEST_HELPER=1", "ALERT_PUBLISHER_TEST_STATE="+filepath.Join(dir, "state"), "ALERT_PUBLISHER_TEST_TOKEN_FILE="+tokenPath, "ALERT_PUBLISHER_TEST_SERVER="+server.URL)
			cmd.Stdin = bytes.NewReader(obs)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("fixture child failed: %v: %s", err, output)
			}
		}()
	}
	wg.Wait()
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.posts != 1 || len(fake.issues) != 1 || fake.unsafeRequest {
		t.Fatal("separate processes duplicated or misrouted the incident")
	}
	s, err := readJournal(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Receipts) != 1 || len(s.Pending) != 0 {
		t.Fatal("separate processes lost the delivery receipt")
	}
}
