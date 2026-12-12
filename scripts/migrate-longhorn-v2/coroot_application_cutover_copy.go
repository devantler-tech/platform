package main

import (
	"context"
	"errors"
	"reflect"
	"time"
)

func corootApplicationCopyGateMatches(gate object, record corootApplicationCutoverRecord, state string) bool {
	desired := corootApplicationCopyGate(record.Run, record.Source)
	return recoveredNativeObject(gate, "v1", "ConfigMap", corootApplicationNamespace) &&
		benchmarkIdentity(gate) == record.CopyGate && text(gate, "metadata", "name") == text(desired, "metadata", "name") &&
		value(gate, "metadata", "ownerReferences") == nil && value(gate, "binaryData") == nil &&
		reflect.DeepEqual(value(gate, "metadata", "annotations"), value(desired, "metadata", "annotations")) &&
		reflect.DeepEqual(value(gate, "data"), object{"state": state})
}

func (j *corootApplicationCutoverJournal) verifyAndRunCopy(ctx context.Context, disks []cnpgRecoveryDiskBinding,
	verifyCopyInputs func(context.Context) error) error {
	r := j.record
	if j.client.context != "admin@prod" || !r.valid() || verifyCopyInputs == nil ||
		(r.Phase != "copy-pod-created" && r.Phase != "copy-permitted") {
		return errCorootApplicationCopy
	}
	if _, err := j.read(ctx, r); err != nil {
		return err
	}
	if r.Phase == "copy-pod-created" {
		if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
			if err := j.verifyServingPeer(ctx, disks); err != nil {
				return errors.Join(errReadinessTerminal, err)
			}
			gate, err := j.client.get(ctx, "configmap", r.CopyGate.Namespace, r.CopyGate.Name, false)
			if err != nil || !corootApplicationCopyGateMatches(gate, r, "hold") {
				return errors.Join(errReadinessTerminal, err, errCorootApplicationCopy)
			}
			pod, isolation, err := readCorootApplicationCopyIsolation(ctx, j.client, r.Stage, r.Run, r.Source, r.CopyPod, r.CopyPolicy)
			if err != nil || text(pod, "status", "phase") != "Pending" ||
				text(corootKeeperCopyStatus(pod), "state", "running", "startedAt") == "" {
				return errors.Join(err, errCorootApplicationCopy)
			}
			if err := verifyCopyInputs(ctx); err != nil {
				return errors.Join(errReadinessTerminal, err)
			}
			r.Isolation, err = sealCorootClickHouseIsolation(isolation)
			return err
		}); err != nil {
			return err
		}
		r.Phase = "copy-permitted"
		if err := j.advance(ctx, r); err != nil {
			return err
		}
	}
	if err := j.openCopyGate(ctx, disks, verifyCopyInputs); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 30*time.Minute, func(ctx context.Context) error {
		if err := j.verifyServingPeer(ctx, disks); err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		pod, isolation, err := readCorootApplicationCopyIsolation(ctx, j.client, r.Stage, r.Run, r.Source, r.CopyPod, r.CopyPolicy)
		if err != nil || text(pod, "status", "phase") == "Failed" || !r.Isolation.matches(isolation) {
			return errors.Join(errReadinessTerminal, err, errCorootApplicationCopy)
		}
		r.Checksum = corootApplicationCopyChecksum(pod)
		if r.Checksum == "" {
			return errCorootApplicationCopy
		}
		return verifyCopyInputs(ctx)
	}); err != nil {
		return err
	}
	r.Phase = "copy-verified"
	return j.advance(ctx, r)
}

func (j corootApplicationCutoverJournal) openCopyGate(ctx context.Context, disks []cnpgRecoveryDiskBinding,
	verifyCopyInputs func(context.Context) error) error {
	r := j.record
	if r.Phase != "copy-permitted" {
		return errCorootApplicationCopy
	}
	gate, err := j.client.get(ctx, "configmap", r.CopyGate.Namespace, r.CopyGate.Name, false)
	if err != nil {
		return err
	}
	permit := r.Run + ":" + r.Source
	if corootApplicationCopyGateMatches(gate, r, permit) {
		return nil
	}
	if !corootApplicationCopyGateMatches(gate, r, "hold") {
		return errCorootApplicationCopy
	}
	if err := j.verifyServingPeer(ctx, disks); err != nil {
		return err
	}
	pod, isolation, err := readCorootApplicationCopyIsolation(ctx, j.client, r.Stage, r.Run, r.Source, r.CopyPod, r.CopyPolicy)
	if err != nil || !r.Isolation.matches(isolation) || text(pod, "status", "phase") != "Pending" ||
		text(corootKeeperCopyStatus(pod), "state", "running", "startedAt") == "" {
		return errors.Join(err, errCorootApplicationCopy)
	}
	if err := verifyCopyInputs(ctx); err != nil {
		return err
	}
	if _, err := j.read(ctx, r); err != nil {
		return err
	}
	if err := sourceCurrent(ctx, j.client.run, r.AttemptSource); err != nil {
		return err
	}
	if err := j.client.patch(ctx, "configmap", r.CopyGate.Namespace, gate,
		object{"op": "test", "path": "/data/state", "value": "hold"},
		object{"op": "replace", "path": "/data/state", "value": permit}); err != nil {
		return err
	}
	opened, err := j.client.get(ctx, "configmap", r.CopyGate.Namespace, r.CopyGate.Name, false)
	if err != nil || !corootApplicationCopyGateMatches(opened, r, permit) {
		return errors.Join(err, errCorootApplicationCopy)
	}
	return nil
}
