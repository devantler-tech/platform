// prove-image-download proves that one worker can download an image from ghcr.io.
// It starts one pod there that must ask the registry, waits until Kubernetes
// reports the download, and removes that pod again. It is temporary: remove it
// when #8632 is fixed.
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
	"os/signal"
	"strings"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	namespace = "data-product-controller"
	// image is public and one of our own, so Talos also checks its signature.
	image         = "ghcr.io/devantler-tech/khoist@sha256:7d9e7ad7cdded07e0bc1f49f76df2492b18a74269becafc4ea8f0dc14179e1a3"
	proofTimeout  = 4 * time.Minute
	removeTimeout = time.Minute
	pollInterval  = 3 * time.Second
)

// workers maps each operation to its one server.
var workers = map[string]string{
	"prove-image-download-worker-1": "prod-worker-1",
	"prove-image-download-worker-2": "prod-worker-2",
	"prove-image-download-worker-3": "prod-worker-3",
	"prove-image-download-worker-4": "prod-worker-4",
	"prove-image-download-worker-5": "prod-worker-5",
	"prove-image-download-worker-6": "prod-worker-6",
}

// errLeft means that the test pod may still be there.
var errLeft = errors.New("the test pod may still be there")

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
	sleep func(context.Context, time.Duration)
}

// testPod asks for one worker and always asks the registry, even when the image is
// there already. What its container does afterwards does not matter.
func testPod(worker string) corev1.Pod {
	no, yes, user, grace := false, true, int64(65532), int64(0)
	small := corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("5m"), corev1.ResourceMemory: resource.MustParse("16Mi"),
	}
	return corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "image-download-proof-" + worker, Namespace: namespace,
			Labels: map[string]string{"app.kubernetes.io/name": "image-download-proof"},
		},
		Spec: corev1.PodSpec{
			NodeSelector:                  map[string]string{"kubernetes.io/hostname": worker},
			RestartPolicy:                 corev1.RestartPolicyNever,
			AutomountServiceAccountToken:  &no,
			EnableServiceLinks:            &no,
			TerminationGracePeriodSeconds: &grace,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: &yes, RunAsUser: &user, RunAsGroup: &user,
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{{
				Name: "proof", Image: image, ImagePullPolicy: corev1.PullAlways,
				Command:   []string{"/publisher-review", "--help"},
				Resources: corev1.ResourceRequirements{Requests: small, Limits: small},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: &no, ReadOnlyRootFilesystem: &yes,
					Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
			}},
		},
	}
}

// prove creates the pod, waits for its download and always removes it again.
func (o operation) prove(ctx context.Context, worker string) (err error) {
	body, err := json.Marshal(testPod(worker))
	if err != nil {
		return err
	}
	// Not cancelled half-way: only an answer tells which pod to remove again.
	raw, err := o.call(context.WithoutCancel(ctx), body, "create", "--filename=-", "--output=json")
	if err != nil {
		// Without an answer the pod may exist. A pod that is there already belongs
		// to an earlier run and is not touched.
		return errors.Join(errLeft, err)
	}
	var pod corev1.Pod
	if err := json.Unmarshal(raw, &pod); err != nil || pod.UID == "" {
		return errors.Join(errLeft, err, errors.New("the created pod has no identity"))
	}
	defer func() {
		// A cancelled run still removes its pod.
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), removeTimeout)
		defer cancel()
		if removeErr := o.remove(clean, pod); removeErr != nil {
			err = errors.Join(err, errLeft, removeErr)
		}
	}()
	return o.downloaded(ctx, pod, worker)
}

// downloaded waits until the worker reports that it pulled the image for this pod.
func (o operation) downloaded(ctx context.Context, pod corev1.Pod, worker string) error {
	last := "nothing reported"
	for deadline := o.now().Add(proofTimeout); o.now().Before(deadline); o.sleep(ctx, pollInterval) {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, err := o.call(ctx, nil, "get", "events", "-n", namespace, "-o", "json",
			"--field-selector=involvedObject.uid="+string(pod.UID))
		if err != nil {
			last = err.Error()
			continue
		}
		var events corev1.EventList
		if err := json.Unmarshal(raw, &events); err != nil {
			return fmt.Errorf("parse events: %w", err)
		}
		for _, event := range events.Items {
			if event.InvolvedObject.UID != pod.UID {
				continue
			}
			if event.Reason == "Pulled" && event.Source.Host == worker &&
				strings.HasPrefix(event.Message, `Successfully pulled image "`+image+`"`) {
				_, err := fmt.Fprintf(o.out, "PROVEN %s: %s\n", worker, event.Message)
				return err
			}
			if event.Type == corev1.EventTypeWarning {
				last = event.Reason + ": " + event.Message
			}
		}
	}
	return fmt.Errorf("%s did not download the image within %s, last problem: %s", worker, proofTimeout, last)
}

// remove deletes only the pod this run created and waits until it is gone.
func (o operation) remove(ctx context.Context, pod corev1.Pod) error {
	body, err := json.Marshal(metav1.DeleteOptions{
		TypeMeta:      metav1.TypeMeta{Kind: "DeleteOptions", APIVersion: "v1"},
		Preconditions: &metav1.Preconditions{UID: &pod.UID},
	})
	if err != nil {
		return err
	}
	path := "/api/v1/namespaces/" + namespace + "/pods/" + pod.Name
	if _, err := o.call(ctx, body, "delete", "--raw="+path, "--filename=-"); err != nil {
		return err
	}
	for ; ctx.Err() == nil; o.sleep(ctx, pollInterval) {
		uid, err := o.call(ctx, nil, "get", "pod", pod.Name, "-n", namespace, "--ignore-not-found", "-o", "jsonpath={.metadata.uid}")
		if err != nil {
			return err
		}
		if types.UID(bytes.TrimSpace(uid)) != pod.UID {
			return nil
		}
	}
	return ctx.Err()
}

// pause sleeps, but not longer than the run lasts.
func pause(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func exitCode(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errLeft):
		return 3
	default:
		return 1
	}
}

func main() {
	worker, ok := workers[os.Getenv("PROD_OPERATION")]
	if !ok || len(os.Args) != 1 {
		_, _ = fmt.Fprintln(os.Stderr, "unknown operation")
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := operation{call: native, out: os.Stdout, now: time.Now, sleep: pause}.prove(ctx, worker)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
	}
	stop()
	os.Exit(exitCode(err))
}
