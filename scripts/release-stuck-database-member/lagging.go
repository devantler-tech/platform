package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

// The second state this program ends: a former primary of kagent's database that
// cannot follow the new one. It asks for a part of the write-ahead log that the new
// primary has removed, and this database has no archive to fetch it from, so it
// never becomes ready. The operator waits for it and does nothing else meanwhile.
//
// The operator's own mark ends that: it removes the pod and its claim, and copies a
// new member from the primary. The mark is set only while the two other members are
// ready and on the same timeline. The old volume stays, because its reclaim policy
// must be Retain.
const (
	laggingNamespace = "kagent"
	laggingDatabase  = "kagent-db"
	laggingMembers   = 3
	databaseProcess  = "postgres"

	unrecoverableMark = "alpha.cnpg.io/unrecoverable"
	// A member that only starts slowly is ready well before this.
	laggingFor = 5 * time.Minute
)

// lagging identifies the state that was checked. Two equal values mean that the
// same member still cannot follow the same primary.
type lagging struct {
	cluster, pod, claim, volume types.UID
	member, primary, standby    string
}

// operateLagging confirms the state twice, and with release set marks the member
// once and waits until the database is complete again.
func (r releaser) operateLagging(ctx context.Context, release bool) error {
	first, err := r.diagnoseLagging(ctx)
	if err != nil {
		return fmt.Errorf("%s has no member that cannot follow, nothing changed: %w", laggingDatabase, err)
	}
	if err := pause(ctx, r.waits.confirm); err != nil {
		return err
	}
	second, err := r.diagnoseLagging(ctx)
	if err != nil {
		return fmt.Errorf("the state changed while it was checked, nothing changed: %w", err)
	}
	if first != second {
		return errors.New("the state changed while it was checked, nothing changed")
	}
	if _, err := fmt.Fprintf(r.out, "Cannot follow: %s asks for a log that %s has removed. %s is ready and follows.\n",
		second.member, second.primary, second.standby); err != nil {
		return fmt.Errorf("report the state, nothing changed: %w", err)
	}
	if !release {
		return nil
	}

	// The UID makes the API refuse a pod that was recreated meanwhile.
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"uid": second.pod, "annotations": map[string]string{unrecoverableMark: "true"},
	}})
	if err != nil {
		return fmt.Errorf("prepare the mark, nothing changed: %w", err)
	}
	_, err = r.client.Resource(pods).Namespace(laggingNamespace).
		Patch(ctx, second.member, types.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("%w: mark the member: %w", errAfterWrite, err)
	}
	_, reportErr := fmt.Fprintf(r.out, "Marked %s. The operator replaces it with a new copy; its old volume is kept.\n", second.member)
	if err := errors.Join(r.awaitComplete(ctx, second), reportErr); err != nil {
		return fmt.Errorf("%w: %w", errAfterWrite, err)
	}
	return nil
}

// diagnoseLagging returns the state, or an error that names the first condition that
// does not hold. A failed read is always an error.
func (r releaser) diagnoseLagging(ctx context.Context) (lagging, error) {
	var s lagging
	if err := r.checkOperator(ctx); err != nil {
		return s, err
	}
	cluster, err := r.client.Resource(clusters).Namespace(laggingNamespace).Get(ctx, laggingDatabase, metav1.GetOptions{})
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
	wanted, _, err := unstructured.NestedInt64(cluster.Object, "spec", "instances")
	if err != nil || wanted != laggingMembers {
		return s, errors.New("the database does not ask for three members")
	}
	s.cluster, s.primary = cluster.GetUID(), current

	members, err := r.laggingPods(ctx)
	if err != nil {
		return s, err
	}
	if len(members) != laggingMembers {
		return s, errors.New("there are not exactly three members")
	}
	for i := range members {
		pod := &members[i]
		owner := metav1.GetControllerOf(pod)
		if owner == nil || owner.UID != s.cluster || pod.UID == "" || pod.DeletionTimestamp != nil {
			return s, errors.New("a member is being removed or does not belong to this database")
		}
		switch {
		case !ready(pod):
			if s.member != "" {
				return s, errors.New("more than one member is not ready")
			}
			if pod.Name == s.primary {
				return s, errors.New("the primary is not ready")
			}
			if pod.Status.Phase != corev1.PodRunning || !unreadyFor(pod, laggingFor) {
				return s, errors.New("the member that is not ready may still be starting")
			}
			s.member, s.pod = pod.Name, pod.UID
		case pod.Name != s.primary:
			s.standby = pod.Name
		}
	}
	if s.member == "" {
		return s, errors.New("all members are ready")
	}
	if s.standby == "" {
		return s, errors.New("no other standby is ready")
	}
	if err := sameTimeline(cluster, s.primary, s.standby); err != nil {
		return s, err
	}
	if err := r.checkLaggingVolume(ctx, &s); err != nil {
		return s, err
	}

	log, err := r.log(ctx, laggingNamespace, s.member, databaseProcess)
	if err != nil {
		return s, fmt.Errorf("read the member's log: %w", err)
	}
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, "requested WAL segment") && strings.Contains(line, "has already been removed") {
			return s, nil
		}
	}
	return s, errors.New("the member does not report a removed log")
}

// sameTimeline requires that the operator sees both working members on one timeline,
// so the standby that stays holds what the primary holds.
func sameTimeline(cluster *unstructured.Unstructured, primary, standby string) error {
	first, found, err := unstructured.NestedInt64(cluster.Object, "status", "instancesReportedState", primary, "timeLineID")
	second, also, alsoErr := unstructured.NestedInt64(cluster.Object, "status", "instancesReportedState", standby, "timeLineID")
	if err != nil || alsoErr != nil || !found || !also || first == 0 || first != second {
		return errors.New("the two other members are not on the same timeline")
	}
	return nil
}

// checkLaggingVolume requires that the member's volume outlives its claim.
func (r releaser) checkLaggingVolume(ctx context.Context, s *lagging) error {
	claim, err := read[corev1.PersistentVolumeClaim](ctx, r.client.Resource(claims).Namespace(laggingNamespace), s.member)
	if err != nil {
		return fmt.Errorf("read the member's claim: %w", err)
	}
	owner := metav1.GetControllerOf(claim)
	if owner == nil || owner.UID != s.cluster || claim.UID == "" || claim.DeletionTimestamp != nil || claim.Spec.VolumeName == "" ||
		claim.Labels["cnpg.io/instanceName"] != s.member || claim.Labels["cnpg.io/instanceRole"] == "primary" {
		return errors.New("the member's claim is not that of a standby")
	}
	volume, err := read[corev1.PersistentVolume](ctx, r.client.Resource(volumes), claim.Spec.VolumeName)
	if err != nil {
		return fmt.Errorf("read the member's volume: %w", err)
	}
	if volume.UID == "" || volume.Spec.ClaimRef == nil || volume.Spec.ClaimRef.UID != claim.UID ||
		volume.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimRetain {
		return errors.New("the member's volume would not be kept")
	}
	s.claim, s.volume = claim.UID, volume.UID
	return nil
}

// awaitComplete waits until three members are ready and the old claim is gone.
func (r releaser) awaitComplete(ctx context.Context, before lagging) error {
	ctx, cancel := context.WithTimeout(ctx, r.waits.recover)
	defer cancel()
	for {
		complete, err := r.replaced(ctx, before)
		if err == nil && complete {
			_, err := fmt.Fprintf(r.out, "%s has %d ready members again, and the old one was replaced.\n", laggingDatabase, laggingMembers)
			return err
		}
		if err := pause(ctx, r.waits.poll); err != nil {
			return errors.New("the member was marked, but the database is not complete yet; the new copy can still be running")
		}
	}
}

func (r releaser) replaced(ctx context.Context, before lagging) (bool, error) {
	claim, err := read[corev1.PersistentVolumeClaim](ctx, r.client.Resource(claims).Namespace(laggingNamespace), before.member)
	if err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	if err == nil && claim.UID == before.claim {
		return false, nil
	}
	members, err := r.laggingPods(ctx)
	if err != nil || len(members) != laggingMembers {
		return false, err
	}
	for i := range members {
		if members[i].UID == before.pod || !ready(&members[i]) {
			return false, nil
		}
	}
	return true, nil
}

func (r releaser) laggingPods(ctx context.Context) ([]corev1.Pod, error) {
	list, err := r.client.Resource(pods).Namespace(laggingNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: "cnpg.io/cluster=" + laggingDatabase + ",cnpg.io/podRole=instance",
	})
	if err != nil {
		return nil, fmt.Errorf("read the members: %w", err)
	}
	if list.GetContinue() != "" {
		return nil, errors.New("the list of members is not complete")
	}
	members := make([]corev1.Pod, len(list.Items))
	for i := range list.Items {
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(list.Items[i].Object, &members[i]); err != nil {
			return nil, fmt.Errorf("read a member: %w", err)
		}
	}
	return members, nil
}

// logReader reads the last minute of a container's log, at most 1 MiB of it.
func logReader(client *http.Client, host string) func(ctx context.Context, namespace, pod, container string) (string, error) {
	return func(ctx context.Context, namespace, pod, container string) (string, error) {
		address, err := url.Parse(host)
		if err != nil {
			return "", errors.New("the API address is not valid")
		}
		address = address.JoinPath("api", "v1", "namespaces", namespace, "pods", pod, "log")
		address.RawQuery = url.Values{"container": {container}, "sinceSeconds": {"60"}}.Encode()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, address.String(), nil)
		if err != nil {
			return "", errors.New("the request is not valid")
		}
		response, err := client.Do(request)
		if err != nil {
			return "", errors.New("the API did not answer")
		}
		defer func() { _ = response.Body.Close() }()
		if response.StatusCode != http.StatusOK {
			return "", fmt.Errorf("the API answered %d", response.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		return string(body), err
	}
}

func unreadyFor(pod *corev1.Pod, d time.Duration) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionFalse && !condition.LastTransitionTime.IsZero() &&
				time.Since(condition.LastTransitionTime.Time) >= d
		}
	}
	return false
}
