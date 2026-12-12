// Bounded production observations for mail sign-in and configuration drift.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"syscall"
	"time"
)

const maxOutput = 16384
const maxAPIOutput = 1048576
const maxAccessOutput = 65536

type metadata struct{ Name, Namespace, UID string }

type container struct {
	Name, Image   string
	Command, Args []string
	Env, EnvFrom  []json.RawMessage
}

type pod struct {
	Metadata metadata
	Spec     struct {
		NodeName              string
		ShareProcessNamespace bool
		Containers            []container
		InitContainers        []container
	}
	Status struct{ ContainerStatuses []containerStatus }
}

type containerStatus struct {
	Name, ContainerID, ImageID string
	RestartCount               int
	Ready                      bool
	State                      struct{ Running *struct{ StartedAt string } }
}

type binding struct {
	UID, Node, ContainerID, ImageID, StartedAt string
	Restarts                                   int
}

type executor func(context.Context, ...string) ([]byte, error)
type inputExecutor func(context.Context, []byte, ...string) ([]byte, error)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
var digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var nodeName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)

func statusFor(p pod, name string) (containerStatus, bool) {
	var result containerStatus
	found := false
	for _, status := range p.Status.ContainerStatuses {
		if status.Name == name {
			if found {
				return containerStatus{}, false
			}
			result, found = status, true
		}
	}
	return result, found
}

func request(ctx context.Context, run executor, args ...string) ([]byte, error) {
	return run(ctx, append([]string{"--context", "admin@prod", "--request-timeout=10s"}, args...)...)
}

type boundedBuffer struct {
	bytes.Buffer
	limit int
}

// Write refuses an oversized response rather than returning truncated evidence.
func (b *boundedBuffer) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.Len() {
		return 0, errors.New("output bound")
	}
	return b.Buffer.Write(p)
}

// execute captures bounded stdout and suppresses all native error payloads.
func execute(ctx context.Context, args ...string) ([]byte, error) {
	return executeInput(ctx, nil, args...)
}

// executeInput keeps credential-bearing stdin out of arguments, files and output.
func executeInput(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	cmd.Stdin = bytes.NewReader(input)
	limit := maxAPIOutput
	if len(args) > 3 && args[3] == "exec" {
		limit = maxOutput
		if input != nil {
			limit = maxAccessOutput
		}
	}
	out := &boundedBuffer{limit: limit}
	cmd.Stdout = out
	cmd.Stderr = io.Discard
	cmd.WaitDelay = 3 * time.Second
	if e := cmd.Run(); e != nil {
		return nil, errors.New("client failed")
	}
	return out.Bytes(), nil
}

// wait observes a backoff interval without retrying a failed exec or API request.
func wait(ctx context.Context) error {
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// main gives the entire observation a finite five-minute lifetime.
func main() {
	if len(os.Args) == 2 && os.Args[1] == driftOperation {
		parent, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
		writer := []byte(os.Getenv(driftWriterEnv))
		_ = os.Unsetenv(driftWriterEnv)
		code := runDriftEntry(ctx, os.Getenv, writer, execute, executeInput, wait, time.Now, os.Stdout)
		cancel()
		stop()
		os.Exit(code)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	code := runOIDCEntry(ctx, os.Getenv, execute, os.Stdout)
	cancel()
	os.Exit(code)
}
