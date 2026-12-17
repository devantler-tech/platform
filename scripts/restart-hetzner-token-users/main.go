// restart-hetzner-token-users restarts the Deployments that read the Hetzner
// Cloud token from the kube-system/hcloud Secret, so they pick up a replaced
// token. Each reads the token from an environment variable, which a container
// resolves only when it starts.
//
// Two writers set that Secret: KSail from HCLOUD_TOKEN on every deploy, and
// Flux from hcloud_token in flux-system/variables-cluster (the SOPS source).
// Both must hold HCLOUD_TOKEN before a restart, or Flux would later put the
// previous token back. The program compares them without printing either.
//
// observe reads only; restart restarts one Deployment at a time, waits for its
// rollout, proves the Secret still held HCLOUD_TOKEN and then refuses a log
// line from a token-reading container that reports an authentication failure.
package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	namespace  = "kube-system"
	secretName = "hcloud"
	secretKey  = "token"
)

// targets are the Deployments that read the token, in restart order.
var targets = []string{
	"hcloud-cloud-controller-manager",
	"hcloud-csi-controller",
	"cluster-autoscaler-hetzner-cluster-autoscaler",
}

// tokenSources are every in-cluster copy of the token that must equal HCLOUD_TOKEN.
var tokenSources = []struct{ namespace, name, key string }{
	{namespace, secretName, secretKey},
	{"flux-system", "variables-cluster", "hcloud_token"},
}

// authFailure matches a token the Hetzner API refuses or that may only read.
// The Hetzner Go client renders its error codes as "message (code[, id])".
var authFailure = regexp.MustCompile(`(?i)unauthorized|unable to authenticate|invalid (api )?token|token is invalid|\((forbidden|token_readonly)[,)]`)

// logSettle is how long a restarted pod runs before its log is read; long
// enough for each controller's first Hetzner API call.
var logSettle = 90 * time.Second

// observeWindow is how far back observe reads the token containers' logs.
const observeWindow = "1h"

// printer writes result lines and keeps the first write error, so a lost line
// fails the run instead of passing unnoticed.
type printer struct {
	w   io.Writer
	err error
}

func (p *printer) printf(format string, a ...any) {
	if p.err == nil {
		_, p.err = fmt.Fprintf(p.w, format, a...)
	}
}

// result writes the final line and reports any write that failed.
func (p *printer) result(line string) error {
	p.printf("%s\n", line)
	if p.err != nil {
		return fmt.Errorf("stage=output: %w", p.err)
	}
	return nil
}

type kubectl func(context.Context, ...string) ([]byte, error)

func native(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--request-timeout=20s"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("kubectl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return output, nil
}

type deployment struct {
	Metadata struct {
		Name       string
		Generation int64
	}
	Spec struct {
		Replicas *int32
		Selector struct {
			MatchLabels map[string]string
		}
		Template struct {
			Metadata struct {
				Annotations map[string]string
			}
			Spec struct {
				Containers []struct {
					Name string
					Env  []struct {
						Name      string
						ValueFrom *struct {
							SecretKeyRef *struct{ Name, Key string }
						}
					}
				}
			}
		}
	}
	Status struct {
		ObservedGeneration                                          int64
		Replicas, UpdatedReplicas, ReadyReplicas, AvailableReplicas int32
	}
}

// tokenContainer names the container that takes its environment from the
// token, or returns "" when none does.
func (d deployment) tokenContainer() string {
	for _, c := range d.Spec.Template.Spec.Containers {
		for _, e := range c.Env {
			if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil &&
				e.ValueFrom.SecretKeyRef.Name == secretName && e.ValueFrom.SecretKeyRef.Key == secretKey {
				return c.Name
			}
		}
	}
	return ""
}

// settled reports whether every desired replica runs the current template.
func (d deployment) settled() bool {
	want := int32(1)
	if d.Spec.Replicas != nil {
		want = *d.Spec.Replicas
	}
	return want > 0 && d.Status.ObservedGeneration >= d.Metadata.Generation &&
		d.Status.Replicas == want && d.Status.UpdatedReplicas == want &&
		d.Status.ReadyReplicas == want && d.Status.AvailableReplicas == want
}

// selector renders matchLabels as a kubectl label selector.
func (d deployment) selector() (string, error) {
	if len(d.Spec.Selector.MatchLabels) == 0 {
		return "", fmt.Errorf("%s has no matchLabels selector", d.Metadata.Name)
	}
	parts := make([]string, 0, len(d.Spec.Selector.MatchLabels))
	for k, v := range d.Spec.Selector.MatchLabels {
		parts = append(parts, k+"="+v)
	}
	sort.Strings(parts)
	return strings.Join(parts, ","), nil
}

func get(ctx context.Context, call kubectl, name string) (deployment, error) {
	var d deployment
	raw, err := call(ctx, "get", "deployment", name, "-n", namespace, "-o", "json")
	if err != nil {
		return d, err
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return d, fmt.Errorf("parse %s: %w", name, err)
	}
	if d.Metadata.Name != name {
		return d, fmt.Errorf("asked for %s, read %q", name, d.Metadata.Name)
	}
	return d, nil
}

// inQuietWindow reports whether t falls in the nightly backup and maintenance
// window, 01:30-05:45 UTC, when production operations wait.
func inQuietWindow(t time.Time) bool {
	minute := t.UTC().Hour()*60 + t.UTC().Minute()
	return minute >= 90 && minute < 345
}

// checkTokens refuses unless every in-cluster copy of the token equals want.
// Neither value is printed; only the copy's name leaves.
func checkTokens(ctx context.Context, call kubectl, want string) error {
	for _, s := range tokenSources {
		raw, err := call(ctx, "get", "secret", s.name, "-n", s.namespace, "-o", "jsonpath={.data."+s.key+"}")
		if err != nil {
			return fmt.Errorf("stage=token: read %s/%s: %w", s.namespace, s.name, err)
		}
		got, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
		if err != nil {
			return fmt.Errorf("stage=token: %s/%s %s is not base64", s.namespace, s.name, s.key)
		}
		if subtle.ConstantTimeCompare(got, []byte(want)) != 1 {
			return fmt.Errorf("stage=token: %s/%s %s is not HCLOUD_TOKEN; finish the SOPS change and its deploy first",
				s.namespace, s.name, s.key)
		}
	}
	return nil
}

// scanLogs refuses a target whose token container logs an authentication
// failure within the window the since argument selects. With requireLines, a
// target whose container wrote nothing in that window is refused as well.
func scanLogs(ctx context.Context, call kubectl, p *printer, found map[string]deployment, since string, requireLines bool) error {
	for _, name := range targets {
		selector, err := found[name].selector()
		if err != nil {
			return fmt.Errorf("stage=logs: %w", err)
		}
		container := found[name].tokenContainer()
		logs, err := call(ctx, "logs", "-n", namespace, "-l", selector, "-c", container, "--prefix", "--tail=-1", since)
		if err != nil {
			return fmt.Errorf("stage=logs %s: %w", name, err)
		}
		if requireLines && len(bytes.TrimSpace(logs)) == 0 {
			return fmt.Errorf("stage=logs %s: container %s wrote no log lines since the restart", name, container)
		}
		if match := authFailure.Find(logs); match != nil {
			return fmt.Errorf("stage=auth %s: container %s logs an authentication failure (%q)", name, container, match)
		}
		p.printf("OK %s container %s logs no authentication failure (%s)\n", name, container, since)
	}
	return nil
}

func run(ctx context.Context, call kubectl, out io.Writer, mode, want string, now func() time.Time, sleep func(time.Duration)) error {
	if mode != "observe" && mode != "restart" {
		return errors.New("expected observe or restart")
	}
	if want == "" {
		return errors.New("stage=token: HCLOUD_TOKEN is not set")
	}
	p := &printer{w: out}
	if mode == "restart" && inQuietWindow(now()) {
		return errors.New("stage=quiet-window: restart only outside 01:30-05:45 UTC")
	}
	found := map[string]deployment{}
	for _, name := range targets {
		d, err := get(ctx, call, name)
		if err != nil {
			return fmt.Errorf("stage=read %s: %w", name, err)
		}
		if d.tokenContainer() == "" {
			return fmt.Errorf("stage=identity: %s does not read %s/%s/%s", name, namespace, secretName, secretKey)
		}
		if !d.settled() {
			return fmt.Errorf("stage=precheck: %s is not fully rolled out", name)
		}
		started := d.Spec.Template.Metadata.Annotations["kubectl.kubernetes.io/restartedAt"]
		if started == "" {
			started = "never"
		}
		p.printf("OK %s reads the token; %d/%d ready; last restarted %s\n",
			name, d.Status.ReadyReplicas, d.Status.Replicas, started)
		found[name] = d
	}
	if err := checkTokens(ctx, call, want); err != nil {
		return err
	}
	p.printf("OK both in-cluster copies of the token are HCLOUD_TOKEN\n")
	if mode == "observe" {
		if err := scanLogs(ctx, call, p, found, "--since="+observeWindow, false); err != nil {
			return err
		}
		return p.result("HETZNER_TOKEN_USERS=OBSERVED")
	}
	// A minute of margin covers clock skew between this runner and the nodes;
	// lines from before the restart came from pods that held a valid token too.
	since := "--since-time=" + now().UTC().Add(-time.Minute).Format(time.RFC3339)
	for _, name := range targets {
		if inQuietWindow(now()) {
			return fmt.Errorf("stage=quiet-window: reached 01:30 UTC before restarting %s", name)
		}
		if _, err := call(ctx, "rollout", "restart", "deployment/"+name, "-n", namespace); err != nil {
			return fmt.Errorf("stage=restart %s: %w", name, err)
		}
		if _, err := call(ctx, "rollout", "status", "deployment/"+name, "-n", namespace, "--timeout=300s"); err != nil {
			return fmt.Errorf("stage=rollout %s: %w", name, err)
		}
		d, err := get(ctx, call, name)
		if err != nil {
			return fmt.Errorf("stage=read %s: %w", name, err)
		}
		if !d.settled() {
			return fmt.Errorf("stage=rollout %s: not fully rolled out after the restart", name)
		}
		p.printf("OK restarted %s; %d/%d ready\n", name, d.Status.ReadyReplicas, d.Status.Replicas)
	}
	// The new containers took the token from their node's watch-fed copy of
	// the Secret when they started. Re-check that the Secret still holds
	// HCLOUD_TOKEN; a container's environment is not readable here, so a
	// stale node copy shows up only as a refused token once the previous one
	// is deleted (the runbook's last step).
	if err := checkTokens(ctx, call, want); err != nil {
		return fmt.Errorf("%w (changed during the restart)", err)
	}
	sleep(logSettle)
	if err := scanLogs(ctx, call, p, found, since, true); err != nil {
		return err
	}
	return p.result("HETZNER_TOKEN_USERS=RESTARTED")
}

func main() {
	if len(os.Args) != 2 || !slices.Contains([]string{"observe", "restart"}, os.Args[1]) {
		_, _ = fmt.Fprintln(os.Stderr, "expected observe or restart")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()
	if err := run(ctx, native, os.Stdout, os.Args[1], os.Getenv("HCLOUD_TOKEN"), time.Now, time.Sleep); err != nil {
		_, _ = fmt.Fprintln(os.Stdout, "HETZNER_TOKEN_USERS=UNVERIFIED")
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
