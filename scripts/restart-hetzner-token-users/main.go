// restart-hetzner-token-users restarts the Deployments that read the Hetzner
// Cloud token from the kube-system/hcloud Secret, so they pick up a replaced
// token. Each reads the token from an environment variable, which a container
// resolves only when it starts. Run it after both writers of that Secret (KSail
// from HCLOUD_TOKEN, Flux from the SOPS source) carry the new token, and before
// the previous token is deleted.
//
// observe reads only; restart restarts one Deployment at a time, waits for its
// rollout and then refuses a pod log that reports an authentication failure.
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

// authFailure matches the Hetzner API's answer to a token it does not accept.
var authFailure = regexp.MustCompile(`(?i)unauthorized|unable to authenticate|invalid (api )?token|token is invalid`)

// logSettle is how long a restarted pod runs before its log is read; long
// enough for each controller's first Hetzner API call.
var logSettle = 90 * time.Second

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

// readsToken reports whether a container takes its environment from the token.
func (d deployment) readsToken() bool {
	for _, c := range d.Spec.Template.Spec.Containers {
		for _, e := range c.Env {
			if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil &&
				e.ValueFrom.SecretKeyRef.Name == secretName && e.ValueFrom.SecretKeyRef.Key == secretKey {
				return true
			}
		}
	}
	return false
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

// tokenMatches reports whether the in-cluster Secret holds the same token as
// HCLOUD_TOKEN. Neither value is printed; only the comparison leaves.
func tokenMatches(ctx context.Context, call kubectl, want string) (bool, error) {
	raw, err := call(ctx, "get", "secret", secretName, "-n", namespace, "-o", "jsonpath={.data."+secretKey+"}")
	if err != nil {
		return false, err
	}
	got, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		return false, errors.New("the Secret token is not base64")
	}
	return subtle.ConstantTimeCompare(got, []byte(want)) == 1, nil
}

// scanLogs refuses a target whose current pods log an authentication failure.
func scanLogs(ctx context.Context, call kubectl, out io.Writer, found map[string]deployment) error {
	for _, name := range targets {
		selector, err := found[name].selector()
		if err != nil {
			return fmt.Errorf("stage=logs: %w", err)
		}
		// Every line the current pods have written since they started.
		logs, err := call(ctx, "logs", "-n", namespace, "-l", selector, "--all-containers", "--prefix", "--tail=-1")
		if err != nil {
			return fmt.Errorf("stage=logs %s: %w", name, err)
		}
		if len(bytes.TrimSpace(logs)) == 0 {
			return fmt.Errorf("stage=logs %s: the current pods have written no log lines", name)
		}
		if match := authFailure.Find(logs); match != nil {
			return fmt.Errorf("stage=auth %s: a pod log reports an authentication failure (%q)", name, match)
		}
		fmt.Fprintf(out, "OK %s logs report no authentication failure\n", name)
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
	if mode == "restart" && inQuietWindow(now()) {
		return errors.New("stage=quiet-window: restart only outside 01:30-05:45 UTC")
	}
	found := map[string]deployment{}
	for _, name := range targets {
		d, err := get(ctx, call, name)
		if err != nil {
			return fmt.Errorf("stage=read %s: %w", name, err)
		}
		if !d.readsToken() {
			return fmt.Errorf("stage=identity: %s does not read %s/%s/%s", name, namespace, secretName, secretKey)
		}
		if !d.settled() {
			return fmt.Errorf("stage=precheck: %s is not fully rolled out", name)
		}
		started := d.Spec.Template.Metadata.Annotations["kubectl.kubernetes.io/restartedAt"]
		if started == "" {
			started = "never"
		}
		fmt.Fprintf(out, "OK %s reads the token; %d/%d ready; last restarted %s\n",
			name, d.Status.ReadyReplicas, d.Status.Replicas, started)
		found[name] = d
	}
	match, err := tokenMatches(ctx, call, want)
	if err != nil {
		return fmt.Errorf("stage=token: %w", err)
	}
	if !match {
		return errors.New("stage=token: the in-cluster token is not HCLOUD_TOKEN; finish the SOPS change and its deploy first")
	}
	fmt.Fprintln(out, "OK the in-cluster token is HCLOUD_TOKEN")
	if mode == "observe" {
		if err := scanLogs(ctx, call, out, found); err != nil {
			return err
		}
		fmt.Fprintln(out, "HETZNER_TOKEN_USERS=OBSERVED")
		return nil
	}
	for _, name := range targets {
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
		fmt.Fprintf(out, "OK restarted %s; %d/%d ready\n", name, d.Status.ReadyReplicas, d.Status.Replicas)
	}
	// The restart read the Secret at pod start; prove it still held HCLOUD_TOKEN.
	if match, err := tokenMatches(ctx, call, want); err != nil || !match {
		return errors.New("stage=token: the in-cluster token changed during the restart")
	}
	sleep(logSettle)
	if err := scanLogs(ctx, call, out, found); err != nil {
		return err
	}
	fmt.Fprintln(out, "HETZNER_TOKEN_USERS=RESTARTED")
	return nil
}

func main() {
	if len(os.Args) != 2 || !slices.Contains([]string{"observe", "restart"}, os.Args[1]) {
		fmt.Fprintln(os.Stderr, "expected observe or restart")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()
	if err := run(ctx, native, os.Stdout, os.Args[1], os.Getenv("HCLOUD_TOKEN"), time.Now, time.Sleep); err != nil {
		fmt.Fprintln(os.Stdout, "HETZNER_TOKEN_USERS=UNVERIFIED")
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
