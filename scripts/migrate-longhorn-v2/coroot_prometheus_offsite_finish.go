package main

import (
	"context"
	"errors"
	"time"

	"github.com/devantler-tech/platform/internal/namespaceinventory"
)

func finishCorootPrometheusReplay(ctx context.Context, c client, j corootPrometheusReplayJournalState,
	plan corootPrometheusReplayPlan, proof corootPrometheusOffsiteData,
) (string, error) {
	run, source := j.Attempt.Run, j.Attempt.Source
	if proof.Claim != j.Attempt.asset("claim") || proof.Restore != j.Attempt.asset("restore") ||
		plan.Source != j.Attempt.Observation || j.Attempt.Pending != "" || len(j.Attempt.Assets) != len(corootPrometheusReplayRoles) {
		return "", errCorootPrometheusOffsiteArchive
	}
	record := corootPrometheusReplayRecord{Run: run, Source: source, Phase: "samples-matched", Original: plan.Source.Original,
		Archive: plan.Source.Archive, Recovered: proof, VerifiedAt: time.Now().UTC().Unix()}
	if _, err := j.readback(ctx, c); err != nil {
		return "", err
	}
	checkpoint, err := c.recordCorootPrometheusReplay(ctx, record)
	if err != nil {
		return "", err
	}
	if err := j.retireCorootPrometheusReplay(ctx, c, plan, proof); err != nil {
		return "", err
	}
	original, err := readCorootPrometheusSource(ctx, c)
	if err != nil || original != plan.Source.Original || c.verifyCorootPrometheusReplayScopeClear(ctx) != nil {
		return "", errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	cm, err := c.get(ctx, "configmap", checkpoint.Namespace, checkpoint.Name, false)
	actual, _, readErr := readCorootPrometheusReplayRecord(cm)
	if err != nil || readErr != nil || actual != record || benchmarkIdentity(cm) != checkpoint ||
		sourceCurrent(ctx, c.run, source) != nil {
		return "", errors.Join(err, readErr, errCorootPrometheusOffsiteArchive)
	}
	record.Phase = "scratch-retired"
	payload, err := record.payload()
	if err != nil {
		return "", err
	}
	writeErr := c.patch(ctx, "configmap", checkpoint.Namespace, cm,
		object{"op": "test", "path": "/data/record", "value": text(cm, "data", "record")},
		object{"op": "replace", "path": "/data/record", "value": payload})
	seen, err := c.get(ctx, "configmap", checkpoint.Namespace, checkpoint.Name, false)
	actual, digest, readErr := readCorootPrometheusReplayRecord(seen)
	if err != nil || readErr != nil || actual != record || benchmarkIdentity(seen) != checkpoint {
		return "", errors.Join(err, readErr, writeErr, errCorootPrometheusOffsiteArchive)
	}
	return digest, nil
}

func (c client) recordCorootPrometheusReplay(ctx context.Context, record corootPrometheusReplayRecord) (benchmarkResource, error) {
	var zero benchmarkResource
	payload, err := record.payload()
	if err != nil || record.Phase != "samples-matched" {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	name := corootPrometheusReplayJournalPrefix + record.Run
	cm, err := c.get(ctx, "configmap", "longhorn-system", name, true)
	if err != nil || cm != nil {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	body := object{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{"name": name, "namespace": "longhorn-system",
			"labels":      object{"velero.io/exclude-from-backup": "true"},
			"annotations": object{corootPrometheusReplayOwner: record.Run + ":" + record.Source}},
		"data": object{"record": payload}}
	created, err := c.create(ctx, record.Source, body)
	if err != nil {
		return zero, err
	}
	id := benchmarkIdentity(created)
	seen, err := c.get(ctx, "configmap", id.Namespace, id.Name, false)
	actual, _, readErr := readCorootPrometheusReplayRecord(seen)
	if err != nil || readErr != nil || actual != record || benchmarkIdentity(seen) != id {
		return zero, errors.Join(err, readErr, errCorootPrometheusOffsiteArchive)
	}
	return id, nil
}

func (j corootPrometheusReplayJournalState) retireCorootPrometheusReplay(ctx context.Context, c client, plan corootPrometheusReplayPlan,
	proof corootPrometheusOffsiteData,
) error {
	run, source := j.Attempt.Run, j.Attempt.Source
	helper := "docker.io/velero/velero@sha256:" + plan.Runtime.Digest
	data, err := c.readCorootPrometheusReplay(ctx, run, helper, plan.Source.Archive, plan.Assets,
		proof.Restore, proof.Pod, proof.Claim, plan.Storage.Disks)
	if err != nil || data != proof {
		return errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	pod, err := c.get(ctx, "pod", proof.Pod.Namespace, proof.Pod.Name, false)
	if err != nil || benchmarkIdentity(pod) != proof.Pod || corootPrometheusOffsiteProcess(pod, helper) != proof.Process {
		return errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	if err := c.deleteObserved(ctx, source, "/api/v1/namespaces/"+proof.Pod.Namespace+"/pods/"+proof.Pod.Name, pod); err != nil {
		return err
	}
	storage := filesystemReplayStorage{Restore: proof.Restore, Pod: proof.Pod, Claim: proof.Claim, PV: proof.PV, Volume: proof.Volume}
	matchClaim := func(claim object) bool {
		size := text(plan.Assets.claim, "spec", "resources", "requests", "storage")
		return recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", proof.Claim.Namespace) &&
			text(claim, "metadata", "labels", corootPrometheusReplayOwner) == run &&
			text(claim, "metadata", "labels", "velero.io/exclude-from-backup") == "true" &&
			value(claim, "metadata", "ownerReferences") == nil && value(claim, "spec", "dataSource") == nil &&
			value(claim, "spec", "dataSourceRef") == nil && providerRWOFilesystem(claim) && size != "" &&
			text(claim, "spec", "storageClassName") == "longhorn-v2" && text(claim, "spec", "volumeName") == proof.PV.Name &&
			text(claim, "spec", "resources", "requests", "storage") == size &&
			text(claim, "status", "phase") == "Bound" && text(claim, "status", "capacity", "storage") == size
	}
	read := func(ctx context.Context, policy string) (object, object, error) {
		return readFilesystemReplayDetachedScratch(ctx, c, storage, corootPrometheusReplayClaim, proof.Claim.Namespace,
			policy, matchClaim, errCorootPrometheusOffsiteArchive)
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		_, _, err := read(ctx, "Retain")
		return err
	}); err != nil {
		return err
	}
	if err := reclaimFilesystemReplayScratch(ctx, c, source, "Retain", storage, read, errCorootPrometheusOffsiteArchive); err != nil {
		return err
	}
	return j.removeCorootPrometheusReplayControls(ctx, c, plan)
}

func (j corootPrometheusReplayJournalState) removeCorootPrometheusReplayControls(ctx context.Context, c client, plan corootPrometheusReplayPlan) error {
	run, source := j.Attempt.Run, j.Attempt.Source
	modifierID := j.Attempt.asset("modifiers")
	modifier, err := c.get(ctx, "configmap", modifierID.Namespace, modifierID.Name, false)
	if err != nil || !corootPrometheusReplayAssetMatches(modifier, plan.Assets.modifiers, modifierID, run) {
		return errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	if err := c.deleteObserved(ctx, source, "/api/v1/namespaces/velero/configmaps/"+modifierID.Name, modifier); err != nil {
		return err
	}
	ns := j.Attempt.asset("namespace")
	direct, err := readEmptyFilesystemReplayNamespace(ctx, c, run, "", ns, j.Attempt.asset("network"), plan.Assets.namespace,
		namespaceinventory.ObserveCorootPrometheusReplay, errCorootPrometheusOffsiteArchive)
	if err != nil {
		return err
	}
	if err := c.deleteObserved(ctx, source, "/api/v1/namespaces/"+ns.Name, direct); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		current, err := c.get(ctx, "namespace", "", ns.Name, true)
		if err != nil || current != nil {
			return errors.Join(err, errCorootPrometheusOffsiteArchive)
		}
		return nil
	}); err != nil {
		return err
	}
	receipt := benchmarkFenceReceipt{PolicyUID: j.Attempt.asset("policy").UID, BindingUID: j.Attempt.asset("binding").UID}
	return c.removeCorootPrometheusFence(ctx, source, plan.Policy, receipt, errCorootPrometheusOffsiteArchive)
}
