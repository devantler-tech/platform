package main

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"time"
)

func (j *corootApplicationCutoverJournal) retireCopy(ctx context.Context, disks []cnpgRecoveryDiskBinding) error {
	r := j.record
	if j.client.context != "admin@prod" || r.Phase != "copy-verified" {
		return errCorootApplicationCutover
	}
	if err := j.proveFences(ctx); err != nil {
		return err
	}
	if err := j.verifyServingPeer(ctx, disks); err != nil {
		return err
	}
	if err := j.removeCopyPod(ctx); err != nil {
		return err
	}
	if err := j.waitForReleasableClaims(ctx, disks, 2); err != nil {
		return err
	}
	if err := j.removeCopyControls(ctx); err != nil {
		return err
	}
	r.Phase = "copy-retired"
	return j.advance(ctx, r)
}

func (j corootApplicationCutoverJournal) removeCopyPod(ctx context.Context) error {
	r := j.record
	name := corootApplicationCopyPodPrefix + r.Run
	pod, err := j.client.get(ctx, "pod", corootApplicationNamespace, name, true)
	if err != nil || pod == nil {
		return err
	}
	if benchmarkIdentity(pod) != r.CopyPod || text(pod, "metadata", "annotations", corootApplicationCopyOwner) != r.Run+":"+r.Source {
		return errCorootApplicationCutover
	}
	return removeScratch(ctx, j.client, r.AttemptSource, "pod", corootApplicationNamespace,
		"/api/v1/namespaces/"+corootApplicationNamespace+"/pods/"+name, pod)
}

func (j corootApplicationCutoverJournal) removeCopyControls(ctx context.Context) error {
	r := j.record
	gateName := corootApplicationCopyGatePrefix + r.Run
	gate, err := j.client.get(ctx, "configmap", corootApplicationNamespace, gateName, true)
	if err != nil {
		return err
	}
	if gate != nil {
		if !corootApplicationCopyGateMatches(gate, r, r.Run+":"+r.Source) &&
			(r.Rollback != "requested" || !corootApplicationCopyGateMatches(gate, r, "hold")) {
			return errCorootApplicationCutover
		}
		path := "/api/v1/namespaces/" + corootApplicationNamespace + "/configmaps/" + gateName
		if err := removeScratch(ctx, j.client, r.AttemptSource, "configmap", corootApplicationNamespace, path, gate); err != nil {
			return err
		}
	}
	const kind = "ciliumnetworkpolicy.cilium.io"
	policyName := corootApplicationCopyIsolation.Prefix + r.Run
	policy, err := j.client.get(ctx, kind, corootApplicationNamespace, policyName, true)
	if err != nil {
		return err
	}
	if policy != nil {
		want := corootApplicationCopyIsolation.denyPolicy(r.Run, r.Source, corootApplicationCopyOwner)
		if benchmarkIdentity(policy) != r.CopyPolicy || !recoveredNativeObject(policy, "cilium.io/v2", "CiliumNetworkPolicy", r.CopyPolicy.Namespace) ||
			value(policy, "metadata", "ownerReferences") != nil ||
			!reflect.DeepEqual(value(policy, "metadata", "annotations"), value(want, "metadata", "annotations")) ||
			!reflect.DeepEqual(value(policy, "spec"), value(want, "spec")) {
			return errCorootApplicationCutover
		}
		path := "/apis/cilium.io/v2/namespaces/" + r.CopyPolicy.Namespace + "/ciliumnetworkpolicies/" + r.CopyPolicy.Name
		if err := removeScratch(ctx, j.client, r.AttemptSource, kind, r.CopyPolicy.Namespace, path, policy); err != nil {
			return err
		}
	}
	return nil
}

func (j *corootApplicationCutoverJournal) releaseCopiedClaims(ctx context.Context, disks []cnpgRecoveryDiskBinding) error {
	r := j.record
	if j.client.context != "admin@prod" || (r.Phase != "copy-retired" && r.Phase != "release-requested") {
		return errCorootApplicationCutover
	}
	if err := j.proveFences(ctx); err != nil {
		return err
	}
	if r.Phase == "copy-retired" {
		if err := j.waitForReleasableClaims(ctx, disks, 2); err != nil {
			return err
		}
		r.Phase = "release-requested"
		if err := j.advance(ctx, r); err != nil {
			return err
		}
	}
	for _, target := range r.claimReleaseTargets() {
		var observed object
		if err := waitReadyWithin(ctx, 90*time.Second, func(ctx context.Context) error {
			if err := j.verifyServingPeer(ctx, disks); err != nil {
				return errors.Join(errReadinessTerminal, err)
			}
			claims, err := j.readReleasableClaims(ctx, disks)
			observed = claims[target.claim]
			return err
		}); err != nil {
			return err
		}
		if observed != nil {
			path := "/api/v1/namespaces/" + target.claim.Namespace + "/persistentvolumeclaims/" + target.claim.Name
			if err := j.client.deleteObserved(ctx, r.AttemptSource, path, observed); err != nil {
				return err
			}
		}
	}
	if err := j.waitForReleasableClaims(ctx, disks, 0); err != nil {
		return err
	}
	r.Phase = "storage-released"
	return j.advance(ctx, r)
}

type corootApplicationClaimReleaseTarget struct {
	claim, pv             benchmarkResource
	class, driver, handle string
}

func (r corootApplicationCutoverRecord) claimReleaseTargets() [2]corootApplicationClaimReleaseTarget {
	old := corootApplicationProviderDisk(r.Stage.Before.Members[r.Stage.Ordinal].Source)
	return [2]corootApplicationClaimReleaseTarget{
		{old.Claim, old.PV, "hcloud", hetznerCSIDriver, old.Handle},
		{r.Stage.Claim, r.Stage.PV, "longhorn-v2", "driver.longhorn.io", r.Stage.Volume.Name},
	}
}

func (target corootApplicationClaimReleaseTarget) matches(claim, pv object) bool {
	if text(pv, "spec", "capacity", "storage") != corootApplicationVolumeSize || text(pv, "spec", "csi", "fsType") != "ext4" ||
		!retainedPVBinding(pv, target.pv, target.claim, corootApplicationNamespace, target.class, target.driver, target.handle) {
		return false
	}
	if claim == nil {
		return text(pv, "status", "phase") == "Released"
	}
	return text(pv, "status", "phase") == "Bound" && recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", target.claim.Namespace) &&
		benchmarkIdentity(claim) == target.claim && text(claim, "status", "phase") == "Bound" &&
		text(claim, "spec", "volumeName") == target.pv.Name && text(claim, "spec", "storageClassName") == target.class
}

func (j corootApplicationCutoverJournal) waitForReleasableClaims(ctx context.Context, disks []cnpgRecoveryDiskBinding, count int) error {
	return waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		if err := j.verifyServingPeer(ctx, disks); err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		claims, err := j.readReleasableClaims(ctx, disks)
		if err != nil || len(claims) != count {
			return errors.Join(err, errCorootApplicationCutover)
		}
		return nil
	})
}

func (j corootApplicationCutoverJournal) readReleasableClaims(ctx context.Context, disks []cnpgRecoveryDiskBinding) (map[benchmarkResource]object, error) {
	r := j.record
	stage := corootApplicationStage{c: j.client, record: r.Stage}
	if _, err := j.readDetachedDestination(ctx, disks); err != nil {
		return nil, err
	}
	if err := j.verifyProviderDetached(ctx); err != nil {
		return nil, err
	}
	pods, err := j.client.list(ctx, "pods", corootApplicationNamespace)
	if err != nil || !recoveredStorageInventory(pods, "v1", "Pod", corootApplicationNamespace) {
		return nil, errors.Join(err, errCorootApplicationCutover)
	}
	claims := make(map[benchmarkResource]object, 2)
	for _, target := range r.claimReleaseTargets() {
		if err := stage.verifyNoCSIAttachments(ctx, target.pv.Name, target.handle); err != nil {
			return nil, err
		}
		for _, pod := range pods {
			if podReferencesClaim(pod, target.claim.Name) {
				return nil, errCorootApplicationCutover
			}
		}
		claim, claimErr := j.client.get(ctx, "persistentvolumeclaim", target.claim.Namespace, target.claim.Name, true)
		pv, pvErr := j.client.get(ctx, "persistentvolume", "", target.pv.Name, false)
		if claimErr != nil || pvErr != nil || !target.matches(claim, pv) {
			return nil, errors.Join(claimErr, pvErr, errCorootApplicationCutover)
		}
		if claim != nil {
			claims[target.claim] = claim
		}
	}
	return claims, nil
}

func (j corootApplicationCutoverJournal) verifyProviderDetached(ctx context.Context) error {
	r := j.record
	old := corootApplicationProviderDisk(r.Stage.Before.Members[r.Stage.Ordinal].Source)
	if j.client.readProviderVolume == nil {
		return errCorootApplicationCutover
	}
	provider, err := j.client.readProviderVolume(ctx, old.Handle)
	assignee, known := provider["assignee"]
	if err != nil || !known || assignee != nil || provider["server"] != nil || !providerCNPGBackendMatches(old, provider) {
		return errors.Join(err, errCorootApplicationCutover)
	}
	return nil
}

func (j corootApplicationCutoverJournal) readDetachedDestination(ctx context.Context, disks []cnpgRecoveryDiskBinding) (object, error) {
	r := j.record
	backend, err := j.client.get(ctx, "volumes.longhorn.io", "longhorn-system", r.Stage.Volume.Name, false)
	if err != nil || !recoveredNativeObject(backend, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		benchmarkIdentity(backend) != r.Stage.Volume || text(backend, "spec", "dataEngine") != "v2" ||
		text(backend, "spec", "size") != strconv.FormatUint(10*recoveryGiB, 10) || value(backend, "spec", "numberOfReplicas") != float64(3) ||
		verifyBenchmarkDetachedBackendState(backend) != nil {
		return nil, errors.Join(err, errCorootApplicationCutover)
	}
	replicas, err := j.client.list(ctx, "replicas.longhorn.io", "longhorn-system")
	if err != nil || !recoveredStorageInventory(replicas, "longhorn.io/v1beta2", "Replica", "longhorn-system") ||
		!healthyStoppedV2Copies(backend, replicas, disks) {
		return nil, errors.Join(err, errCorootApplicationCutover)
	}
	stage := corootApplicationStage{c: j.client, record: r.Stage}
	if err := stage.verifyNoLonghornTickets(ctx, backend); err != nil {
		return nil, err
	}
	return backend, nil
}
