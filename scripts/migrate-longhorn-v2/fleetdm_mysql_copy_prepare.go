package main

import (
	"context"
	"errors"
	"reflect"
	"time"
)

func (c client) requestFleetDMCopy(ctx context.Context, cm object) error {
	record, err := readFleetDMCutoverRecord(cm)
	if err != nil || record.Phase != "stop-verified" || c.context != "admin@prod" {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		return c.verifyFleetDMCopyQuiescence(ctx, record)
	}); err != nil {
		return err
	}
	executor, err := corootKeeperFenceUser(ctx, c)
	if err != nil {
		return err
	}
	record.Phase, record.Copy.Executor = "copy-requested", executor
	return c.advanceFleetDMCutover(ctx, cm, record)
}

func fleetDMCopyAsset(record fleetDMCutoverRecord, key string) (string, string, object, error) {
	run, source, stage := record.Run, record.Source, record.Witness.Stage
	switch key {
	case "policy":
		policy, err := fleetDMMySQLCopyFence(record, record.Copy.Executor)
		return keeperPolicyKind, "", policy, err
	case "binding":
		binding := benchmarkDenyBinding("lh-fleetdm-copy-"+run, record.Copy.Policy.UID)
		valueObject(binding, "metadata")["annotations"] = object{fleetDMCopyOwner: run + ":" + source}
		return keeperBindingKind, "", binding, nil
	case "isolation":
		return "ciliumnetworkpolicies.cilium.io", fleetDMNamespace, fleetDMCopyIsolation.denyPolicy(run, source, fleetDMCopyOwner), nil
	case "gate":
		return "configmap", fleetDMNamespace, fleetDMMySQLCopyGate(run, source), nil
	case "pod":
		return "pod", fleetDMNamespace, fleetDMMySQLCopyPod(run, source, stage.Node, stage.Claim.Name), nil
	default:
		return "", "", nil, errFleetDMCutoverJournal
	}
}

func (c client) createNextFleetDMCopyAsset(ctx context.Context, cm object) error {
	record, err := readFleetDMCutoverRecord(cm)
	if err != nil || record.Phase != "copy-requested" || c.context != "admin@prod" {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	key := record.Copy.Pending
	if key == "" {
		key = record.Copy.nextAsset()
	}
	if key == "pod" {
		if _, err := c.readAndProveFleetDMCopyFence(ctx, record, nil); err != nil {
			return err
		}
	}
	kind, namespace, desired, err := fleetDMCopyAsset(record, key)
	if err != nil {
		return err
	}
	name := text(desired, "metadata", "name")
	current, err := c.get(ctx, kind, namespace, name, true)
	if err != nil || current != nil {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	if record.Copy.Pending == "" {
		record.Copy.Pending = key
		if err := c.advanceFleetDMCutover(ctx, cm, record); err != nil {
			return err
		}
	}
	created, err := c.create(ctx, record.AttemptSource, desired)
	if err != nil ||
		!recoveredNativeObject(created, text(desired, "apiVersion"), text(desired, "kind"), namespace) ||
		text(created, "metadata", "name") != name || text(created, "metadata", "annotations", fleetDMCopyOwner) != record.Run+":"+record.Source {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	pending, err := c.get(ctx, "configmap", fleetDMCutoverJournalNamespace, fleetDMCutoverJournalName, false)
	if err != nil || benchmarkIdentity(pending) != benchmarkIdentity(cm) {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	checkpoint, err := readFleetDMCutoverRecord(pending)
	if err != nil || checkpoint != record {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	record.Copy = record.Copy.withAsset(key, benchmarkIdentity(created))
	return c.advanceFleetDMCutover(ctx, pending, record)
}

func (r fleetDMCopyCheckpoint) withAsset(key string, identity benchmarkResource) fleetDMCopyCheckpoint {
	r.Pending = ""
	switch key {
	case "policy":
		r.Policy = identity
	case "binding":
		r.Binding = identity
	case "isolation":
		r.Isolation = identity
	case "gate":
		r.Gate = identity
	case "pod":
		r.Pod = identity
	}
	return r
}

func (c client) readAndProveFleetDMCopyFence(ctx context.Context, record fleetDMCutoverRecord, roster []benchmarkAPIServer) (benchmarkAdmissionEpoch, error) {
	var none benchmarkAdmissionEpoch
	policy, err := fleetDMMySQLCopyFence(record, record.Copy.Executor)
	if err != nil {
		return none, err
	}
	name := text(policy, "metadata", "name")
	receipt := benchmarkFenceReceipt{PolicyUID: record.Copy.Policy.UID, BindingUID: record.Copy.Binding.UID}
	actual, err := c.get(ctx, keeperPolicyKind, "", name, false)
	if err != nil {
		return none, err
	}
	binding, err := c.get(ctx, keeperBindingKind, "", name, false)
	if err != nil || !matchesOwnedBenchmarkFence(actual, binding, policy, receipt) ||
		text(actual, "metadata", "annotations", fleetDMCopyOwner) != record.Run+":"+record.Source ||
		text(binding, "metadata", "annotations", fleetDMCopyOwner) != record.Run+":"+record.Source {
		return none, errors.Join(err, errFleetDMCutoverJournal)
	}
	var epoch benchmarkAdmissionEpoch
	err = waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
		var err error
		epoch, err = proveFleetDMCopyFence(ctx, c, record, policy, receipt, roster)
		return err
	})
	return epoch, err
}

func (c client) readFleetDMCopyControl(ctx context.Context, record fleetDMCutoverRecord) (gate, policy object, err error) {
	_, _, desired, err := fleetDMCopyAsset(record, "isolation")
	if err != nil {
		return nil, nil, err
	}
	policy, err = c.get(ctx, "ciliumnetworkpolicies.cilium.io", fleetDMNamespace, record.Copy.Isolation.Name, false)
	if err != nil || !recoveredNativeObject(policy, "cilium.io/v2", "CiliumNetworkPolicy", fleetDMNamespace) ||
		benchmarkIdentity(policy) != record.Copy.Isolation || !reflect.DeepEqual(value(policy, "spec"), value(desired, "spec")) ||
		text(policy, "metadata", "annotations", fleetDMCopyOwner) != record.Run+":"+record.Source {
		return nil, nil, errors.Join(err, errFleetDMCutoverJournal)
	}
	gate, err = c.get(ctx, "configmap", fleetDMNamespace, record.Copy.Gate.Name, false)
	if err != nil || !recoveredNativeObject(gate, "v1", "ConfigMap", fleetDMNamespace) ||
		benchmarkIdentity(gate) != record.Copy.Gate || len(valueObject(gate, "data")) != 1 ||
		text(gate, "metadata", "annotations", fleetDMCopyOwner) != record.Run+":"+record.Source {
		return nil, nil, errors.Join(err, errFleetDMCutoverJournal)
	}
	return gate, policy, nil
}
