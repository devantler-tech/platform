package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// image is what ClickHouse itself runs in production, by digest. It has bash and GNU tar.
	image = "ghcr.io/coroot/clickhouse@sha256:7a7bced745cb7975ce8b249da1e08192faf8adbcc24aae45060ccc6d7c9187a3"
	// coroot is the user and group that own all files of Coroot.
	coroot = int64(65534)
	// guard is the name of the rule that stops anybody else from making one of the claims.
	guard        = "coroot-move"
	guardMessage = "The volumes of Coroot are being moved, so a claim must name its volume"
	probe        = "data-coroot-move-probe"
)

//go:embed copy.sh
var copyScript string

func object(resource schema.GroupVersionResource, kind, name string, labels map[string]any, fields map[string]any) *unstructured.Unstructured {
	metadata := map[string]any{"name": name}
	if labels != nil {
		metadata["labels"] = labels
	}
	made := map[string]any{"apiVersion": resource.GroupVersion().String(), "kind": kind, "metadata": metadata}
	for key, value := range fields {
		made[key] = value
	}
	return &unstructured.Unstructured{Object: made}
}

// deadlineBefore is the time at which only so much is left of the run.
func deadlineBefore(ctx context.Context, left time.Duration) time.Time {
	deadline, set := ctx.Deadline()
	if !set {
		deadline = time.Now().Add(timeLimit)
	}
	return deadline.Add(-left)
}

// helper is a pod that only this program makes. Its settings are those of the pods of Coroot: the
// same user, no rights, a read-only root and no access to the cluster. It must run on a permanent
// worker, as the policy for Hetzner volumes requires, and backups leave it out.
func helper(name string, command, mounts, volumes []any) *unstructured.Unstructured {
	return object(pods, "Pod", name, map[string]any{mark: "helper", "velero.io/exclude-from-backup": "true"}, map[string]any{"spec": map[string]any{
		"restartPolicy": "Never", "automountServiceAccountToken": false, "enableServiceLinks": false,
		"activeDeadlineSeconds":         int64(copyLimit / time.Second),
		"terminationGracePeriodSeconds": int64(5),
		"nodeSelector":                  map[string]any{"platform.devantler.tech/baseline-worker": "true"},
		"securityContext": map[string]any{
			"runAsNonRoot": true, "runAsUser": coroot, "runAsGroup": coroot, "fsGroup": coroot,
			"fsGroupChangePolicy": "OnRootMismatch", "seccompProfile": map[string]any{"type": "RuntimeDefault"},
		},
		"volumes": volumes,
		"containers": []any{map[string]any{
			"name": "copy", "image": image, "command": command, "volumeMounts": mounts,
			"securityContext": map[string]any{
				"runAsNonRoot": true, "allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true,
				"capabilities": map[string]any{"drop": []any{"ALL"}}, "seccompProfile": map[string]any{"type": "RuntimeDefault"},
				"seLinuxOptions": map[string]any{},
			},
			"resources": map[string]any{
				"requests": map[string]any{"cpu": "250m", "memory": "128Mi"},
				"limits":   map[string]any{"cpu": "2", "memory": "512Mi"},
			},
		}},
	}})
}

func mount(name, path string, readOnly bool) map[string]any {
	return map[string]any{"name": name, "mountPath": path, "readOnly": readOnly}
}

func source(name, claim string, readOnly bool) map[string]any {
	return map[string]any{"name": name, "persistentVolumeClaim": map[string]any{"claimName": claim, "readOnly": readOnly}}
}

// prepare makes the five new volumes and writes to each, while Coroot still runs. A problem with
// the new storage, the image or the admission rules shows here and costs no standstill.
func (o operation) prepare(ctx context.Context, s *state) error {
	if err := o.clear(ctx); err != nil {
		return err
	}
	limited, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	var mounts, sources []any
	for i, one := range *s {
		name := one.name + temporary
		if one.filled != nil {
			// It is filled again, so until then its copy is not complete.
			if err := o.patch(ctx, volumes, *one.filled, map[string]any{"metadata": map[string]any{
				"uid": one.filled.GetUID(), "labels": map[string]any{mark: nil},
			}}); err != nil {
				return fmt.Errorf("forget the old copy for %s: %w", one.name, err)
			}
		}
		found, err := o.kube.Resource(claims).Namespace(space).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			found, err = o.kube.Resource(claims).Namespace(space).Create(ctx, object(claims, "PersistentVolumeClaim", name,
				map[string]any{mark: "temporary"}, map[string]any{"spec": map[string]any{
					"accessModes": []any{"ReadWriteOnce"}, "storageClassName": newClass, "volumeMode": "Filesystem",
					"resources": map[string]any{"requests": map[string]any{"storage": one.size}},
				}}), metav1.CreateOptions{})
		}
		if err != nil {
			return fmt.Errorf("make claim %s: %w", name, err)
		}
		// Its files are removed before the copy, so it must be one that this program made.
		if found.GetLabels()[mark] != "temporary" || text(*found, "spec", "storageClassName") != newClass {
			return fmt.Errorf("%w: claim %s was not made by this program", errFinal, name)
		}
		volume := "target-" + strconv.Itoa(i)
		mounts = append(mounts, mount(volume, "/"+volume, false))
		sources = append(sources, source(volume, name, false))
	}
	script := `set -eu; for target in /target-*; do touch "$target/.coroot-move"; rm "$target/.coroot-move"; done`
	if err := o.helpers(limited, helper("coroot-move-prepare", []any{"bash", "-c", script}, mounts, sources)); err != nil {
		return err
	}
	for i := range *s {
		one := &(*s)[i]
		claim, err := o.kube.Resource(claims).Namespace(space).Get(ctx, one.name+temporary, metav1.GetOptions{})
		if err != nil {
			return err
		}
		volume, err := o.kube.Resource(volumes).Get(ctx, text(*claim, "spec", "volumeName"), metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("read the new volume for %s: %w", one.name, err)
		}
		want, wantErr := bytes(one.size)
		has, hasErr := bytes(text(*volume, "spec", "capacity", "storage"))
		if err := errors.Join(wantErr, hasErr); err != nil {
			return err
		}
		if text(*volume, "spec", "csi", "driver") != newDriver || text(*volume, "spec", "claimRef", "uid") != string(claim.GetUID()) ||
			text(*volume, "spec", "persistentVolumeReclaimPolicy") != "Retain" || has < want {
			return fmt.Errorf("the new volume for %s is not a kept one of the same size on Longhorn", one.name)
		}
		one.filled, one.handle = volume, text(*volume, "spec", "csi", "volumeHandle")
	}
	return nil
}

// helpers starts pods, waits until each has done its work, and removes them.
func (o operation) helpers(ctx context.Context, made ...*unstructured.Unstructured) error {
	for _, pod := range made {
		if _, err := o.kube.Resource(pods).Namespace(space).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("start %s: %w", pod.GetName(), err)
		}
	}
	err := o.until(ctx, func() error {
		for _, pod := range made {
			now, err := o.kube.Resource(pods).Namespace(space).Get(ctx, pod.GetName(), metav1.GetOptions{})
			if apierrors.IsNotFound(err) || err == nil && text(*now, "status", "phase") == "Failed" {
				return fmt.Errorf("%w: %s did not end well, its log names the check", errFinal, pod.GetName())
			}
			if err != nil {
				return err
			}
			if text(*now, "status", "phase") != "Succeeded" {
				return fmt.Errorf("%s still runs", pod.GetName())
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return o.clear(ctx)
}

// clear removes the helpers, also those of an earlier run.
func (o operation) clear(ctx context.Context) error {
	return o.until(ctx, func() error {
		left, err := o.remove(ctx)
		if err == nil && left > 0 {
			err = fmt.Errorf("%d helpers still end", left)
		}
		return err
	})
}

func (o operation) remove(ctx context.Context) (int, error) {
	list, err := o.kube.Resource(pods).Namespace(space).List(ctx, metav1.ListOptions{LabelSelector: mark + "=helper"})
	if err != nil {
		return 0, fmt.Errorf("list the helpers: %w", err)
	}
	for _, pod := range list.Items {
		if err := o.delete(ctx, pods, pod); err != nil {
			return 0, err
		}
	}
	return len(list.Items), nil
}

// delete removes exactly the object that was read, in the state in which it was read.
func (o operation) delete(ctx context.Context, resource schema.GroupVersionResource, item unstructured.Unstructured) error {
	if item.GetDeletionTimestamp() != nil {
		return nil
	}
	uid, version := item.GetUID(), item.GetResourceVersion()
	err := o.kube.Resource(resource).Namespace(item.GetNamespace()).Delete(ctx, item.GetName(),
		metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &version}})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("remove %s: %w", item.GetName(), err)
	}
	return nil
}

// running lists the pods of a program that have not ended.
func (o operation) running(ctx context.Context, one program) ([]unstructured.Unstructured, error) {
	selector := labels.Set{"app.kubernetes.io/managed-by": "coroot-operator", "app.kubernetes.io/part-of": "coroot", "app.kubernetes.io/component": one.part}
	if one == operator {
		selector = labels.Set{"app.kubernetes.io/name": operator.name}
	}
	list, err := o.kube.Resource(pods).Namespace(space).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return nil, fmt.Errorf("list the pods of %s: %w", one.name, err)
	}
	var found []unstructured.Unstructured
	for _, pod := range list.Items {
		if phase := text(pod, "status", "phase"); phase != "Succeeded" && phase != "Failed" {
			found = append(found, pod)
		}
	}
	return found, nil
}

func (o operation) scale(ctx context.Context, one program, copies int64) error {
	return o.until(ctx, func() error {
		item, err := o.kube.Resource(one.resource).Namespace(space).Get(ctx, one.name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) && one.resource == statefulSets {
			// The operator makes it again with the wanted number.
			return nil
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", one.name, err)
		}
		metadata := map[string]any{"uid": item.GetUID(), "resourceVersion": item.GetResourceVersion()}
		if one == operator {
			var value any
			if copies == 0 {
				value = "stopped"
			}
			metadata["annotations"] = map[string]any{mark: value}
		}
		if err := o.patch(ctx, one.resource, *item, map[string]any{"metadata": metadata, "spec": map[string]any{"replicas": copies}}); err != nil {
			return fmt.Errorf("set %s to %d: %w", one.name, copies, err)
		}
		return nil
	})
}

func (o operation) patch(ctx context.Context, resource schema.GroupVersionResource, item unstructured.Unstructured, change map[string]any) error {
	body, err := json.Marshal(change)
	if err != nil {
		return err
	}
	_, err = o.kube.Resource(resource).Namespace(item.GetNamespace()).Patch(ctx, item.GetName(), types.MergePatchType, body, metav1.PatchOptions{})
	return err
}

// stopped says whether a run stopped Coroot and did not start it again.
func (o operation) stopped(ctx context.Context) (bool, error) {
	item, err := o.kube.Resource(deployments).Namespace(space).Get(ctx, operator.name, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("read the operator: %w", err)
	}
	return item.GetAnnotations()[mark] == "stopped", nil
}

// still requires that Coroot has not run since it was stopped.
func (o operation) still(ctx context.Context) error {
	item, err := o.kube.Resource(deployments).Namespace(space).Get(ctx, operator.name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read the operator: %w", err)
	}
	if item.GetAnnotations()[mark] != "stopped" || count(*item, "spec", "replicas") != 0 {
		return errors.New("the operator was started again")
	}
	return o.ended(ctx, append([]program{operator}, moving...)...)
}

func (o operation) ended(ctx context.Context, programs ...program) error {
	for _, one := range programs {
		if left, err := o.running(ctx, one); err != nil {
			return err
		} else if len(left) > 0 {
			return fmt.Errorf("%s still runs", one.name)
		}
	}
	return nil
}

// stop ends the operator first, because it would start the others again.
func (o operation) stop(ctx context.Context) error {
	limited, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err := o.scale(limited, operator, 0); err != nil {
		return err
	}
	if err := o.until(limited, func() error { return o.ended(limited, operator) }); err != nil {
		return err
	}
	for _, one := range moving {
		if err := o.scale(limited, one, 0); err != nil {
			return err
		}
	}
	return o.until(limited, func() error { return o.ended(limited, moving...) })
}

// copy fills all five volumes at the same time. A copy may run on any permanent worker: the old
// volumes are free then, and all workers are in the location of the old volumes.
func (o operation) copy(ctx context.Context) error {
	var made []*unstructured.Unstructured
	for name := range owners {
		made = append(made, helper("coroot-move-"+strings.TrimPrefix(name, "data-coroot-"),
			[]any{"bash", "-c", copyScript, "copy", "/source", "/target", strconv.FormatInt(coroot, 10), "/proc/self/mountinfo"},
			[]any{mount("source", "/source", true), mount("target", "/target", false)},
			[]any{source("source", name, true), source("target", name+temporary, false)}))
	}
	return o.helpers(ctx, made...)
}

// record notes on each new volume that its copy is complete, and which old volume it came from.
func (o operation) record(ctx context.Context, s state) error {
	for _, one := range s {
		if err := o.patch(ctx, volumes, *one.filled, map[string]any{"metadata": map[string]any{
			"uid": one.filled.GetUID(), "labels": map[string]any{mark: one.name}, "annotations": map[string]any{previous: one.old},
		}}); err != nil {
			return fmt.Errorf("record the copy for %s: %w", one.name, err)
		}
	}
	return nil
}

// protect stops everybody else from making one of the claims: the operator and the StatefulSets
// never name a volume. So Coroot cannot start on an empty volume, also when this program is
// stopped hard in the middle and something starts the operator again.
func (o operation) protect(ctx context.Context) error {
	for _, made := range []struct {
		resource schema.GroupVersionResource
		item     *unstructured.Unstructured
	}{
		{policies, object(policies, "ValidatingAdmissionPolicy", guard, map[string]any{mark: "guard"}, map[string]any{"spec": map[string]any{
			"failurePolicy": "Fail",
			"matchConstraints": map[string]any{
				"namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": space}},
				"resourceRules": []any{map[string]any{
					"apiGroups": []any{""}, "apiVersions": []any{"v1"}, "operations": []any{"CREATE"}, "resources": []any{"persistentvolumeclaims"},
				}},
			},
			"validations": []any{map[string]any{
				"expression": "!object.metadata.name.startsWith('data-coroot-') || object.spec.?volumeName.orValue('') != ''",
				"message":    guardMessage,
			}},
		}})},
		{bindings, object(bindings, "ValidatingAdmissionPolicyBinding", guard, map[string]any{mark: "guard"}, map[string]any{"spec": map[string]any{
			"policyName": guard, "validationActions": []any{"Deny"},
		}})},
	} {
		if _, err := o.kube.Resource(made.resource).Create(ctx, made.item, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("protect the claims: %w", err)
		}
	}
	// Each API server learns of the rule by itself, so one refusal is not enough.
	limited, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	refused := 0
	return o.until(limited, func() error {
		_, err := o.kube.Resource(claims).Namespace(space).Create(limited, object(claims, "PersistentVolumeClaim", probe, nil, map[string]any{
			"spec": map[string]any{
				"accessModes": []any{"ReadWriteOnce"}, "storageClassName": newClass,
				"resources": map[string]any{"requests": map[string]any{"storage": "1Gi"}},
			},
		}), metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		if err == nil || !strings.Contains(err.Error(), guardMessage) {
			refused = 0
			return errors.Join(errors.New("the claims are not protected yet"), err)
		}
		if refused++; refused < 5 {
			return errors.New("the claims are not protected everywhere yet")
		}
		return nil
	})
}

func (o operation) unguard(ctx context.Context) error {
	for _, resource := range []schema.GroupVersionResource{bindings, policies} {
		if err := o.kube.Resource(resource).Delete(ctx, guard, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("remove the protection of the claims: %w", err)
		}
	}
	return nil
}

// swap gives the names of the old claims to the new volumes. It does not stop when the run is
// cancelled, and each step asks what is already done, so that a later run can go on.
func (o operation) swap(ctx context.Context, s state) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := uncancelled(ctx, swapLimit)
	defer cancel()
	settings, err := o.coroot(ctx)
	if err != nil {
		return err
	}
	if err := o.protect(ctx); err != nil {
		return err
	}
	if err := o.still(ctx); err != nil {
		return fmt.Errorf("the copies may be older than the files: %w", err)
	}
	// Their templates still name the old class, and cannot be changed. The operator makes them again.
	for _, one := range []program{server, clickhouse} {
		if err := o.gone(ctx, one.resource, one.name, func(unstructured.Unstructured) bool { return true }); err != nil {
			return err
		}
	}
	for _, one := range s {
		if err := o.rename(ctx, one, *settings); err != nil {
			return fmt.Errorf("give %s its new volume: %w", one.name, err)
		}
	}
	return nil
}

// gone deletes an object if it is the expected one, and waits until it is gone.
func (o operation) gone(ctx context.Context, resource schema.GroupVersionResource, name string, expected func(unstructured.Unstructured) bool) error {
	return o.until(ctx, func() error {
		item, err := o.kube.Resource(resource).Namespace(space).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if !expected(*item) {
			return fmt.Errorf("%w: %s is not what this program left", errFinal, name)
		}
		if err := o.delete(ctx, resource, *item); err != nil {
			return err
		}
		return fmt.Errorf("%s still ends", name)
	})
}

func (o operation) rename(ctx context.Context, one part, settings unstructured.Unstructured) error {
	if one.moved() {
		return nil
	}
	// The old volume must stay when its claim goes.
	old, err := o.kube.Resource(volumes).Get(ctx, one.old, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read the old volume: %w", err)
	}
	if text(*old, "spec", "persistentVolumeReclaimPolicy") != "Retain" || text(*old, "spec", "claimRef", "name") != one.name {
		return errors.New("the old volume would not be kept")
	}
	if err := o.gone(ctx, claims, one.name, func(claim unstructured.Unstructured) bool {
		return text(claim, "spec", "volumeName") == one.old
	}); err != nil {
		return err
	}
	if err := o.gone(ctx, claims, one.name+temporary, func(claim unstructured.Unstructured) bool {
		return claim.GetLabels()[mark] == "temporary" && text(claim, "spec", "volumeName") == one.filled.GetName()
	}); err != nil {
		return err
	}
	if err := o.until(ctx, func() error {
		volume, err := o.kube.Resource(volumes).Get(ctx, one.filled.GetName(), metav1.GetOptions{})
		if err != nil {
			return err
		}
		if text(*volume, "spec", "claimRef", "name") == one.name {
			return nil
		}
		return o.patch(ctx, volumes, *volume, map[string]any{
			"metadata": map[string]any{"uid": volume.GetUID(), "resourceVersion": volume.GetResourceVersion()},
			"spec": map[string]any{"claimRef": map[string]any{
				"apiVersion": "v1", "kind": "PersistentVolumeClaim", "namespace": space, "name": one.name, "uid": nil, "resourceVersion": nil,
			}},
		})
	}); err != nil {
		return err
	}
	// The labels and the owner are those that the operator gives. The backups go by the labels.
	claim := object(claims, "PersistentVolumeClaim", one.name, map[string]any{
		"app.kubernetes.io/managed-by": "coroot-operator", "app.kubernetes.io/part-of": "coroot", "app.kubernetes.io/component": owners[one.name].part,
	}, map[string]any{"spec": map[string]any{
		"accessModes": []any{"ReadWriteOnce"}, "storageClassName": newClass, "volumeMode": "Filesystem", "volumeName": one.filled.GetName(),
		"resources": map[string]any{"requests": map[string]any{"storage": one.size}},
	}})
	claim.SetAnnotations(map[string]string{previous: one.old})
	yes := true
	claim.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: settings.GetAPIVersion(), Kind: settings.GetKind(), Name: settings.GetName(), UID: settings.GetUID(), Controller: &yes, BlockOwnerDeletion: &yes,
	}})
	return o.until(ctx, func() error {
		if _, err := o.kube.Resource(claims).Namespace(space).Create(ctx, claim, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
		return o.bound(ctx, one)
	})
}

func (o operation) bound(ctx context.Context, one part) error {
	claim, err := o.kube.Resource(claims).Namespace(space).Get(ctx, one.name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if text(*claim, "spec", "volumeName") != one.filled.GetName() || text(*claim, "spec", "storageClassName") != newClass {
		return fmt.Errorf("%w: %s holds another volume than the copy", errFinal, one.name)
	}
	if text(*claim, "status", "phase") != "Bound" {
		return fmt.Errorf("%s is not bound yet", one.name)
	}
	return nil
}

// start sets all programs to their usual number. The operator does not do that for Prometheus. The
// operator comes last, because that also removes the mark by which a later run knows what to start.
func (o operation) start(ctx context.Context) error {
	var failed error
	for _, one := range []program{server, clickhouse, prometheus} {
		failed = errors.Join(failed, o.scale(ctx, one, one.copies))
	}
	if failed != nil {
		return failed
	}
	return o.scale(ctx, operator, operator.copies)
}

func (o operation) up(ctx context.Context) error {
	for _, one := range []program{operator, keeper, clickhouse, prometheus, server} {
		if err := o.complete(ctx, one); err != nil {
			return err
		}
	}
	return nil
}

// back starts Coroot on the old volumes, as long as all old claims are in place. The copies stay
// for the next run, which fills them again from the start.
func (o operation) back(ctx context.Context) error {
	ctx, cancel := uncancelled(ctx, startLimit)
	defer cancel()
	if err := o.until(ctx, func() error {
		// Only the claims count here. Whatever else is wrong must not keep Coroot down.
		for name := range owners {
			claim, err := o.kube.Resource(claims).Namespace(space).Get(ctx, name, metav1.GetOptions{})
			if err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			if err != nil || !(part{claim: claim}).untouched() {
				return fmt.Errorf("%w: %s has left its old volume, so start the workflow again to finish", errFinal, name)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	stopped, err := o.marked(ctx)
	if err != nil {
		return err
	}
	// A cancelled run gets only a few seconds. So everything is started before anything is waited for.
	if _, err := o.remove(ctx); err != nil && !stopped {
		return err
	}
	if stopped {
		if err := o.start(ctx); err != nil {
			return fmt.Errorf("start Coroot on the old volumes: %w", err)
		}
	}
	if err := errors.Join(o.clear(ctx), o.unguard(ctx)); err != nil {
		return err
	}
	if err := o.until(ctx, func() error { return o.up(ctx) }); err != nil {
		return fmt.Errorf("coroot was started on the old volumes, but: %w", err)
	}
	return nil
}

// marked says whether this program stopped the operator, as far as it can be read.
func (o operation) marked(ctx context.Context) (stopped bool, err error) {
	err = o.until(ctx, func() (err error) {
		stopped, err = o.stopped(ctx)
		return err
	})
	return stopped, err
}

// finish starts Coroot on the new volumes and requires that everything is complete.
func (o operation) finish(ctx context.Context) error {
	ctx, cancel := uncancelled(ctx, startLimit)
	defer cancel()
	stopped, err := o.marked(ctx)
	if err != nil {
		return err
	}
	if stopped {
		if err := o.start(ctx); err != nil {
			return fmt.Errorf("start Coroot on the new volumes: %w", err)
		}
	}
	if err := o.until(ctx, func() error { return o.verify(ctx) }); err != nil {
		return fmt.Errorf("the volumes are moved, but: %w", err)
	}
	return o.unguard(ctx)
}

// verify looks once whether Coroot is complete on the new volumes.
func (o operation) verify(ctx context.Context) error {
	s, err := o.state(ctx)
	if err != nil {
		return err
	}
	if !s.done() {
		return fmt.Errorf("%w: a claim is not on its new volume", errFinal)
	}
	for _, one := range s {
		if err := o.bound(ctx, one); err != nil {
			return err
		}
	}
	if err := o.up(ctx); err != nil {
		return err
	}
	for _, one := range []program{server, clickhouse} {
		set, err := o.kube.Resource(statefulSets).Namespace(space).Get(ctx, one.name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		templates, _, _ := unstructured.NestedSlice(set.Object, "spec", "volumeClaimTemplates")
		if len(templates) != 1 {
			return fmt.Errorf("%s has no template for its claims", one.name)
		}
		template, _ := templates[0].(map[string]any)
		if text(unstructured.Unstructured{Object: template}, "spec", "storageClassName") != newClass {
			return fmt.Errorf("%w: %s would still make claims on the old storage", errFinal, one.name)
		}
	}
	return o.healthy(ctx, s)
}
