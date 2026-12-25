package main

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
)

const signInCopyWaiting = "CODEX_SIGN_IN_COPY=WAITING_FOR_ISOLATION"

var errSignInTransfer = errors.New("the guarded sign-in filesystem copy is unverified")

func (j *signInCopyJournal) copyRetainedSource(ctx context.Context, desired, fence object,
	roster []benchmarkAPIServer, epoch benchmarkAdmissionEpoch, disks []cnpgRecoveryDiskBinding) error {
	policy, gate, pod, err := j.createCopyAssets(ctx, desired, func(ctx context.Context) error {
		seen, err := j.proveCopyFence(ctx, fence, desired, roster)
		if err != nil || seen != epoch {
			return errors.Join(err, errSignInTransfer)
		}
		return nil
	})
	if err != nil {
		return err
	}
	var before recoveryCiliumDatapath
	var pv, volume benchmarkResource
	if err := waitReadyWithin(ctx, 4*time.Minute, func(ctx context.Context) error {
		current, err := j.readCopyPod(ctx, pod, desired)
		if err != nil {
			return err
		}
		if text(current, "status", "phase") != "Pending" ||
			text(signInCopyInitStatus(current), "state", "running", "startedAt") == "" ||
			!j.copyLogMatches(ctx, current, signInCopyWaiting) {
			return errSignInTransfer
		}
		pv, volume, err = j.readCopyStorage(ctx, disks)
		if err != nil {
			return err
		}
		if j.record.PV != (benchmarkResource{}) && j.record.PV != pv ||
			j.record.Volume != (benchmarkResource{}) && j.record.Volume != volume {
			return errors.Join(errReadinessTerminal, errSignInTransfer)
		}
		before, err = signInCopyIsolation.observe(ctx, j.c, current, policy, j.record.Run, j.record.Node)
		return err
	}); err != nil {
		return err
	}
	seen, err := j.proveCopyFence(ctx, fence, nil, roster)
	if err != nil || seen != epoch {
		return errors.Join(err, errSignInTransfer)
	}
	if err := j.advance(ctx, "isolation-and-storage-verified", func(r *signInCopyRecord) {
		r.PV, r.Volume = pv, volume
	}); err != nil {
		return err
	}
	current, err := j.readCopyPod(ctx, pod, desired)
	if err != nil {
		return err
	}
	afterProof, err := signInCopyIsolation.observe(ctx, j.c, current, policy, j.record.Run, j.record.Node)
	if err != nil || !sameStorageCopyIsolation(before, afterProof) {
		return errors.Join(err, errSignInTransfer)
	}
	if err := j.releaseCopyGate(ctx, gate); err != nil {
		return err
	}
	if err := j.proveWrittenCopy(ctx, pod, desired, policy, afterProof, disks); err != nil {
		return err
	}
	seen, err = j.proveCopyFence(ctx, fence, nil, roster)
	if err != nil || seen != epoch {
		return errors.Join(err, errSignInTransfer)
	}
	if err := j.advance(ctx, "copy-verified", nil); err != nil {
		return err
	}
	return j.finishCopy(ctx, fence, roster)
}

func matchesSignInCopyClaim(actual, desired object) bool {
	return recoveredNativeObject(actual, "v1", "PersistentVolumeClaim", signInCopyNamespace) &&
		text(actual, "metadata", "name") == signInCopyTarget && value(actual, "metadata", "ownerReferences") == nil &&
		text(actual, "metadata", "labels", "velero.io/exclude-from-backup") == "true" &&
		text(actual, "metadata", "annotations", signInCopyOwner) == text(desired, "metadata", "annotations", signInCopyOwner) &&
		text(actual, "metadata", "annotations", "kustomize.toolkit.fluxcd.io/prune") == "disabled" &&
		providerRWOFilesystem(actual) && text(actual, "spec", "storageClassName") == "longhorn-v2" &&
		text(actual, "spec", "resources", "requests", "storage") == signInCopySize &&
		value(actual, "spec", "dataSource") == nil && value(actual, "spec", "dataSourceRef") == nil
}

func (j *signInCopyJournal) createCopyAssets(ctx context.Context, spec object,
	provePodAdmission func(context.Context) error) (object, object, object, error) {
	r := j.record
	if (r.Phase != "fence-installed" && r.Phase != "target-reused") || provePodAdmission == nil {
		return nil, nil, nil, errSignInTransfer
	}
	wantClaim, wantPolicy, wantGate := signInCopyClaim(r.Run, r.Source),
		signInCopyIsolation.denyPolicy(r.Run, r.Source, signInCopyOwner), signInCopyGate(r.Run, r.Source)
	if r.Phase == "fence-installed" {
		if err := j.createCopyAsset(ctx, "target-create-requested", wantClaim,
			func(r *signInCopyRecord, id benchmarkResource) { r.Target = id }); err != nil {
			return nil, nil, nil, err
		}
	}
	target, err := j.c.get(ctx, "persistentvolumeclaim", signInCopyNamespace, signInCopyTarget, false)
	if err != nil || benchmarkIdentity(target) != j.record.Target || !matchesSignInCopyClaim(target, wantClaim) {
		return nil, nil, nil, errors.Join(err, errSignInTransfer)
	}
	// Storage admission reads all referenced claims. Qualify the exact Pod
	// against the recorded claim before creating any copy Pod or enabling it.
	if err := provePodAdmission(ctx); err != nil {
		return nil, nil, nil, err
	}
	steps := []struct {
		phase string
		asset object
		save  func(*signInCopyRecord, benchmarkResource)
	}{
		{"isolation-create-requested", wantPolicy, func(r *signInCopyRecord, id benchmarkResource) { r.Isolation = id }},
		{"gate-create-requested", wantGate, func(r *signInCopyRecord, id benchmarkResource) { r.Gate = id }},
		{"pod-create-requested", spec, func(r *signInCopyRecord, id benchmarkResource) { r.Pod = id }},
	}
	for _, step := range steps {
		if err := j.createCopyAsset(ctx, step.phase, step.asset, step.save); err != nil {
			return nil, nil, nil, err
		}
	}
	return j.readCreatedCopyAssets(ctx, wantPolicy, wantGate, spec)
}

func (j *signInCopyJournal) createCopyAsset(ctx context.Context, phase string, spec object,
	save func(*signInCopyRecord, benchmarkResource)) error {
	if err := j.advance(ctx, phase, nil); err != nil {
		return err
	}
	created, err := j.c.create(ctx, j.mutationSource(), spec)
	if err != nil || !recoveredNativeObject(created, text(spec, "apiVersion"), text(spec, "kind"), signInCopyNamespace) ||
		text(created, "metadata", "annotations", signInCopyOwner) != j.record.Run+":"+j.record.Source {
		return errors.Join(err, errSignInTransfer)
	}
	return j.advance(ctx, phase+"-confirmed", func(r *signInCopyRecord) {
		save(r, benchmarkIdentity(created))
	})
}

func (j signInCopyJournal) readCreatedCopyAssets(ctx context.Context, wantPolicy, wantGate, desired object) (object, object, object, error) {
	r := j.record
	policy, err := j.c.get(ctx, "ciliumnetworkpolicies.cilium.io", signInCopyNamespace, r.Isolation.Name, false)
	if err != nil || benchmarkIdentity(policy) != r.Isolation ||
		!reflect.DeepEqual(value(policy, "spec"), value(wantPolicy, "spec")) {
		return nil, nil, nil, errors.Join(err, errSignInTransfer)
	}
	gate, err := j.c.get(ctx, "configmap", signInCopyNamespace, r.Gate.Name, false)
	if err != nil || !j.matchesGate(gate, text(wantGate, "data", "state")) {
		return nil, nil, nil, errors.Join(err, errSignInTransfer)
	}
	pod, err := j.readCopyPod(ctx, object{"metadata": object{
		"name": r.Pod.Name, "namespace": r.Pod.Namespace, "uid": r.Pod.UID,
	}}, desired)
	return policy, gate, pod, err
}

func (j signInCopyJournal) copyLogMatches(ctx context.Context, pod object, expected string) bool {
	raw, err := j.c.kubectl(ctx, nil, "logs", text(pod, "metadata", "name"), "--namespace="+signInCopyNamespace, "--container=copy")
	return err == nil && strings.TrimSpace(string(raw)) == expected
}

func signInCopyInitStatus(pod object) object {
	statuses, _ := value(pod, "status", "initContainerStatuses").([]any)
	if len(statuses) != 1 {
		return nil
	}
	status, _ := statuses[0].(object)
	if text(status, "name") != "copy" || text(status, "imageID") != signInCopyImage || value(status, "restartCount") != float64(0) {
		return nil
	}
	return status
}

func (j signInCopyJournal) readCopyPod(ctx context.Context, earlier, desired object) (object, error) {
	pod, err := j.c.get(ctx, "pod", signInCopyNamespace, j.record.Pod.Name, false)
	if err != nil {
		return nil, err
	}
	expected, err := j.c.expectedCopyPodTopology(ctx, pod, desired, j.record.Node)
	if err != nil || benchmarkIdentity(pod) != j.record.Pod ||
		!matchStorageCopyVolumePod(pod, earlier, expected, signInCopyNamespace, signInCopyOwner) ||
		text(pod, "spec", "dnsPolicy") != text(desired, "spec", "dnsPolicy") ||
		!reflect.DeepEqual(value(pod, "spec", "dnsConfig"), value(desired, "spec", "dnsConfig")) ||
		text(pod, "status", "phase") == "Failed" {
		return nil, errors.Join(errReadinessTerminal, errSignInTransfer)
	}
	return pod, nil
}

func (j *signInCopyJournal) proveWrittenCopy(ctx context.Context, pod, spec, policy object,
	before recoveryCiliumDatapath, disks []cnpgRecoveryDiskBinding) error {
	return waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		seen, err := j.readCopyPod(ctx, pod, spec)
		if err != nil {
			return err
		}
		if text(seen, "status", "phase") != "Running" || !ready(valueObject(seen, "status")) ||
			value(signInCopyInitStatus(seen), "state", "terminated", "exitCode") != float64(0) || !j.copyCompletionMatches(ctx, seen) {
			return errSignInTransfer
		}
		after, err := signInCopyIsolation.observe(ctx, j.c, seen, policy, j.record.Run, j.record.Node)
		if err != nil || !sameStorageCopyIsolation(before, after) {
			return errors.Join(errReadinessTerminal, errSignInTransfer)
		}
		pv, volume, err := j.readCopyStorage(ctx, disks)
		if err != nil || pv != j.record.PV || volume != j.record.Volume {
			return errors.Join(err, errSignInTransfer)
		}
		return nil
	})
}

func (j signInCopyJournal) copyCompletionMatches(ctx context.Context, pod object) bool {
	raw, err := j.c.kubectl(ctx, nil, "logs", text(pod, "metadata", "name"), "--namespace="+signInCopyNamespace, "--container=copy")
	line := strings.TrimSpace(string(raw))
	const summary = signInCopyWaiting + "\nCODEX_SIGN_IN_COPY=VERIFIED files=2 writes="
	return err == nil && (line == summary+"1" || line == summary+"0")
}

func (j signInCopyJournal) matchesGate(gate object, state string) bool {
	return recoveredNativeObject(gate, "v1", "ConfigMap", signInCopyNamespace) &&
		benchmarkIdentity(gate) == j.record.Gate && len(valueObject(gate, "data")) == 1 &&
		text(gate, "data", "state") == state &&
		text(gate, "metadata", "annotations", signInCopyOwner) == j.record.Run+":"+j.record.Source
}

func (j *signInCopyJournal) releaseCopyGate(ctx context.Context, original object) error {
	if err := j.advance(ctx, "gate-release-requested", nil); err != nil {
		return err
	}
	gate, err := j.c.get(ctx, "configmap", signInCopyNamespace, j.record.Gate.Name, false)
	if err != nil || benchmarkIdentity(gate) != benchmarkIdentity(original) || !j.matchesGate(gate, "hold") {
		return errors.Join(err, errSignInTransfer)
	}
	state := j.record.Run + ":" + j.record.Source
	if err := sourceCurrent(ctx, j.c.run, j.mutationSource()); err != nil {
		return err
	}
	writeErr := j.c.patch(ctx, "configmap", signInCopyNamespace, gate,
		object{"op": "test", "path": "/data/state", "value": "hold"},
		object{"op": "replace", "path": "/data/state", "value": state})
	current, readErr := j.c.get(ctx, "configmap", signInCopyNamespace, j.record.Gate.Name, false)
	if readErr != nil || !j.matchesGate(current, state) {
		return errors.Join(writeErr, readErr, errSignInTransfer)
	}
	return nil
}

func (j *signInCopyJournal) finishCopy(ctx context.Context, fence object, roster []benchmarkAPIServer) error {
	if _, err := j.current(ctx); err != nil {
		return err
	}
	if err := j.clearCopyAsset(ctx, "pod", "v1", "Pod", "/api/v1/namespaces/"+signInCopyNamespace+"/pods/", j.record.Pod); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 3*time.Minute, j.proveDetachedCopy); err != nil {
		return err
	}
	if err := j.clearCopyAsset(ctx, "configmap", "v1", "ConfigMap", "/api/v1/namespaces/"+signInCopyNamespace+"/configmaps/", j.record.Gate); err != nil {
		return err
	}
	policyPath := "/apis/cilium.io/v2/namespaces/" + signInCopyNamespace + "/ciliumnetworkpolicies/"
	if err := j.clearCopyAsset(ctx, "ciliumnetworkpolicies.cilium.io", "cilium.io/v2", "CiliumNetworkPolicy", policyPath, j.record.Isolation); err != nil {
		return err
	}
	if err := j.releaseCopiedDestination(ctx, fence, roster); err != nil {
		return err
	}
	if err := j.advance(ctx, "copy-verified-detached", nil); err != nil {
		return err
	}
	fmt.Println("CODEX_SIGN_IN_V2_COPY=VERIFIED sourceRetained=true targetRetained=true originalFenced=true")
	return nil
}

func (j signInCopyJournal) clearCopyAsset(ctx context.Context, resource, api, kind, path string, id benchmarkResource) error {
	if !stageResourceMatches(id, id.Name, signInCopyNamespace) || !kubeName.MatchString(id.Name) {
		return errSignInCopyJournal
	}
	actual, err := j.c.get(ctx, resource, signInCopyNamespace, id.Name, true)
	if err != nil || actual == nil {
		return err
	}
	if text(actual, "apiVersion") != api || text(actual, "kind") != kind || benchmarkIdentity(actual) != id ||
		text(actual, "metadata", "resourceVersion") == "" ||
		text(actual, "metadata", "annotations", signInCopyOwner) != j.record.Run+":"+j.record.Source {
		return errSignInCopyJournal
	}
	if value(actual, "metadata", "deletionTimestamp") != nil {
		return waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
			seen, err := j.c.get(ctx, resource, signInCopyNamespace, id.Name, true)
			if seen != nil && benchmarkIdentity(seen) != id {
				return errors.Join(errReadinessTerminal, errSignInCopyJournal)
			}
			if seen != nil {
				return errSignInCopyJournal
			}
			return err
		})
	}
	return removeScratch(ctx, j.c, j.mutationSource(), resource, signInCopyNamespace, path+id.Name, actual)
}
