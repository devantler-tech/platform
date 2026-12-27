package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

type command func(context.Context, []byte, string, ...string) ([]byte, error)

// errConflict reports an API 409, the one failure a caller may retry with fresh state.
var errConflict = errors.New("external command refused: the resource changed")

type commandOutput struct {
	buffer   bytes.Buffer
	limit    int
	overflow bool
}

func (b *commandOutput) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.buffer.Len() {
		b.overflow = true
		return 0, errors.New("external command output exceeded its bound")
	}
	return b.buffer.Write(p)
}

func commandContextActive(ctx context.Context) bool {
	if ctx == nil || ctx.Err() != nil {
		return false
	}
	deadline, bounded := ctx.Deadline()
	return !bounded || time.Now().Before(deadline)
}

func execute(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
	return executeReader(ctx, bytes.NewReader(input), program, args...)
}

func executeReader(ctx context.Context, input io.Reader, program string, args ...string) ([]byte, error) {
	if !commandContextActive(ctx) {
		return nil, errors.New("external command context is inactive")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Stdin = input
	// Host configuration and provider replies never enter public workflow logs:
	// stderr is only classified, never returned or printed. Either output bound,
	// cancellation or an incomplete pipe rejects all output, including conflicts.
	stdout, stderr := &commandOutput{limit: 16 << 20}, &commandOutput{limit: 64 << 10}
	outReader, outWriter, err := os.Pipe()
	if err != nil {
		return nil, errors.New("external command response pipe could not be opened")
	}
	defer func() { _ = outReader.Close() }()
	defer func() { _ = outWriter.Close() }()
	errReader, errWriter, err := os.Pipe()
	if err != nil {
		return nil, errors.New("external command response pipe could not be opened")
	}
	defer func() { _ = errReader.Close() }()
	defer func() { _ = errWriter.Close() }()
	// Own both pipes: Cmd.Wait can mask its forced-close ErrWaitDelay with an
	// ExitError, which cannot establish a complete API conflict response.
	cmd.Stdout, cmd.Stderr, cmd.WaitDelay = outWriter, errWriter, 2*time.Second
	if cmd.Start() != nil {
		return nil, errors.New("external command could not start")
	}
	_ = outWriter.Close()
	_ = errWriter.Close()
	drained := make(chan error, 2)
	for _, stream := range []struct {
		reader *os.File
		output *commandOutput
	}{{outReader, stdout}, {errReader, stderr}} {
		go func() {
			_, copyErr := io.Copy(stream.output, stream.reader)
			if copyErr != nil {
				cancel()
			}
			drained <- copyErr
		}()
	}
	err = cmd.Wait()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	incomplete := false
	for remaining := 2; remaining > 0; {
		select {
		case copyErr := <-drained:
			remaining--
			incomplete = incomplete || copyErr != nil
		case <-ctx.Done():
			incomplete = true
			_ = outReader.Close()
			_ = errReader.Close()
			for ; remaining > 0; remaining-- {
				<-drained
			}
		case <-timer.C:
			incomplete = true
			_ = outReader.Close()
			_ = errReader.Close()
			for ; remaining > 0; remaining-- {
				<-drained
			}
		}
	}
	if incomplete || !commandContextActive(ctx) || stdout.overflow || stderr.overflow {
		return nil, errors.New("external command did not return a complete bounded response")
	}
	if err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) && exitError.ExitCode() == 1 && strings.Contains(stderr.buffer.String(), "Error from server (Conflict)") {
			return nil, errConflict
		}
		return nil, errors.New("external command failed")
	}
	return stdout.buffer.Bytes(), nil
}

type client struct {
	run                  command
	context              string
	inventoryPools       map[string]migrationPool
	inventoryPreparation *journal
	// inventoryAssignment resolves temporary selections by a recorded member
	// replacement instead of by sorted name.
	inventoryAssignment  map[string]string
	cnpgStreamingCutover cnpgSource
	// Only the scheduling operation may inspect its exact provisional disk as enabled.
	attachedSchedulingProbe attachedSchedulingProbe
	nativeSeed              bool
	readProviderVolume      func(context.Context, string) (object, error)
	// reader replaces the native Talos connection in tests.
	reader inventoryReaderFactory
}

var kubeName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)
var kubeNamespace = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

func safeKubeRequest(kind, namespace, name string, list bool) error {
	validNamespace := namespace == "" || list && namespace == "*" || kubeNamespace.MatchString(namespace)
	if len(kind) > 253 || !kubeName.MatchString(kind) || len(namespace) > 63 || !validNamespace || (!list && (len(name) > 253 || !kubeName.MatchString(name))) {
		return errors.New("resource identity cannot select an option, path or another request scope")
	}
	return nil
}

func (c client) kubectl(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	return c.run(ctx, input, "kubectl", append([]string{"--context=" + c.context, "--request-timeout=20s"}, args...)...)
}

func namespaceArgs(namespace string) []string {
	if namespace == "*" {
		return []string{"--all-namespaces"}
	}
	if namespace != "" {
		return []string{"--namespace=" + namespace}
	}
	return nil
}

func (c client) list(ctx context.Context, kind, namespace string) ([]object, error) {
	if err := safeKubeRequest(kind, namespace, "", true); err != nil {
		return nil, err
	}
	args := append([]string{"get", kind, "--output=json"}, namespaceArgs(namespace)...)
	b, err := c.kubectl(ctx, nil, args...)
	if err != nil {
		return nil, err
	}
	return decodeList(b)
}

func (c client) get(ctx context.Context, kind, namespace, name string, optional bool) (object, error) {
	if err := safeKubeRequest(kind, namespace, name, false); err != nil {
		return nil, err
	}
	args := append([]string{"get", kind, name, "--output=json"}, namespaceArgs(namespace)...)
	if optional {
		args = append(args, "--ignore-not-found")
	}
	b, err := c.kubectl(ctx, nil, args...)
	if err != nil {
		return nil, err
	}
	if optional && len(bytes.TrimSpace(b)) == 0 {
		return nil, nil
	}
	var o object
	if json.Unmarshal(b, &o) != nil || text(o, "metadata", "uid") == "" || text(o, "metadata", "resourceVersion") == "" {
		return nil, errors.New("resource identity is incomplete")
	}
	return o, nil
}

func (c client) snapshot(ctx context.Context) (inventory, error) {
	s := inventory{}
	for _, query := range []struct {
		kind, namespace string
		result          *[]object
	}{
		{"nodes", "", &s.nodes},
		{"nodes.longhorn.io", "longhorn-system", &s.storageNodes},
		{"volumes.longhorn.io", "longhorn-system", &s.volumes},
		{"replicas.longhorn.io", "longhorn-system", &s.replicas},
		{"engines.longhorn.io", "longhorn-system", &s.engines},
		{"orphans.longhorn.io", "longhorn-system", &s.orphans},
		{"pods", "*", &s.pods},
	} {
		objects, err := c.list(ctx, query.kind, query.namespace)
		if err != nil {
			return inventory{}, err
		}
		*query.result = objects
	}
	return s, nil
}

func identityTests(o object) []object {
	return []object{
		{"op": "test", "path": "/metadata/uid", "value": text(o, "metadata", "uid")},
		{"op": "test", "path": "/metadata/resourceVersion", "value": text(o, "metadata", "resourceVersion")},
	}
}

func (c client) patch(ctx context.Context, kind, namespace string, o object, changes ...object) error {
	if text(o, "metadata", "uid") == "" || text(o, "metadata", "resourceVersion") == "" {
		return errors.New("refusing mutation without resource identity")
	}
	b, err := json.Marshal(append(identityTests(o), changes...))
	if err != nil {
		return err
	}
	args := append([]string{"patch", kind, text(o, "metadata", "name"), "--type=json", "--patch-file=/dev/stdin", "--field-manager=platform-longhorn-v2-migration", "--output=name"}, namespaceArgs(namespace)...)
	_, err = c.kubectl(ctx, b, args...)
	return err
}

func sourceCurrent(ctx context.Context, run command, sha string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	b, err := run(ctx, nil, "git", "ls-remote", "--exit-code", "https://github.com/devantler-tech/platform.git", "refs/heads/main")
	if err != nil || strings.TrimSpace(string(b)) != sha+"\trefs/heads/main" {
		return errors.New("the reviewed source is no longer current main")
	}
	return nil
}

func (c client) talosVolume(ctx context.Context, address, name string) (object, error) {
	return c.talosResource(ctx, address, "volumestatus", name)
}

func (c client) verifyHost(ctx context.Context, address string, n object) error {
	host, err := c.talosResource(ctx, address, "systeminformation", "systeminformation")
	if err != nil || text(host, "metadata", "namespace") != "hardware" || text(host, "spec", "uuid") == "" ||
		!strings.EqualFold(text(host, "spec", "uuid"), text(n, "status", "nodeInfo", "systemUUID")) {
		return errors.New("host endpoint does not match the observed Kubernetes worker hardware")
	}
	return nil
}

func (c client) talosResource(ctx context.Context, address, kind, name string) (object, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	b, err := c.run(ctx, nil, "talosctl", "--nodes="+address, "get", kind, name, "--output=json")
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(b))
	var o object
	if decoder.Decode(&o) != nil || text(o, "metadata", "id") != name {
		return nil, errors.New("talos resource identity is incomplete")
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		return nil, errors.New("talos resource response is not singular")
	}
	return o, nil
}
