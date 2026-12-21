package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"time"
)

const (
	corootClickHouseCopyWaiting  = "COROOT_CLICKHOUSE_COPY=WAITING_FOR_ISOLATION"
	corootClickHouseCopyVerified = "COROOT_CLICKHOUSE_COPY=VERIFIED"
)

type corootClickHouseIsolationReceipt struct {
	Datapath                         string
	PolicyRevision, EndpointRevision uint64
}

func (r corootClickHouseIsolationReceipt) valid() bool {
	return retentionDigest.MatchString(r.Datapath) && r.PolicyRevision > 0 && r.EndpointRevision > 0
}

func sealCorootClickHouseIsolation(proof recoveryCiliumDatapath) (corootClickHouseIsolationReceipt, error) {
	receipt := corootClickHouseIsolationReceipt{PolicyRevision: proof.PolicyRevision, EndpointRevision: proof.Endpoint.PolicyRevision}
	proof.PolicyRevision, proof.Endpoint.PolicyRevision = 0, 0
	canonical, err := json.Marshal(proof)
	if err != nil {
		return receipt, err
	}
	digest := sha256.Sum256(canonical)
	receipt.Datapath = hex.EncodeToString(digest[:])
	if !receipt.valid() {
		return receipt, errCorootClickHouseCutover
	}
	return receipt, nil
}

func (r corootClickHouseIsolationReceipt) matches(proof recoveryCiliumDatapath) bool {
	current, err := sealCorootClickHouseIsolation(proof)
	return err == nil && r.valid() && current.Datapath == r.Datapath &&
		current.PolicyRevision >= r.PolicyRevision && current.EndpointRevision >= r.EndpointRevision
}

func (j *corootClickHouseCutoverJournal) verifyAndRunCopy(ctx context.Context, disks []cnpgRecoveryDiskBinding) error {
	r := j.record
	if j.client.context != "admin@prod" || (r.Phase != "copy-pod-created" && r.Phase != "copy-permitted") {
		return errCorootClickHouseCutover
	}
	if err := j.proveFences(ctx); err != nil {
		return err
	}
	assets, err := r.copyAssets()
	if err != nil {
		return err
	}
	node := r.Stage.Before.Members[r.Stage.Ordinal].Node
	if r.Phase == "copy-pod-created" {
		if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
			pod, err := j.readCopyPod(ctx, assets.Pod, node)
			if err != nil || text(pod, "status", "phase") != "Pending" ||
				text(corootKeeperCopyStatus(pod), "state", "running", "startedAt") == "" ||
				!j.copyLogMatches(ctx, corootClickHouseCopyWaiting) {
				return errors.Join(err, errCorootClickHouseCutover)
			}
			if err := j.verifyCopyInputs(ctx, node, disks); err != nil {
				return err
			}
			proof, err := j.readCopyIsolation(ctx, pod, assets.Isolation, node)
			if err != nil {
				return err
			}
			r.Isolation, err = sealCorootClickHouseIsolation(proof)
			return err
		}); err != nil {
			return err
		}
		r.Phase = "copy-permitted"
		if err := j.advance(ctx, r); err != nil {
			return err
		}
	}
	if err := j.openCopyGate(ctx, assets, node, disks); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 48*time.Minute, func(ctx context.Context) error {
		if err := j.verifyServingPeer(ctx); err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		pod, err := j.readCopyPod(ctx, assets.Pod, node)
		if err != nil || text(pod, "status", "phase") == "Failed" {
			return errors.Join(errReadinessTerminal, err, errCorootClickHouseCutover)
		}
		if text(pod, "status", "phase") != "Running" || !ready(valueObject(pod, "status")) ||
			value(corootKeeperCopyStatus(pod), "state", "terminated", "exitCode") != float64(0) ||
			!j.copyLogMatches(ctx, corootClickHouseCopyWaiting+"\n"+corootClickHouseCopyVerified) {
			return errCorootClickHouseCutover
		}
		after, err := j.readCopyIsolation(ctx, pod, assets.Isolation, node)
		if err != nil || !r.Isolation.matches(after) {
			return errors.Join(errReadinessTerminal, err, errCorootClickHouseCutover)
		}
		if err := j.proveFences(ctx); err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		return j.verifyCopyInputs(ctx, node, disks)
	}); err != nil {
		return err
	}
	r.Phase = "copy-verified"
	return j.advance(ctx, r)
}

func (j corootClickHouseCutoverJournal) openCopyGate(ctx context.Context, assets corootClickHouseCopyResources,
	node string, disks []cnpgRecoveryDiskBinding) error {
	r := j.record
	gate, err := j.client.get(ctx, "configmap", corootClickHouseNamespace, r.CopyGate.Name, false)
	if err != nil || benchmarkIdentity(gate) != r.CopyGate {
		return errors.Join(err, errCorootClickHouseCutover)
	}
	permit := r.Run + ":" + r.Source
	if matchesCorootClickHouseCopyGate(gate, assets.Gate, permit) {
		return nil
	}
	if !matchesCorootClickHouseCopyGate(gate, assets.Gate, "hold") {
		return errCorootClickHouseCutover
	}
	pod, err := j.readCopyPod(ctx, assets.Pod, node)
	if err != nil || text(pod, "status", "phase") != "Pending" ||
		text(corootKeeperCopyStatus(pod), "state", "running", "startedAt") == "" {
		return errors.Join(err, errCorootClickHouseCutover)
	}
	current, err := j.readCopyIsolation(ctx, pod, assets.Isolation, node)
	if err != nil || !r.Isolation.matches(current) {
		return errors.Join(err, errCorootClickHouseCutover)
	}
	if err := j.verifyCopyInputs(ctx, node, disks); err != nil {
		return err
	}
	if err := j.verifyStageCopyHeadroom(ctx, disks); err != nil {
		return err
	}
	if err := sourceCurrent(ctx, j.client.run, r.AttemptSource); err != nil {
		return err
	}
	if err := j.client.patch(ctx, "configmap", corootClickHouseNamespace, gate,
		object{"op": "test", "path": "/data/state", "value": "hold"},
		object{"op": "replace", "path": "/data/state", "value": permit}); err != nil {
		return err
	}
	released, err := j.client.get(ctx, "configmap", corootClickHouseNamespace, r.CopyGate.Name, false)
	if err != nil || benchmarkIdentity(released) != r.CopyGate || !matchesCorootClickHouseCopyGate(released, assets.Gate, permit) {
		return errors.Join(err, errCorootClickHouseCutover)
	}
	return nil
}

func matchesCorootClickHouseCopyGate(observed, desired object, state string) bool {
	return recoveredNativeObject(observed, "v1", "ConfigMap", corootClickHouseNamespace) &&
		text(observed, "metadata", "name") == text(desired, "metadata", "name") &&
		value(observed, "metadata", "ownerReferences") == nil && value(observed, "binaryData") == nil &&
		reflect.DeepEqual(value(observed, "metadata", "annotations"), value(desired, "metadata", "annotations")) &&
		reflect.DeepEqual(value(observed, "data"), object{"state": state})
}

func (j corootClickHouseCutoverJournal) readCopyPod(ctx context.Context, desired object, node string) (object, error) {
	pod, err := j.client.get(ctx, "pod", corootClickHouseNamespace, j.record.CopyPod.Name, false)
	if err != nil || benchmarkIdentity(pod) != j.record.CopyPod {
		return nil, errors.Join(err, errCorootClickHouseCutover)
	}
	want, err := j.client.expectedCopyPodTopology(ctx, pod, desired, node)
	if err != nil || !matchStorageCopyVolumePod(pod, pod, want, corootClickHouseNamespace, corootClickHouseCopyOwner) {
		return nil, errors.Join(errReadinessTerminal, err, errCorootClickHouseCutover)
	}
	return pod, nil
}

func (j corootClickHouseCutoverJournal) readCopyIsolation(ctx context.Context, pod, desired object, node string) (recoveryCiliumDatapath, error) {
	r := j.record
	policy, err := j.client.get(ctx, "ciliumnetworkpolicy.cilium.io", corootClickHouseNamespace, r.CopyIsolation.Name, false)
	if err != nil || benchmarkIdentity(policy) != r.CopyIsolation ||
		!recoveredNativeObject(policy, "cilium.io/v2", "CiliumNetworkPolicy", corootClickHouseNamespace) ||
		!reflect.DeepEqual(value(policy, "spec"), value(desired, "spec")) ||
		!reflect.DeepEqual(value(policy, "metadata", "annotations"), value(desired, "metadata", "annotations")) ||
		value(policy, "metadata", "ownerReferences") != nil {
		return recoveryCiliumDatapath{}, errors.Join(errReadinessTerminal, err, errCorootClickHouseCutover)
	}
	return corootClickHouseCopyIsolation.observe(ctx, j.client, pod, policy, r.Run, node)
}

func (j corootClickHouseCutoverJournal) copyLogMatches(ctx context.Context, expected string) bool {
	raw, err := j.client.kubectl(ctx, nil, "logs", j.record.CopyPod.Name,
		"--namespace="+corootClickHouseNamespace, "--container=copy")
	return err == nil && strings.TrimSpace(string(raw)) == expected
}
