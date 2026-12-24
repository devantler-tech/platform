package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
)

const (
	// Fixed names: Velero keeps one Kopia repository for each namespace it backs
	// up, so a new name each time would leave a new repository behind.
	sourceNamespace = "backup-restore-proof"
	copyNamespace   = "backup-restore-proof-copy"
	restorePrefix   = "backup-restore-proof-"
	restoreValue    = "restore" // of the proof label; the other mode's restores carry "true"
	claimName       = "data"
	writerName      = "writer"
	readerName      = "reader"

	payloadLines = 1 << 18
	proofImage   = "docker.io/library/busybox:1.38.0-musl@sha256:d08c8fa1bd2ff48a2e28bab531d5076edf66eed42730a526557206210ebe529c"
	// The same V2 engine and backup route as longhorn-v2, but this class deletes
	// its volume with the claim. longhorn-v2 retains it.
	proofStorageClass = "longhorn-backup-v2"
)

var (
	deleteRequests   = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "deletebackuprequests"}
	podVolumeBackups = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "podvolumebackups"}
	podVolumeCopies  = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "podvolumerestores"}
	pods             = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	claims           = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}
	volumes          = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumes"}

	stepTimeout = 5 * time.Minute
	// Velero gives up on a volume copy after volumeTimeout, and cancels one that
	// never started about six minutes later. If a stuck operation still outlasts
	// this, the run fails and removes nothing; the next run clears it.
	settleTimeout  = 10 * time.Minute
	goneTimeout    = 5 * time.Minute
	cleanupTimeout = 16 * time.Minute
)

// volumeTimeout replaces Velero's four hours. Velero does one restore at a time,
// so a stuck proof would hold up a real recovery for that long.
const volumeTimeout = "4m"

// proveRestore shows that a backup gives the data back. It writes a file with
// known content to a new volume, backs the namespace up as the nightly schedule
// does, restores it into a second namespace, and has the restored pod compare
// the content. The writer is left out of the backup, so only the restore can put
// the file on the second volume. Everything it made is removed afterwards.
func proveRestore(ctx context.Context, kube dynamic.Interface, now time.Time) (err error) {
	if err := outsideNightlyWindow(now); err != nil {
		return err
	}
	if _, err := settledNightlies(ctx, kube); err != nil {
		return err
	}
	if err := sweep(ctx, kube); err != nil {
		return fmt.Errorf("clear an earlier proof: %w", err)
	}

	name := fmt.Sprintf("%s%d", restorePrefix, now.Unix())
	proof := &restoreProof{kube: kube, name: name}
	defer func() {
		// The caller's time may be used up; the cleanup still has to happen.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		err = errors.Join(err, sweep(cleanup, kube))
	}()

	if err := proof.seed(ctx); err != nil {
		return err
	}
	if err := proof.backUp(ctx); err != nil {
		return err
	}
	return proof.restore(ctx)
}

type restoreProof struct {
	kube dynamic.Interface
	name string
}

func (p *restoreProof) metadata() map[string]any {
	return map[string]any{
		"name": p.name, "namespace": veleroNamespace, "labels": map[string]any{proofLabel: restoreValue},
		"annotations": map[string]any{"velero.io/pod-volume-timeout": volumeTimeout},
	}
}

func (p *restoreProof) seed(ctx context.Context) error {
	// The reader starts after the writer has finished, so it never sees half a file.
	objects := []struct {
		resource schema.GroupVersionResource
		space    string
		object   map[string]any
		ready    func(*unstructured.Unstructured) (bool, error)
	}{
		{namespaces, "", proofNamespace(), nil},
		{claims, sourceNamespace, proofClaim(), nil},
		{pods, sourceNamespace, proofPod(p.name, writerName), podSucceeded},
		{pods, sourceNamespace, proofPod(p.name, readerName), podReady},
	}
	for _, step := range objects {
		created, err := p.kube.Resource(step.resource).Namespace(step.space).Create(ctx,
			&unstructured.Unstructured{Object: step.object}, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("create %s %s: %w", step.resource.Resource, step.object["metadata"].(map[string]any)["name"], err)
		}
		if step.ready == nil {
			continue
		}
		if _, err := waitFor(ctx, p.kube, step.resource, step.space, created.GetName(), stepTimeout, step.ready); err != nil {
			return err
		}
	}
	return nil
}

func (p *restoreProof) backUp(ctx context.Context) error {
	_, err := p.kube.Resource(backups).Namespace(veleroNamespace).Create(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "velero.io/v1", "kind": "Backup", "metadata": p.metadata(),
		// The volume settings are those of the velero-daily-full schedule.
		"spec": map[string]any{
			"includedNamespaces":       []any{sourceNamespace},
			"includedResources":        []any{"namespaces", "serviceaccounts", "persistentvolumeclaims", "persistentvolumes", "pods"},
			"defaultVolumesToFsBackup": true,
			"snapshotMoveData":         true,
			"resourcePolicy":           map[string]any{"kind": "configmap", "name": "velero-daily-volume-policies"},
			"storageLocation":          "default",
			// If this run is killed, the next one removes it, or Velero does at
			// its next weekly pass over expired backups.
			"ttl": "2h0m0s",
		},
	}}, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("create the proof backup: %w", err)
	}
	return p.settle(ctx, backups, podVolumeBackups, "velero.io/backup-name="+p.name)
}

func (p *restoreProof) restore(ctx context.Context) error {
	_, err := p.kube.Resource(restores).Namespace(veleroNamespace).Create(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "velero.io/v1", "kind": "Restore", "metadata": p.metadata(),
		"spec": map[string]any{
			"backupName":             p.name,
			"includedNamespaces":     []any{sourceNamespace},
			"namespaceMapping":       map[string]any{sourceNamespace: copyNamespace},
			"existingResourcePolicy": "none",
		},
	}}, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("create the proof restore: %w", err)
	}
	if err := p.settle(ctx, restores, podVolumeCopies, "velero.io/restore-name="+p.name); err != nil {
		return err
	}
	// Ready means that the restored pod found the exact content on its volume.
	if _, err := waitFor(ctx, p.kube, pods, copyNamespace, readerName, stepTimeout, podReady); err != nil {
		return fmt.Errorf("the restored data is not proven: %w", err)
	}
	source, err := boundVolume(ctx, p.kube, sourceNamespace)
	if err != nil {
		return err
	}
	restored, err := boundVolume(ctx, p.kube, copyNamespace)
	if err != nil {
		return err
	}
	if source == restored {
		return errors.New("the restored claim uses the original volume")
	}
	return nil
}

// settle waits for a Velero operation and requires a clean result with exactly
// one completed file copy of the proof volume.
func (p *restoreProof) settle(ctx context.Context, operation, copies schema.GroupVersionResource, selector string) error {
	done, err := waitFor(ctx, p.kube, operation, veleroNamespace, p.name, settleTimeout, func(current *unstructured.Unstructured) (bool, error) {
		return settledRestore[phase(current)], nil
	})
	if err != nil {
		return err
	}
	failed, _, _ := unstructured.NestedInt64(done.Object, "status", "errors")
	warned, _, _ := unstructured.NestedInt64(done.Object, "status", "warnings")
	reason, _, _ := unstructured.NestedString(done.Object, "status", "failureReason")
	invalid, _, _ := unstructured.NestedStringSlice(done.Object, "status", "validationErrors")
	fmt.Printf("%s=%s phase=%s errors=%d warnings=%d reason=%q validation=%q\n",
		operation.Resource, p.name, phase(done), failed, warned, reason, invalid)
	// Warnings are only printed: the content is compared separately.
	if phase(done) != "Completed" || failed != 0 {
		return fmt.Errorf("the proof did not complete cleanly in %s; the Velero log names the cause", operation.Resource)
	}
	list, err := p.kube.Resource(copies).Namespace(veleroNamespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return fmt.Errorf("list %s: %w", copies.Resource, err)
	}
	if len(list.Items) != 1 || phase(&list.Items[0]) != "Completed" {
		return fmt.Errorf("want one completed volume copy in %s, found %d", copies.Resource, len(list.Items))
	}
	return nil
}

// sweep removes everything a proof has made, in this run or an earlier one, and
// waits until it is gone. It asks for every removal before it waits for any, so
// one slow step does not keep the rest from being asked for.
func sweep(ctx context.Context, kube dynamic.Interface) error {
	// Velero refuses to delete a backup that still runs. And if the pod goes
	// away under a running restore, that restore keeps waiting for it and holds
	// up every other restore in the cluster.
	var backupsMade, restoresMade, spaces []unstructured.Unstructured
	var foreign error
	err := poll(ctx, "the proof's Velero operations to end", settleTimeout, func(ctx context.Context) (ended bool, err error) {
		if backupsMade, err = proofObjects(ctx, kube, backups); err != nil {
			return false, err
		}
		if restoresMade, err = proofObjects(ctx, kube, restores); err != nil {
			return false, err
		}
		spaces = nil
		for _, name := range []string{copyNamespace, sourceNamespace} {
			space, err := kube.Resource(namespaces).Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return false, fmt.Errorf("read namespace %s: %w", name, err)
			}
			if space.GetLabels()[proofLabel] != restoreValue {
				foreign = fmt.Errorf("namespace %s exists and does not belong to this proof", name)
				return true, nil
			}
			spaces = append(spaces, *space)
		}
		for _, object := range slices.Concat(backupsMade, restoresMade) {
			if !settledBackup[phase(&object)] {
				return false, nil
			}
		}
		return true, nil
	})
	if foreign != nil {
		return foreign
	}
	if err != nil {
		return fmt.Errorf("nothing is removed, the next run does it: %w", err)
	}

	var failures []error
	for _, object := range restoresMade {
		failures = append(failures, requestDeletion(ctx, kube.Resource(restores).Namespace(veleroNamespace), &object))
	}
	for _, object := range spaces {
		failures = append(failures, requestDeletion(ctx, kube.Resource(namespaces), &object))
	}
	for _, object := range backupsMade {
		failures = append(failures, requestBackupDeletion(ctx, kube, &object))
	}

	var left []string
	err = poll(ctx, "the proof's objects to go", goneTimeout, func(ctx context.Context) (bool, error) {
		found, err := remaining(ctx, kube)
		if err == nil {
			left = found
		}
		return err == nil && len(found) == 0, err
	})
	if err != nil {
		failures = append(failures, fmt.Errorf("still present: %s: %w%s", strings.Join(left, ", "), err, refusedDeletions(ctx, kube)))
	}
	return errors.Join(failures...)
}

// proofObjects lists the backups or restores of this proof.
func proofObjects(ctx context.Context, kube dynamic.Interface, resource schema.GroupVersionResource) ([]unstructured.Unstructured, error) {
	list, err := kube.Resource(resource).Namespace(veleroNamespace).List(ctx, metav1.ListOptions{LabelSelector: proofLabel + "=" + restoreValue})
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", resource.Resource, err)
	}
	return list.Items, nil
}

func requestDeletion(ctx context.Context, client dynamic.ResourceInterface, object *unstructured.Unstructured) error {
	uid := object.GetUID()
	err := client.Delete(ctx, object.GetName(), metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("remove %s %s: %w", object.GetKind(), object.GetName(), err)
	}
	return nil
}

// requestBackupDeletion asks Velero to delete the backup with its data. Deleting
// the Backup object alone would leave the data, and Velero would bring it back.
func requestBackupDeletion(ctx context.Context, kube dynamic.Interface, backup *unstructured.Unstructured) error {
	_, err := kube.Resource(deleteRequests).Namespace(veleroNamespace).Create(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "velero.io/v1", "kind": "DeleteBackupRequest",
		"metadata": map[string]any{"generateName": backup.GetName() + "-", "namespace": veleroNamespace, "labels": map[string]any{
			proofLabel: restoreValue, "velero.io/backup-name": backup.GetName(), "velero.io/backup-uid": string(backup.GetUID()),
		}},
		"spec": map[string]any{"backupName": backup.GetName()},
	}}, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("ask Velero to delete backup %s: %w", backup.GetName(), err)
	}
	return nil
}

// refusedDeletions says why Velero did not delete a backup, if it said so.
func refusedDeletions(ctx context.Context, kube dynamic.Interface) string {
	list, err := kube.Resource(deleteRequests).Namespace(veleroNamespace).List(ctx, metav1.ListOptions{LabelSelector: proofLabel + "=" + restoreValue})
	if err != nil {
		return ""
	}
	var reasons []string
	for _, request := range list.Items {
		given, _, _ := unstructured.NestedStringSlice(request.Object, "status", "errors")
		reasons = append(reasons, given...)
	}
	if len(reasons) == 0 {
		return ""
	}
	return "; Velero refused: " + strings.Join(reasons, "; ")
}

// remaining names what a proof has left. It looks for the volumes even when
// their namespace is gone: a volume can outlive it.
func remaining(ctx context.Context, kube dynamic.Interface) ([]string, error) {
	var left []string
	for _, resource := range []schema.GroupVersionResource{backups, restores} {
		objects, err := proofObjects(ctx, kube, resource)
		if err != nil {
			return nil, err
		}
		for _, object := range objects {
			left = append(left, resource.Resource+" "+object.GetName())
		}
	}
	for _, name := range []string{copyNamespace, sourceNamespace} {
		_, err := kube.Resource(namespaces).Get(ctx, name, metav1.GetOptions{})
		if err == nil {
			left = append(left, "namespace "+name)
		} else if !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("read namespace %s: %w", name, err)
		}
	}
	list, err := kube.Resource(volumes).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list volumes: %w", err)
	}
	for _, volume := range list.Items {
		space, _, _ := unstructured.NestedString(volume.Object, "spec", "claimRef", "namespace")
		if space == copyNamespace || space == sourceNamespace {
			left = append(left, "volume "+volume.GetName())
		}
	}
	return left, nil
}

// waitFor polls one object until done accepts it. An object that disappears, or
// an error from done, ends the wait.
func waitFor(ctx context.Context, kube dynamic.Interface, resource schema.GroupVersionResource, space, name string,
	timeout time.Duration, done func(*unstructured.Unstructured) (bool, error),
) (*unstructured.Unstructured, error) {
	var last *unstructured.Unstructured
	var stop error
	err := poll(ctx, resource.Resource+" "+space+"/"+name, timeout, func(ctx context.Context) (bool, error) {
		current, err := kube.Resource(resource).Namespace(space).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			stop = fmt.Errorf("%s %s/%s is gone", resource.Resource, space, name)
			return true, nil
		}
		if err != nil {
			return false, err
		}
		last = current
		finished, err := done(current)
		if err != nil {
			stop = err
			return true, nil
		}
		return finished, nil
	})
	if stop != nil {
		return nil, stop
	}
	return last, err
}

// poll repeats a check until it succeeds. One failed read does not end it: the
// last error is named only when the time runs out.
func poll(ctx context.Context, what string, timeout time.Duration, check func(context.Context) (bool, error)) error {
	waiting, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var last error
	err := wait.PollUntilContextCancel(waiting, pollInterval, true, func(ctx context.Context) (bool, error) {
		done, err := check(ctx)
		if err != nil {
			last = err
			return false, nil
		}
		last = nil
		return done, nil
	})
	if err != nil {
		return fmt.Errorf("wait for %s: %w", what, errors.Join(err, last))
	}
	return nil
}

func podSucceeded(pod *unstructured.Unstructured) (bool, error) {
	if phase(pod) == "Failed" {
		return false, fmt.Errorf("pod %s failed", pod.GetName())
	}
	return phase(pod) == "Succeeded", nil
}

func podReady(pod *unstructured.Unstructured) (bool, error) {
	if phase(pod) == "Failed" || phase(pod) == "Succeeded" {
		return false, fmt.Errorf("pod %s ended", pod.GetName())
	}
	conditions, _, _ := unstructured.NestedSlice(pod.Object, "status", "conditions")
	for _, condition := range conditions {
		if entry, ok := condition.(map[string]any); ok && entry["type"] == "Ready" {
			return entry["status"] == "True", nil
		}
	}
	return false, nil
}

func boundVolume(ctx context.Context, kube dynamic.Interface, space string) (string, error) {
	claim, err := kube.Resource(claims).Namespace(space).Get(ctx, claimName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("read the claim in %s: %w", space, err)
	}
	volume, _, _ := unstructured.NestedString(claim.Object, "spec", "volumeName")
	if volume == "" {
		return "", fmt.Errorf("the claim in %s has no volume", space)
	}
	return volume, nil
}

func proofNamespace() map[string]any {
	return map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{
		"name": sourceNamespace, "labels": map[string]any{
			proofLabel:                                   restoreValue,
			"pod-security.kubernetes.io/enforce":         "restricted",
			"pod-security.kubernetes.io/enforce-version": "latest",
		},
	}}
}

func proofClaim() map[string]any {
	return map[string]any{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": map[string]any{"name": claimName, "namespace": sourceNamespace},
		"spec": map[string]any{
			"accessModes": []any{"ReadWriteOnce"}, "storageClassName": proofStorageClass,
			"resources": map[string]any{"requests": map[string]any{"storage": "1Gi"}},
		},
	}
}

// proofPod is the pod that writes the content, or the one that keeps checking it.
func proofPod(token, name string) map[string]any {
	labels := map[string]any{proofLabel: restoreValue}
	container := map[string]any{
		"name": name, "image": proofImage,
		"securityContext": map[string]any{
			"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true,
			"capabilities": map[string]any{"drop": []any{"ALL"}},
		},
		"resources": map[string]any{
			"requests": map[string]any{"cpu": "10m", "memory": "16Mi"},
			"limits":   map[string]any{"memory": "64Mi"},
		},
		"volumeMounts": []any{map[string]any{"name": claimName, "mountPath": "/data"}},
	}
	spec := map[string]any{
		"automountServiceAccountToken": false,
		"restartPolicy":                "Never",
		"securityContext": map[string]any{
			"runAsNonRoot": true, "runAsUser": int64(65534), "runAsGroup": int64(65534), "fsGroup": int64(65534),
			"seccompProfile": map[string]any{"type": "RuntimeDefault"},
		},
		"containers": []any{container},
		"volumes":    []any{map[string]any{"name": claimName, "persistentVolumeClaim": map[string]any{"claimName": claimName}}},
	}
	if name == writerName {
		// The restored volume must get its content from the backup alone.
		labels["velero.io/exclude-from-backup"] = "true"
		container["command"] = []any{"sh", "-c", fmt.Sprintf("set -e; yes %s | head -n %d >/data/payload; sync", token, payloadLines)}
	} else {
		container["command"] = []any{"sh", "-c", "trap 'exit 0' TERM; while :; do sleep 5 & wait $!; done"}
		container["readinessProbe"] = map[string]any{
			"exec":          map[string]any{"command": []any{"sh", "-c", fmt.Sprintf("echo '%s  /data/payload' | sha256sum -c -", payloadSum(token))}},
			"periodSeconds": int64(5), "timeoutSeconds": int64(20),
		}
	}
	return map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": name, "namespace": sourceNamespace, "labels": labels},
		"spec":     spec,
	}
}

func payloadSum(token string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Repeat(token+"\n", payloadLines))))
}
