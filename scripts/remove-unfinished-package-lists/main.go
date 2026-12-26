// remove-unfinished-package-lists deletes the image package lists that the
// Kubescape node agent left marked incomplete, so that kubevuln makes them again
// in its next scan. It is temporary: remove it once it has run (#6947).
//
// It refuses while a node agent can still make lists: the setting has to be off
// and every agent has to run it. observe reads only. The storage server ignores
// delete conditions and reports success even when a delete failed, so remove reads
// each list right before it deletes it, and again afterwards.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	namespace = "kubescape"
	resource  = "sbomsyfts.spdx.softwarecomposition.kubescape.io"
	statusKey = "kubescape.io/status"
	// limit is how many lists may be unfinished. More than that is unexpected.
	limit = 10
)

// kubectl runs one command.
type kubectl func(ctx context.Context, args ...string) ([]byte, error)

func native(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--request-timeout=60s", "-n", namespace}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("kubectl %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return output, nil
}

type operation struct {
	call kubectl
	out  io.Writer
}

func (o operation) read(ctx context.Context, into any, args ...string) error {
	raw, err := o.call(ctx, append([]string{"get", "-o", "json"}, args...)...)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return fmt.Errorf("parse %s: %w", args[0], err)
	}
	return nil
}

// agentsStopped returns nil when no node agent can make a list any more.
func (o operation) agentsStopped(ctx context.Context) error {
	var config corev1.ConfigMap
	if err := o.read(ctx, &config, "configmap", "node-agent"); err != nil {
		return err
	}
	var settings struct {
		Enabled *bool `json:"sbomGenerationEnabled"`
	}
	if err := json.Unmarshal([]byte(config.Data["config.json"]), &settings); err != nil {
		return fmt.Errorf("parse the node agent's settings: %w", err)
	}
	if settings.Enabled == nil || *settings.Enabled {
		return errors.New("the node agent still makes package lists")
	}
	var agents appsv1.DaemonSet
	if err := o.read(ctx, &agents, "daemonset", "node-agent"); err != nil {
		return err
	}
	s := agents.Status
	if s.DesiredNumberScheduled == 0 || s.ObservedGeneration != agents.Generation ||
		s.UpdatedNumberScheduled != s.DesiredNumberScheduled || s.NumberAvailable != s.DesiredNumberScheduled {
		return errors.New("not every node agent runs the current settings")
	}
	return nil
}

func unfinished(list metav1.PartialObjectMetadata) bool {
	return list.Annotations[statusKey] == "incomplete"
}

// lists returns the unfinished lists.
func (o operation) lists(ctx context.Context) ([]metav1.PartialObjectMetadata, error) {
	var all metav1.PartialObjectMetadataList
	if err := o.read(ctx, &all, resource); err != nil {
		return nil, err
	}
	if len(all.Items) == 0 {
		return nil, errors.New("storage returned no package lists at all")
	}
	found := slices.DeleteFunc(all.Items, func(l metav1.PartialObjectMetadata) bool { return !unfinished(l) })
	if len(found) > limit {
		return nil, fmt.Errorf("%d lists are unfinished, expected at most %d", len(found), limit)
	}
	for _, l := range found {
		if l.Name == "" || l.UID == "" || l.Namespace != namespace {
			return nil, errors.New("an unfinished list has an incomplete identity")
		}
	}
	return found, nil
}

// current returns one list as it is now, or nil when it is gone.
func (o operation) current(ctx context.Context, name string) (*metav1.PartialObjectMetadata, error) {
	raw, err := o.call(ctx, "get", "-o", "json", "--ignore-not-found", resource, name)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	var list metav1.PartialObjectMetadata
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("parse list %s: %w", name, err)
	}
	if list.Name != name || list.UID == "" {
		return nil, fmt.Errorf("list %s: unexpected answer", name)
	}
	return &list, nil
}

func (o operation) remove(ctx context.Context, seen metav1.PartialObjectMetadata) (string, error) {
	now, err := o.current(ctx, seen.Name)
	if err != nil {
		return "", err
	}
	if now == nil || now.UID != seen.UID || !unfinished(*now) {
		return "CHANGED, LEFT ALONE", nil
	}
	if _, err := o.call(ctx, "delete", "--wait=false", resource, seen.Name); err != nil {
		return "", err
	}
	after, err := o.current(ctx, seen.Name)
	if err != nil {
		return "", err
	}
	if after != nil && after.UID == seen.UID {
		return "", fmt.Errorf("list %s is still there after the delete", seen.Name)
	}
	return "REMOVED", nil
}

func (o operation) run(ctx context.Context, remove bool) error {
	stopped := o.agentsStopped(ctx)
	if remove && stopped != nil {
		return stopped
	}
	found, err := o.lists(ctx)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(o.out, "UNFINISHED LISTS: %d\n", len(found)); err != nil {
		return err
	}
	for _, l := range found {
		result := "WOULD REMOVE"
		if remove {
			if result, err = o.remove(ctx, l); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintf(o.out, "%s %s\n", result, l.Name); err != nil {
			return err
		}
	}
	return stopped
}

func main() {
	if len(os.Args) != 2 || !slices.Contains([]string{"observe", "remove"}, os.Args[1]) {
		_, _ = fmt.Fprintln(os.Stderr, "expected observe or remove")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := (operation{call: native, out: os.Stdout}).run(ctx, os.Args[1] == "remove"); err != nil {
		_, _ = fmt.Fprintln(os.Stdout, "PACKAGE_LISTS=STOPPED")
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if _, err := fmt.Println("PACKAGE_LISTS=DONE"); err != nil {
		os.Exit(1)
	}
}
