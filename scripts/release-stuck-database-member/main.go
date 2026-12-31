// Command release-stuck-database-member frees a portal database whose primary
// cannot come back because another member's pod is still waiting.
//
// CloudNativePG recreates nothing while a member's pod is Pending. If the
// primary's pod is lost in that moment, the Pending member waits for the primary
// and the operator waits for the Pending member. Removing that one pod
// ends the wait: the operator recreates the primary from the primary's own claim
// first, and the other member after it. No claim or volume is deleted. The program
// accepts only a member that never finished its first copy: that one cannot start
// without the primary, so it can never take the primary's place.
//
// The operator's own alpha.cnpg.io/unrecoverable mark is not enough here: it is
// ignored once the first copy has failed and restarted.
//
// When the portal database is not stuck, the program looks at kagent's database for a
// former primary that cannot follow the new one, see lagging.go. One run ends at most
// one of the two states, and observing says which.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	workflow    = "devantler-tech/platform/.github/workflows/release-stuck-database-member.yaml@refs/heads/main"
	observeName = "observe-stuck-database-member"
	releaseName = "release-stuck-database-member"

	namespace = "business-site"
	database  = "business-site-portal-db"

	operatorNamespace = "cnpg-system"
	operatorName      = "cloudnative-pg"
	// This program was rehearsed against this version only. Rehearse it again
	// before accepting another one.
	operatorImage = "ghcr.io/cloudnative-pg/cloudnative-pg:1.31.0"

	copyContainer = "bootstrap-instance"
	// The waiting pod runs no database, so it needs none of the 30 minutes that
	// CloudNativePG grants a member for its shutdown.
	gracePeriod = int64(30)
)

var (
	clusters    = schema.GroupVersionResource{Group: "postgresql.cnpg.io", Version: "v1", Resource: "clusters"}
	pods        = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	claims      = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}
	volumes     = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumes"}
	deployments = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
)

// waits are the pauses a test shortens.
type waits struct{ confirm, poll, recover time.Duration }

type releaser struct {
	client dynamic.Interface
	// log reads the last minute of a container's log.
	log   func(ctx context.Context, namespace, pod, container string) (string, error)
	out   io.Writer
	waits waits
}

// stuck identifies the state that was checked. Two equal values mean that the
// same objects are still stuck.
type stuck struct {
	primary                string
	cluster, claim, volume types.UID
	waitingMember          string
	waitingUID             types.UID
	copyRestarts           int32
	placedOnNode           bool
}

// errAfterWrite marks a failure after the pod's removal was requested. Its own
// exit code tells it apart from a refusal, because the output is encrypted. A
// cancelled run ends with the runner's own code: treat that like this one.
var errAfterWrite = errors.New("production may have changed; observe before anything else")

// errNotStuck marks that the portal database is not in the state this program ends.
var errNotStuck = errors.New("not the stuck state, nothing changed")

func main() {
	err := run()
	if err == nil {
		return
	}
	fmt.Fprintln(os.Stderr, err)
	if errors.Is(err, errAfterWrite) {
		os.Exit(3)
	}
	os.Exit(1)
}

func run() error {
	operation := os.Getenv("PROD_OPERATION")
	path := os.Getenv("KUBECONFIG")
	if len(os.Args) != 1 || path == "" || os.Getenv("GITHUB_WORKFLOW_REF") != workflow ||
		os.Getenv("GITHUB_EVENT_NAME") != "workflow_dispatch" || os.Getenv("GITHUB_RUN_ATTEMPT") != "1" ||
		(operation != observeName && operation != releaseName) || os.Getenv("PROD_OPERATION_CONFIRM") != operation {
		return errors.New("releasing a database member requires its protected first-attempt dispatch")
	}
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: path},
		&clientcmd.ConfigOverrides{CurrentContext: "admin@prod"},
	).ClientConfig()
	if err != nil || config.Insecure || !strings.HasPrefix(config.Host, "https://") {
		return errors.New("production Kubernetes configuration unavailable")
	}
	config.Timeout = 15 * time.Second
	httpClient, err := rest.HTTPClientFor(config)
	if err != nil {
		return errors.New("production Kubernetes transport unavailable")
	}
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client, err := dynamic.NewForConfigAndClient(config, httpClient)
	if err != nil {
		return errors.New("production Kubernetes client unavailable")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	r := releaser{client: client, log: logReader(httpClient, config.Host), out: os.Stdout, waits: waits{
		confirm: time.Minute, poll: 5 * time.Second, recover: 15 * time.Minute,
	}}
	return r.operateFirst(ctx, operation == releaseName)
}

// operateFirst ends the first of the two states that holds.
func (r releaser) operateFirst(ctx context.Context, release bool) error {
	err := r.operate(ctx, release)
	if !errors.Is(err, errNotStuck) {
		return err
	}
	laggingErr := r.operateLagging(ctx, release)
	if laggingErr == nil {
		return nil
	}
	return fmt.Errorf("%w; %w", err, laggingErr)
}

// operate confirms the stuck state twice, and with release set removes the
// waiting pod once and waits for the primary.
func (r releaser) operate(ctx context.Context, release bool) error {
	first, err := r.diagnose(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", errNotStuck, err)
	}
	// A healthy operator recreates a missing primary within seconds, so a state
	// that is unchanged after this pause does not resolve by itself.
	if err := pause(ctx, r.waits.confirm); err != nil {
		return err
	}
	second, err := r.diagnose(ctx)
	if err != nil {
		return fmt.Errorf("the state changed while it was checked, nothing changed: %w", err)
	}
	if first != second {
		return errors.New("the state changed while it was checked, nothing changed")
	}
	if _, err := fmt.Fprintf(r.out, "Stuck: %s has no pod and %s has waited unchanged for %s (placed on a server: %t, copy restarts: %d)\n",
		second.primary, second.waitingMember, r.waits.confirm, second.placedOnNode, second.copyRestarts); err != nil {
		return fmt.Errorf("report the state, nothing changed: %w", err)
	}
	if !release {
		return nil
	}

	grace := gracePeriod
	err = r.client.Resource(pods).Namespace(namespace).Delete(ctx, second.waitingMember, metav1.DeleteOptions{
		GracePeriodSeconds: &grace,
		Preconditions:      &metav1.Preconditions{UID: &second.waitingUID},
	})
	if err != nil {
		return fmt.Errorf("%w: remove the waiting pod: %w", errAfterWrite, err)
	}
	// A lost line must not stop the wait for the primary, only fail the run.
	_, reportErr := fmt.Fprintf(r.out, "Removed the waiting pod %s. Its claim is kept.\n", second.waitingMember)
	if err := errors.Join(r.awaitPrimary(ctx, second), reportErr); err != nil {
		return fmt.Errorf("%w: %w", errAfterWrite, err)
	}
	return nil
}

// diagnose returns the stuck state, or an error that names the first condition
// that does not hold. A failed read is always an error, never "absent".
func (r releaser) diagnose(ctx context.Context) (stuck, error) {
	var s stuck
	if err := r.checkOperator(ctx); err != nil {
		return s, err
	}
	cluster, err := r.client.Resource(clusters).Namespace(namespace).Get(ctx, database, metav1.GetOptions{})
	if err != nil {
		return s, fmt.Errorf("read the database: %w", err)
	}
	current, _, currentErr := unstructured.NestedString(cluster.Object, "status", "currentPrimary")
	target, _, targetErr := unstructured.NestedString(cluster.Object, "status", "targetPrimary")
	if currentErr != nil || targetErr != nil || current == "" || current != target ||
		cluster.GetUID() == "" || cluster.GetDeletionTimestamp() != nil {
		return s, errors.New("the database is being deleted or changing its primary")
	}
	annotations := cluster.GetAnnotations()
	if annotations["cnpg.io/hibernation"] == "on" || annotations["cnpg.io/reconciliationLoop"] == "disabled" {
		return s, errors.New("the database is stopped on purpose")
	}
	if fenced := annotations["cnpg.io/fencedInstances"]; fenced != "" && fenced != "[]" {
		return s, errors.New("a member is fenced on purpose")
	}
	// The operator lists a claim here when it will attach it to a new pod.
	dangling, _, err := unstructured.NestedStringSlice(cluster.Object, "status", "danglingPVC")
	if err != nil || !slices.Contains(dangling, current) {
		return s, errors.New("the operator does not offer the primary's claim for a new pod")
	}
	s.primary, s.cluster = current, cluster.GetUID()

	if pod, err := r.client.Resource(pods).Namespace(namespace).Get(ctx, current, metav1.GetOptions{}); err == nil {
		if pod.GetDeletionTimestamp() != nil {
			return s, errors.New("the primary's pod is still being removed; its server must return or be replaced first")
		}
		return s, errors.New("the primary still has a pod")
	} else if !apierrors.IsNotFound(err) {
		return s, fmt.Errorf("read the primary's pod: %w", err)
	}
	if err := r.checkPrimaryVolume(ctx, &s); err != nil {
		return s, err
	}
	return s, r.checkWaitingMember(ctx, &s)
}

func (r releaser) checkOperator(ctx context.Context) error {
	operator, err := read[appsv1.Deployment](ctx, r.client.Resource(deployments).Namespace(operatorNamespace), operatorName)
	if err != nil {
		return fmt.Errorf("read the database operator: %w", err)
	}
	containers := operator.Spec.Template.Spec.Containers
	if len(containers) != 1 || strings.Split(containers[0].Image, "@")[0] != operatorImage {
		return errors.New("the database operator is not the rehearsed version")
	}
	if operator.Status.ReadyReplicas < 1 {
		return errors.New("the database operator is not ready")
	}
	return nil
}

// checkPrimaryVolume requires the volume the primary will be recreated from.
func (r releaser) checkPrimaryVolume(ctx context.Context, s *stuck) error {
	claim, err := read[corev1.PersistentVolumeClaim](ctx, r.client.Resource(claims).Namespace(namespace), s.primary)
	if err != nil {
		return fmt.Errorf("read the primary's claim: %w", err)
	}
	owner := metav1.GetControllerOf(claim)
	if owner == nil || owner.UID != s.cluster {
		return errors.New("the primary's claim does not belong to this database")
	}
	if claim.DeletionTimestamp != nil || claim.Status.Phase != corev1.ClaimBound || claim.Spec.VolumeName == "" ||
		claim.Labels["cnpg.io/cluster"] != database || claim.Labels["cnpg.io/instanceName"] != s.primary ||
		claim.Labels["cnpg.io/instanceRole"] != "primary" || claim.Annotations["cnpg.io/pvcStatus"] != "ready" {
		return errors.New("the primary's claim is not intact")
	}
	volume, err := read[corev1.PersistentVolume](ctx, r.client.Resource(volumes), claim.Spec.VolumeName)
	if err != nil {
		return fmt.Errorf("read the primary's volume: %w", err)
	}
	if volume.DeletionTimestamp != nil || volume.Status.Phase != corev1.VolumeBound ||
		volume.Spec.ClaimRef == nil || volume.Spec.ClaimRef.UID != claim.UID {
		return errors.New("the primary's volume is not intact")
	}
	s.claim, s.volume = claim.UID, volume.UID
	return nil
}

// checkWaitingMember requires exactly one other member, Pending, that is either
// without a server or has not finished its first copy.
func (r releaser) checkWaitingMember(ctx context.Context, s *stuck) error {
	members, err := r.client.Resource(pods).Namespace(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "cnpg.io/cluster=" + database + ",cnpg.io/podRole=instance",
	})
	if err != nil {
		return fmt.Errorf("read the members: %w", err)
	}
	if members.GetContinue() != "" || len(members.Items) != 1 {
		return errors.New("there is not exactly one other member")
	}
	var pod corev1.Pod
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(members.Items[0].Object, &pod); err != nil {
		return fmt.Errorf("read the other member: %w", err)
	}
	owner := metav1.GetControllerOf(&pod)
	if pod.Name == s.primary || pod.UID == "" || pod.DeletionTimestamp != nil || owner == nil || owner.UID != s.cluster {
		return errors.New("the other member is not a waiting member of this database")
	}
	if pod.Status.Phase != corev1.PodPending {
		return errors.New("the other member is not waiting")
	}
	// A member with a finished copy can be stuck in the same way, but the operator
	// could promote it while the primary still recovers, and the latest writes
	// would be lost. That case needs a person, so it refuses.
	claim, err := read[corev1.PersistentVolumeClaim](ctx, r.client.Resource(claims).Namespace(namespace), pod.Name)
	if err != nil {
		return fmt.Errorf("read the other member's claim: %w", err)
	}
	if claim.Labels["cnpg.io/cluster"] != database || claim.Labels["cnpg.io/instanceRole"] == "primary" ||
		claim.DeletionTimestamp != nil {
		return errors.New("the other member's claim is not that of a waiting member")
	}
	if claim.Annotations["cnpg.io/pvcStatus"] != "initializing" {
		return errors.New("the other member may hold a finished copy; this needs a person")
	}
	s.waitingMember, s.waitingUID, s.placedOnNode = pod.Name, pod.UID, pod.Spec.NodeName != ""
	if !s.placedOnNode {
		return nil
	}
	for _, status := range pod.Status.InitContainerStatuses {
		if status.Name != copyContainer {
			continue
		}
		if status.State.Terminated != nil && status.State.Terminated.ExitCode == 0 {
			return errors.New("the other member has finished its first copy")
		}
		s.copyRestarts = status.RestartCount
		return nil
	}
	return errors.New("the other member is not making its first copy")
}

// awaitPrimary waits until the primary is ready on the volume it had before.
func (r releaser) awaitPrimary(ctx context.Context, before stuck) error {
	ctx, cancel := context.WithTimeout(ctx, r.waits.recover)
	defer cancel()
	for {
		pod, err := read[corev1.Pod](ctx, r.client.Resource(pods).Namespace(namespace), before.primary)
		if err == nil && ready(pod) {
			after := stuck{primary: before.primary, cluster: before.cluster}
			if err := r.checkPrimaryVolume(ctx, &after); err != nil {
				if pause(ctx, r.waits.poll) == nil {
					continue
				}
				return fmt.Errorf("the primary is ready but its volume could not be verified: %w", err)
			}
			if after.claim != before.claim || after.volume != before.volume {
				return errors.New("the primary is ready on another volume")
			}
			_, err := fmt.Fprintf(r.out, "The primary %s is ready on its own volume. Now test a real sign-in, and make room for the second member before the next restart.\n", before.primary)
			return err
		}
		if err := pause(ctx, r.waits.poll); err != nil {
			return errors.New("the waiting pod was removed, but the primary is not ready yet; recovery can still be running")
		}
	}
}

// read gets one object and converts it to its typed form.
func read[T any](ctx context.Context, resource dynamic.ResourceInterface, name string) (*T, error) {
	object, err := resource.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	var typed T
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, &typed); err != nil {
		return nil, err
	}
	return &typed, nil
}

func ready(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp != nil {
		return false
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

func pause(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
