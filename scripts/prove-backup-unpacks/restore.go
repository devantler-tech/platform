package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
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

	stepTimeout    = 5 * time.Minute
	cleanupTimeout = 6 * time.Minute
)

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
	for _, name := range []string{sourceNamespace, copyNamespace} {
		if err := clearLeftover(ctx, kube, name); err != nil {
			return err
		}
	}

	name := fmt.Sprintf("%s%d", restorePrefix, now.Unix())
	proof := &restoreProof{kube: kube, name: name}
	defer func() { err = errors.Join(err, proof.cleanUp(ctx)) }()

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
		if _, err := waitFor(ctx, p.kube, step.resource, step.space, created.GetName(), step.ready); err != nil {
			return err
		}
	}
	return nil
}

func (p *restoreProof) backUp(ctx context.Context) error {
	_, err := p.kube.Resource(backups).Namespace(veleroNamespace).Create(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "velero.io/v1", "kind": "Backup",
		"metadata": map[string]any{"name": p.name, "namespace": veleroNamespace, "labels": map[string]any{proofLabel: "true"}},
		// The volume settings are those of the velero-daily-full schedule.
		"spec": map[string]any{
			"includedNamespaces":       []any{sourceNamespace},
			"includedResources":        []any{"namespaces", "serviceaccounts", "persistentvolumeclaims", "persistentvolumes", "pods"},
			"defaultVolumesToFsBackup": true,
			"snapshotMoveData":         true,
			"resourcePolicy":           map[string]any{"kind": "configmap", "name": "velero-daily-volume-policies"},
			"storageLocation":          "default",
			// Velero removes it by itself if this run is killed.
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
		"apiVersion": "velero.io/v1", "kind": "Restore",
		"metadata": map[string]any{"name": p.name, "namespace": veleroNamespace, "labels": map[string]any{proofLabel: "true"}},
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
	if _, err := waitFor(ctx, p.kube, pods, copyNamespace, readerName, podReady); err != nil {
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
	done, err := waitFor(ctx, p.kube, operation, veleroNamespace, p.name, func(current *unstructured.Unstructured) (bool, error) {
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

// cleanUp removes only what this run made. It looks the objects up by name: a
// run can be cancelled after Velero got a request and before the answer came.
// It tries every step, so one failure does not leave the rest behind.
func (p *restoreProof) cleanUp(ctx context.Context) error {
	// The caller's time may be used up; the cleanup still has to happen.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	var failures []error
	restored, err := p.kube.Resource(restores).Namespace(veleroNamespace).Get(ctx, p.name, metav1.GetOptions{})
	if err == nil {
		err = remove(ctx, p.kube, restored)
	}
	if !apierrors.IsNotFound(err) {
		failures = append(failures, err)
	}
	return errors.Join(append(failures,
		clearLeftover(ctx, p.kube, copyNamespace), clearLeftover(ctx, p.kube, sourceNamespace), p.removeBackup(ctx))...)
}

// removeBackup asks Velero to delete the backup with its data. Deleting the
// Backup object alone would leave the data, and Velero would bring it back.
func (p *restoreProof) removeBackup(ctx context.Context) error {
	backup, err := p.kube.Resource(backups).Namespace(veleroNamespace).Get(ctx, p.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the proof backup %s: %w", p.name, err)
	}
	// Velero refuses to delete a backup that still runs.
	if _, err := waitFor(ctx, p.kube, backups, veleroNamespace, p.name, func(current *unstructured.Unstructured) (bool, error) {
		return settledRestore[phase(current)], nil
	}); err != nil {
		return err
	}
	_, err = p.kube.Resource(deleteRequests).Namespace(veleroNamespace).Create(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "velero.io/v1", "kind": "DeleteBackupRequest",
		"metadata": map[string]any{"name": p.name, "namespace": veleroNamespace, "labels": map[string]any{
			proofLabel: "true", "velero.io/backup-name": p.name, "velero.io/backup-uid": string(backup.GetUID()),
		}},
		"spec": map[string]any{"backupName": p.name},
	}}, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("ask Velero to delete the proof backup %s: %w", p.name, err)
	}
	return waitGone(ctx, p.kube, backups, veleroNamespace, p.name)
}

// clearLeftover removes a proof namespace and waits until its volumes are gone.
// It refuses a namespace that does not carry the proof label.
func clearLeftover(ctx context.Context, kube dynamic.Interface, name string) error {
	client := kube.Resource(namespaces)
	current, err := client.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read namespace %s: %w", name, err)
	}
	if current.GetLabels()[proofLabel] != "true" {
		return fmt.Errorf("namespace %s exists and does not belong to this proof", name)
	}
	uid := current.GetUID()
	err = client.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("remove namespace %s: %w", name, err)
	}
	if err := waitGone(ctx, kube, namespaces, "", name); err != nil {
		return err
	}
	return poll(ctx, "the volumes of namespace "+name+" to go", func(ctx context.Context) (bool, error) {
		list, err := kube.Resource(volumes).List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, err
		}
		for _, volume := range list.Items {
			if space, _, _ := unstructured.NestedString(volume.Object, "spec", "claimRef", "namespace"); space == name {
				return false, nil
			}
		}
		return true, nil
	})
}

func waitGone(ctx context.Context, kube dynamic.Interface, resource schema.GroupVersionResource, space, name string) error {
	return poll(ctx, resource.Resource+" "+name+" to go", func(ctx context.Context) (bool, error) {
		_, err := kube.Resource(resource).Namespace(space).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	})
}

// waitFor polls one object until done accepts it. An object that disappears, or
// an error from done, ends the wait.
func waitFor(ctx context.Context, kube dynamic.Interface, resource schema.GroupVersionResource, space, name string,
	done func(*unstructured.Unstructured) (bool, error),
) (*unstructured.Unstructured, error) {
	var last *unstructured.Unstructured
	var stop error
	err := poll(ctx, resource.Resource+" "+space+"/"+name, func(ctx context.Context) (bool, error) {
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
func poll(ctx context.Context, what string, check func(context.Context) (bool, error)) error {
	waiting, cancel := context.WithTimeout(ctx, stepTimeout)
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
			proofLabel:                                   "true",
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
	labels := map[string]any{proofLabel: "true"}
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
