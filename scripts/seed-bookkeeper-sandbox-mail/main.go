// Command seed-bookkeeper-sandbox-mail runs the scoped publisher without copying
// the mailbox credential or the publisher token into the workflow runner.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

const (
	namespace     = "private-mail"
	mailPod       = "private-mail-0"
	storePath     = "/var/lib/stalwart"
	storeClaim    = "email-data-encrypted-1x"
	enrollmentDir = storePath + "/bookkeeper-sandbox-enrollment"
	publisher     = "bookkeeper-sandbox-mail-seed"
	openbaoOrigin = "http://openbao-active.openbao.svc.cluster.local:8200"
	receiptPath   = "/run/bookkeeper-seed-receipt.json"
	workflowRef   = "devantler-tech/platform/.github/workflows/seed-bookkeeper-sandbox-mail.yaml@refs/heads/main"
)

//go:embed job.yaml
var jobTemplate []byte

//go:embed publish.sh
var publisherScript string

var runIDPattern = regexp.MustCompile("^[1-9][0-9]{0,14}$")

func confirmedDispatch() bool {
	return os.Getenv("GITHUB_ACTIONS") == "true" &&
		os.Getenv("GITHUB_EVENT_NAME") == "workflow_dispatch" &&
		os.Getenv("GITHUB_REPOSITORY") == "devantler-tech/platform" &&
		os.Getenv("GITHUB_REF") == "refs/heads/main" &&
		os.Getenv("GITHUB_ACTOR") == "devantler" &&
		os.Getenv("GITHUB_RUN_ATTEMPT") == "1" &&
		os.Getenv("RUNNER_ENVIRONMENT") == "github-hosted" &&
		os.Getenv("GITHUB_WORKFLOW_REF") == workflowRef &&
		os.Getenv("PROD_OPERATION") == "seed-bookkeeper-sandbox-mail"
}

func main() {
	if !confirmedDispatch() || len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "mailbox publisher requires the confirmed sandbox workflow and one fixture date")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if err := publish(ctx, os.Getenv("GITHUB_RUN_ID"), os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("Verified custody of the Bookkeeper sandbox mailbox credential")
}

func publish(ctx context.Context, runID, since string) error {
	cmd, err := publisherJob(runID, since)
	if err != nil {
		return err
	}
	if !verifyEnrollment(ctx) {
		return errors.New("the running mail initializer has not confirmed the sandbox enrollment")
	}
	manifest, err := json.Marshal(cmd)
	if err != nil {
		return errors.New("could not encode the sandbox publisher Job")
	}
	var created batchv1.Job
	if err := kubeJSON(ctx, manifest, &created, "create", "-f", "-", "-o", "json"); err != nil ||
		created.Name != cmd.Name || created.Namespace != namespace || created.UID == "" {
		return errors.New("could not bind the sandbox publisher Job to this workflow run")
	}
	return waitForPublisher(ctx, &created)
}

func publisherJob(runID, since string) (*batchv1.Job, error) {
	date, err := time.Parse(time.DateOnly, since)
	if !runIDPattern.MatchString(runID) || err != nil || date.After(time.Now()) {
		return nil, errors.New("invalid sandbox publisher run or fixture date")
	}
	var job batchv1.Job
	if err := yaml.UnmarshalStrict(jobTemplate, &job); err != nil || len(job.Spec.Template.Spec.Containers) != 1 {
		return nil, errors.New("invalid sandbox publisher Job template")
	}
	// Copy the projected token out of the kubelet's symlink-managed mount into
	// a private memory-backed file. The seed code accepts regular files only.
	const stageToken = "umask 077\nif ! cp -- /run/bookkeeper-seed-identity/token /tmp/seed-jwt; then exit 2; fi\n"
	job.Name = publisher + "-" + runID
	job.Spec.Template.Spec.Containers[0].Args = []string{
		stageToken + publisherScript, publisher, openbaoOrigin, "/tmp/seed-jwt", receiptPath, since, "/tmp",
	}
	return &job, nil
}

func verifyEnrollment(ctx context.Context) bool {
	var before corev1.Pod
	if err := kubeJSON(ctx, nil, &before, "get", "pod", mailPod, "-o", "json"); err != nil {
		return false
	}
	initializer := enrollmentInitializer(&before)
	if initializer == "" {
		return false
	}
	// Mail can serve even when this optional enrollment fails. Read only the
	// current initializer's verdict and confirm its identity did not change.
	log, err := kubeOutput(ctx, nil, "logs", mailPod, "--container=configure", "--tail=20", "--limit-bytes=4096")
	if err != nil || !stagedEnrollment(log) {
		return false
	}
	var after corev1.Pod
	return kubeJSON(ctx, nil, &after, "get", "pod", mailPod, "-o", "json") == nil &&
		after.UID == before.UID && enrollmentInitializer(&after) == initializer
}

func stagedEnrollment(log []byte) bool {
	staged := false
	for line := range bytes.Lines(log) {
		verdict, ok := bytes.CutPrefix(line, []byte("BOOKKEEPER_SANDBOX_ENROLLMENT="))
		if !ok {
			continue
		}
		if staged || !bytes.Equal(verdict, []byte("STAGED\n")) {
			return false
		}
		staged = true
	}
	return staged
}

func enrollmentInitializer(pod *corev1.Pod) string {
	owner := metav1.GetControllerOf(pod)
	if pod.Name != mailPod || pod.Namespace != namespace || pod.UID == "" || pod.DeletionTimestamp != nil ||
		owner == nil || owner.APIVersion != "apps/v1" || owner.Kind != "StatefulSet" || owner.Name != namespace {
		return ""
	}
	if !slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	}) {
		return ""
	}
	if !slices.ContainsFunc(pod.Spec.InitContainers, func(c corev1.Container) bool {
		return c.Name == "configure" &&
			enrollmentFlag(c.Args, "bookkeeper-sandbox-mailbox", "") &&
			enrollmentFlag(c.Args, "bookkeeper-sandbox-enrollment-dir", "="+enrollmentDir) &&
			slices.ContainsFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool {
				return m.MountPath == storePath && !m.ReadOnly && m.SubPath == "" && m.SubPathExpr == "" &&
					slices.ContainsFunc(pod.Spec.Volumes, func(v corev1.Volume) bool {
						return v.Name == m.Name && v.PersistentVolumeClaim != nil &&
							!v.PersistentVolumeClaim.ReadOnly && v.PersistentVolumeClaim.ClaimName == storeClaim
					})
			})
	}) {
		return ""
	}
	for _, status := range pod.Status.InitContainerStatuses {
		if status.Name == "configure" && status.State.Terminated != nil && status.State.Terminated.ExitCode == 0 {
			return status.ContainerID
		}
	}
	return ""
}

func enrollmentFlag(args []string, name, suffix string) bool {
	found := false
	for _, arg := range args {
		if arg == "--" {
			break
		}
		key, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if key != name {
			continue
		}
		if found || arg != "--"+name+suffix {
			return false
		}
		found = true
	}
	return found
}

func waitForPublisher(ctx context.Context, created *batchv1.Job) error {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		var current batchv1.Job
		if err := kubeJSON(ctx, nil, &current, "get", "job", created.Name, "-o", "json"); err != nil ||
			current.UID != created.UID || current.DeletionTimestamp != nil {
			return errors.New("the workflow could not verify the sandbox publisher Job")
		}
		if current.Status.Failed > 0 || jobHasCondition(&current, batchv1.JobFailed) {
			return errors.New("the sandbox publisher did not verify OpenBao custody")
		}
		if current.Status.Succeeded == 1 && jobHasCondition(&current, batchv1.JobComplete) {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.New("the sandbox publisher did not finish in time")
		case <-ticker.C:
		}
	}
}

func jobHasCondition(job *batchv1.Job, expected batchv1.JobConditionType) bool {
	return slices.ContainsFunc(job.Status.Conditions, func(c batchv1.JobCondition) bool {
		return c.Type == expected && c.Status == corev1.ConditionTrue
	})
}

func kubeJSON(ctx context.Context, in []byte, out any, args ...string) error {
	response, err := kubeOutput(ctx, in, args...)
	if err != nil {
		return err
	}
	return json.Unmarshal(response, out)
}

func kubeOutput(ctx context.Context, in []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "kubectl", append([]string{"--context=admin@prod", "--namespace=" + namespace, "--request-timeout=15s"}, args...)...)
	if in != nil {
		command.Stdin = bytes.NewReader(in)
	}
	return command.Output()
}
