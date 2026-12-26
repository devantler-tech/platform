// recreate-waiting-pods deletes pods that cannot start because their node cannot
// download their image, so that their ReplicaSet creates new ones that can start
// on another node. It is temporary: remove it when #8632 is fixed.
//
// Only the programs in targets are considered, and only a pod that never started,
// waits for its image and holds no storage. observe reads only. recreate handles
// one pod at a time: it reads the pod again, deletes exactly the state it read,
// and waits until the new pod is ready. It stops at the first one that is not.
// A pod that Kubernetes itself no longer wants, as during a rollout, needs nothing.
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
	"regexp"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// autoscaledNodes selects the nodes that can download the images.
	autoscaledNodes = "ksail.io/autoscaled=true"
	readyTimeout    = 5 * time.Minute
	pollInterval    = 5 * time.Second
)

// target is one program whose waiting pods may be recreated.
type target struct {
	name      string
	namespace string
	selector  string
	// deployment is the Deployment's name. A Crossplane provider's also ends in
	// its revision, which changes with every release.
	deployment string
	revisioned bool
	// limit is how many pods can wait at once. More than that is unexpected.
	limit int
}

func provider(name string) target {
	return target{
		name: name, namespace: "crossplane-system", selector: "pkg.crossplane.io/provider=" + name,
		deployment: name, revisioned: true, limit: 1,
	}
}

// targets is the whole list, in order. Kyverno does not apply its own rules in
// its own namespace, so its new pod does not prefer the autoscaled nodes and may
// have to wait again. It is last, so that it cannot stop the others.
var targets = []target{
	provider("loafoe-provider-zitadel"),
	provider("devantler-tech-provider-umami"),
	provider("devantler-tech-provider-healthchecks"),
	provider("provider-upjet-unifi"),
	{
		name: "flagger", namespace: "flagger-system", limit: 1, deployment: "flagger",
		selector: "app.kubernetes.io/name=flagger,app.kubernetes.io/instance=flagger",
	},
	{
		name: "publisher-review", namespace: "data-product-controller", limit: 2,
		deployment: "data-product-controller-publisher-review",
		selector:   "app.kubernetes.io/name=data-product-controller,app.kubernetes.io/component=publisher-review",
	},
	{
		name: "kyverno-reports-controller", namespace: "kyverno", limit: 1,
		deployment: "kyverno-reports-controller",
		selector:   "app.kubernetes.io/instance=kyverno,app.kubernetes.io/component=reports-controller",
	},
}

// kubectl runs one command with an optional request body.
type kubectl func(ctx context.Context, body []byte, args ...string) ([]byte, error)

func native(ctx context.Context, body []byte, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--request-timeout=20s"}, args...)...)
	cmd.Stdin = bytes.NewReader(body)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("kubectl %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return output, nil
}

type operation struct {
	call  kubectl
	out   io.Writer
	now   func() time.Time
	sleep func(time.Duration)
}

func (o operation) pods(ctx context.Context, args ...string) ([]corev1.Pod, error) {
	raw, err := o.call(ctx, nil, append([]string{"get", "pods", "-o", "json"}, args...)...)
	if err != nil {
		return nil, err
	}
	var list corev1.PodList
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("parse pods: %w", err)
	}
	if list.Kind != "List" && list.Kind != "PodList" {
		return nil, fmt.Errorf("parse pods: unexpected kind %q", list.Kind)
	}
	return list.Items, nil
}

func (o operation) targetPods(ctx context.Context, t target) ([]corev1.Pod, error) {
	return o.pods(ctx, "-n", t.namespace, "-l", t.selector)
}

func ready(pod corev1.Pod) bool {
	return slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

// waitReason returns why a container waits for its image, or "".
func waitReason(pod corev1.Pod) string {
	for _, c := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
		if w := c.State.Waiting; w != nil && (w.Reason == "ImagePullBackOff" || w.Reason == "ErrImagePull") {
			return w.Reason
		}
	}
	return ""
}

// check returns why the pod must be left alone, or nil when it may be deleted.
func check(t target, pod corev1.Pod) error {
	if pod.UID == "" || pod.ResourceVersion == "" || pod.Namespace != t.namespace {
		return errors.New("its identity is incomplete")
	}
	if pod.DeletionTimestamp != nil {
		return errors.New("it is being deleted already")
	}
	if ready(pod) {
		return errors.New("it is ready")
	}
	if waitReason(pod) == "" {
		return errors.New("it does not wait for its image")
	}
	for _, c := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses, pod.Status.EphemeralContainerStatuses) {
		if c.RestartCount > 0 || c.State.Running != nil || c.State.Terminated != nil || c.LastTerminationState.Terminated != nil {
			return errors.New("one of its containers has started")
		}
	}
	for _, v := range pod.Spec.Volumes {
		// Only sources that hold nothing of their own. A pod that never started
		// has written nothing to an emptyDir.
		if v.EmptyDir == nil && v.Projected == nil && v.Secret == nil && v.ConfigMap == nil && v.DownwardAPI == nil {
			return errors.New("it has storage")
		}
	}
	owner := metav1.GetControllerOf(&pod)
	if owner == nil || owner.Kind != "ReplicaSet" || !t.owns(owner.Name) {
		return errors.New("it does not belong to the expected Deployment")
	}
	return nil
}

// owns reports whether a ReplicaSet name is one of the target's Deployment.
func (t target) owns(replicaSet string) bool {
	revision := ""
	if t.revisioned {
		revision = "-[0-9a-f]{12}"
	}
	return regexp.MustCompile("^" + regexp.QuoteMeta(t.deployment) + revision + "-[0-9a-z]+$").MatchString(replicaSet)
}

// requests returns the CPU and memory the scheduler reserves for a pod.
func requests(pod corev1.Pod) (cpu, memory resource.Quantity) {
	sum := func(name corev1.ResourceName) resource.Quantity {
		total, startup := resource.Quantity{}, resource.Quantity{}
		for _, c := range pod.Spec.Containers {
			total.Add(c.Resources.Requests[name])
		}
		for _, c := range pod.Spec.InitContainers {
			request := c.Resources.Requests[name]
			if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
				total.Add(request) // A sidecar runs for as long as the pod does.
			} else if request.Cmp(startup) > 0 {
				startup = request
			}
		}
		if startup.Cmp(total) > 0 {
			total = startup
		}
		total.Add(pod.Spec.Overhead[name])
		return total
	}
	return sum(corev1.ResourceCPU), sum(corev1.ResourceMemory)
}

// room reports whether an autoscaled node has the CPU, memory and pod count free
// that the pod asks for. The scheduler decides in the end and knows more rules.
func (o operation) room(ctx context.Context, pod corev1.Pod) (bool, error) {
	raw, err := o.call(ctx, nil, "get", "nodes", "-o", "json", "-l", autoscaledNodes)
	if err != nil {
		return false, err
	}
	var nodes corev1.NodeList
	if err := json.Unmarshal(raw, &nodes); err != nil {
		return false, fmt.Errorf("parse nodes: %w", err)
	}
	all, err := o.pods(ctx, "--all-namespaces")
	if err != nil {
		return false, err
	}
	wantCPU, wantMemory := requests(pod)
	for _, node := range nodes.Items {
		if !accepts(node) {
			continue
		}
		cpu, memory, count := node.Status.Allocatable[corev1.ResourceCPU], node.Status.Allocatable[corev1.ResourceMemory], node.Status.Allocatable[corev1.ResourcePods]
		free := count.Value()
		for _, p := range all {
			if p.Spec.NodeName != node.Name || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
				continue
			}
			usedCPU, usedMemory := requests(p)
			cpu.Sub(usedCPU)
			memory.Sub(usedMemory)
			free--
		}
		if free > 0 && cpu.Cmp(wantCPU) >= 0 && memory.Cmp(wantMemory) >= 0 {
			return true, nil
		}
	}
	return false, nil
}

// accepts reports whether new pods without special tolerations can use the node.
func accepts(node corev1.Node) bool {
	if node.Spec.Unschedulable || slices.ContainsFunc(node.Spec.Taints, func(t corev1.Taint) bool {
		return t.Effect != corev1.TaintEffectPreferNoSchedule
	}) {
		return false
	}
	return slices.ContainsFunc(node.Status.Conditions, func(c corev1.NodeCondition) bool {
		return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
	})
}

// waiting returns the target's pods that wait for their image. It fails when one
// of them must be left alone or when there are more than expected.
func (o operation) waiting(ctx context.Context, t target) ([]corev1.Pod, error) {
	pods, err := o.targetPods(ctx, t)
	if err != nil {
		return nil, err
	}
	pods = slices.DeleteFunc(pods, func(p corev1.Pod) bool { return waitReason(p) == "" || p.DeletionTimestamp != nil })
	if len(pods) > t.limit {
		return nil, fmt.Errorf("%d pods wait, expected at most %d", len(pods), t.limit)
	}
	for _, pod := range pods {
		if err := check(t, pod); err != nil {
			return nil, fmt.Errorf("pod %s: %w", pod.Name, err)
		}
	}
	return pods, nil
}

func (o operation) observe(ctx context.Context) error {
	refused := false
	for _, t := range targets {
		pods, err := o.waiting(ctx, t)
		if err != nil {
			refused = true
			if _, err := fmt.Fprintf(o.out, "REFUSED %s: %v\n", t.name, err); err != nil {
				return err
			}
			continue
		}
		if len(pods) == 0 {
			if _, err := fmt.Fprintf(o.out, "OK %s: no pod waits for its image\n", t.name); err != nil {
				return err
			}
		}
		for _, pod := range pods {
			room, err := o.room(ctx, pod)
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintf(o.out, "WOULD RECREATE %s: pod %s, reason %s, room on an autoscaled node: %t\n",
				t.name, pod.Name, waitReason(pod), room); err != nil {
				return err
			}
		}
	}
	if refused {
		return errors.New("at least one program was refused")
	}
	return nil
}

func (o operation) recreate(ctx context.Context) error {
	for _, t := range targets {
		pods, err := o.waiting(ctx, t)
		if err != nil {
			return fmt.Errorf("%s: %w", t.name, err)
		}
		for _, pod := range pods {
			result, err := o.replace(ctx, t, pod)
			if err != nil {
				return fmt.Errorf("%s: %w", t.name, err)
			}
			if _, err := fmt.Fprintf(o.out, "%s %s: pod %s\n", result, t.name, pod.Name); err != nil {
				return err
			}
		}
		if len(pods) == 0 {
			if _, err := fmt.Fprintf(o.out, "OK %s: no pod waits for its image\n", t.name); err != nil {
				return err
			}
		}
	}
	return nil
}

// What became of a waiting pod.
const (
	recreated = "RECREATED"
	gone      = "ALREADY GONE"
	unwanted  = "NO LONGER WANTED"
)

// replace deletes one pod and waits until its ReplicaSet has a new, ready one.
// It returns what became of the pod.
func (o operation) replace(ctx context.Context, t target, seen corev1.Pod) (string, error) {
	room, err := o.room(ctx, seen)
	if err != nil {
		return "", err
	}
	before, err := o.targetPods(ctx, t)
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc(before, func(p corev1.Pod) bool { return p.UID == seen.UID && p.DeletionTimestamp == nil })
	if i < 0 {
		return gone, nil
	}
	pod := before[i]
	if err := check(t, pod); err != nil {
		return "", fmt.Errorf("pod %s: %w", pod.Name, err)
	}
	if !room {
		return "", errors.New("no autoscaled node has room")
	}
	if inQuietWindow(o.now()) {
		return "", errors.New("reached the nightly window, 01:30-05:45 UTC")
	}
	if err := o.remove(ctx, pod); err != nil {
		// Kubernetes may have removed the pod since it was read. A pod that is still
		// there, changed or not, stops the run.
		now, readErr := o.targetPods(ctx, t)
		if readErr != nil || slices.ContainsFunc(now, func(p corev1.Pod) bool { return p.UID == pod.UID }) {
			return "", err
		}
		return gone, nil
	}
	if _, err := fmt.Fprintf(o.out, "DELETED %s: pod %s, waiting for the new one\n", t.name, pod.Name); err != nil {
		return "", err
	}
	known := map[types.UID]bool{}
	for _, p := range before {
		known[p.UID] = true
	}
	owner := metav1.GetControllerOf(&pod)
	for deadline := o.now().Add(readyTimeout); o.now().Before(deadline); o.sleep(pollInterval) {
		after, err := o.targetPods(ctx, t)
		if err != nil {
			return "", fmt.Errorf("read the new pod: %w", err)
		}
		// The pods that count for the ReplicaSet: not the deleted one, and none that
		// is finished, such as an evicted one.
		after = slices.DeleteFunc(after, func(p corev1.Pod) bool {
			c := metav1.GetControllerOf(&p)
			return c == nil || c.UID != owner.UID || p.UID == pod.UID || p.DeletionTimestamp != nil ||
				p.Status.Phase == corev1.PodFailed || p.Status.Phase == corev1.PodSucceeded
		})
		if slices.ContainsFunc(after, func(p corev1.Pod) bool { return !known[p.UID] && ready(p) }) {
			return recreated, nil
		}
		wanted, err := o.wanted(ctx, t, *owner)
		if err != nil {
			return "", err
		}
		if !slices.ContainsFunc(after, func(p corev1.Pod) bool { return !known[p.UID] }) && len(after) >= wanted {
			return unwanted, nil
		}
	}
	return "", fmt.Errorf("deleted pod %s, but no new pod was ready within %s", pod.Name, readyTimeout)
}

// wanted returns how many pods the ReplicaSet should have: none when it is gone.
func (o operation) wanted(ctx context.Context, t target, owner metav1.OwnerReference) (int, error) {
	raw, err := o.call(ctx, nil, "get", "replicaset", owner.Name, "-n", t.namespace, "--ignore-not-found", "-o", "json")
	if err != nil {
		return 0, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return 0, nil
	}
	var set appsv1.ReplicaSet
	if err := json.Unmarshal(raw, &set); err != nil {
		return 0, fmt.Errorf("parse ReplicaSet: %w", err)
	}
	if set.Kind != "ReplicaSet" || set.Spec.Replicas == nil {
		return 0, errors.New("parse ReplicaSet: it does not say how many pods it wants")
	}
	if set.UID != owner.UID {
		return 0, nil
	}
	return int(*set.Spec.Replicas), nil
}

// remove deletes the pod only in the exact state that was checked. The API server
// refuses when anything about it changed since. kubectl has no flag for that, so
// the request carries its own body.
func (o operation) remove(ctx context.Context, pod corev1.Pod) error {
	body, err := json.Marshal(metav1.DeleteOptions{
		TypeMeta:      metav1.TypeMeta{Kind: "DeleteOptions", APIVersion: "v1"},
		Preconditions: &metav1.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion},
	})
	if err != nil {
		return err
	}
	path := "/api/v1/namespaces/" + pod.Namespace + "/pods/" + pod.Name
	if _, err := o.call(ctx, body, "delete", "--raw="+path, "--filename=-"); err != nil {
		return fmt.Errorf("delete pod %s: %w", pod.Name, err)
	}
	return nil
}

// inQuietWindow reports whether t falls in the nightly backup and maintenance
// window, 01:30-05:45 UTC, when production operations wait.
func inQuietWindow(t time.Time) bool {
	minute := t.UTC().Hour()*60 + t.UTC().Minute()
	return minute >= 90 && minute < 345
}

func main() {
	if len(os.Args) != 2 || !slices.Contains([]string{"observe", "recreate"}, os.Args[1]) {
		_, _ = fmt.Fprintln(os.Stderr, "expected observe or recreate")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()
	o := operation{call: native, out: os.Stdout, now: time.Now, sleep: time.Sleep}
	run, done := o.observe, "WAITING_PODS=OBSERVED"
	if os.Args[1] == "recreate" {
		run, done = o.recreate, "WAITING_PODS=RECREATED"
	}
	if err := run(ctx); err != nil {
		_, _ = fmt.Fprintln(os.Stdout, "WAITING_PODS=STOPPED")
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if _, err := fmt.Println(done); err != nil {
		os.Exit(1)
	}
}
