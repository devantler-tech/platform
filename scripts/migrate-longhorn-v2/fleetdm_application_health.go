package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"time"
)

var (
	errFleetDMApplicationHealth = errors.New("Fleet's internal service did not verify application and MySQL health")
	fleetDMForwardPort          = regexp.MustCompile("^Forwarding from 127\\.0\\.0\\.1:([1-9][0-9]{0,4}) -> 8080$")
)

func probeFleetDMApplication(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 22*time.Second)
	cmd := exec.CommandContext(ctx, "kubectl", "--context=admin@prod", "--request-timeout=12s",
		"--namespace="+fleetDMNamespace, "port-forward", "--address=127.0.0.1", "service/fleetdm-service", ":8080")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return errFleetDMApplicationHealth
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		cancel()
		return errFleetDMApplicationHealth
	}
	defer func() {
		cancel()
		_ = cmd.Wait()
	}()
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 256), 4096)
	for scanner.Scan() {
		match := fleetDMForwardPort.FindStringSubmatch(scanner.Text())
		if len(match) == 2 {
			return verifyFleetDMApplicationHTTP(ctx, "http://127.0.0.1:"+match[1])
		}
	}
	return errFleetDMApplicationHealth
}

func verifyFleetDMApplicationHTTP(ctx context.Context, address string) error {
	transport := &http.Transport{DisableCompression: true, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 7 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	for _, path := range []string{"/healthz", "/healthz?check=mysql"} {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, address+path, nil)
		if err != nil {
			return errFleetDMApplicationHealth
		}
		response, err := client.Do(request)
		if err != nil {
			return errFleetDMApplicationHealth
		}
		closeErr := response.Body.Close()
		if response.StatusCode != http.StatusOK || closeErr != nil {
			return errFleetDMApplicationHealth
		}
	}
	return nil
}
