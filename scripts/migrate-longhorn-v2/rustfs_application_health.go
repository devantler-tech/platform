package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
)

var (
	errRustFSReadiness = errors.New("RustFS did not report native S3 readiness")
	rustFSForwardPort  = regexp.MustCompile(`^Forwarding from 127\.0\.0\.1:([1-9][0-9]{0,4}) -> 9000$`)
)

func withRustFSPodForward(ctx context.Context, pod benchmarkResource, probe func(context.Context, string) error) error {
	if pod.Namespace != rustFSNamespace || !isolationUID.MatchString(pod.UID) || !kubeName.MatchString(pod.Name) {
		return errRustFSReadiness
	}
	ctx, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kubectl", "--context=admin@prod", "--request-timeout=12s",
		"--namespace="+rustFSNamespace, "port-forward", "--address=127.0.0.1", "pod/"+pod.Name, ":9000")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return errRustFSReadiness
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return errRustFSReadiness
	}
	defer func() {
		cancel()
		_ = cmd.Wait()
	}()
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 256), 4096)
	for scanner.Scan() {
		match := rustFSForwardPort.FindStringSubmatch(scanner.Text())
		if len(match) == 2 {
			return probe(ctx, "http://127.0.0.1:"+match[1])
		}
	}
	return errRustFSReadiness
}

func verifyRustFSReadinessHTTP(ctx context.Context, address string) error {
	transport := &http.Transport{DisableCompression: true, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 7 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address+"/health/ready", nil)
	if err != nil {
		return errRustFSReadiness
	}
	response, err := client.Do(request)
	if err != nil {
		return errRustFSReadiness
	}
	const maxReadinessBody = 16 << 10
	var state struct {
		Ready bool `json:"ready"`
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxReadinessBody+1))
	closeErr := response.Body.Close()
	if err != nil || closeErr != nil || len(body) > maxReadinessBody || response.StatusCode != http.StatusOK ||
		strictjson.Validate(body, map[string][]string{"": {"ready"}}) != nil ||
		json.Unmarshal(body, &state) != nil || !state.Ready {
		return errRustFSReadiness
	}
	return nil
}
