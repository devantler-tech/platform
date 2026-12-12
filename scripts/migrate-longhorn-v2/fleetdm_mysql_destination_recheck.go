package main

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"strings"
	"time"
)

var errFleetDMDestinationRecheck = errors.New("the recovered Fleet MySQL destination was not proven empty and detached")

const fleetDMRecheckOwner = "storage.platform.devantler.tech/fleetdm-destination-recheck"
const fleetDMRecheckMarker = "FLEETDM_V2_RECOVERED_DESTINATION=EMPTY"

func fleetDMDestinationRecheckPod(record fleetDMCutoverRecord) object {
	const verify = `set -eu
test "$(id -u)" = 999
awk '$5 == "/destination" { count++; if ($6 ~ /(^|,)ro(,|$)/) readonly++ }
	END { exit !(count == 1 && readonly == 1) }' /proc/self/mountinfo
entry=$(find /destination -xdev -mindepth 1 -maxdepth 1 ! -name lost+found -printf x -quit)
test -z "$entry"
if [ -e /destination/lost+found ] || [ -L /destination/lost+found ]; then
	test ! -L /destination/lost+found
	test -d /destination/lost+found
	test "$(stat -c '%d' /destination)" = "$(stat -c '%d' /destination/lost+found)"
	entry=$(find /destination/lost+found -xdev -mindepth 1 -maxdepth 1 -printf x -quit)
	test -z "$entry"
fi
printf '%s\n' '` + fleetDMRecheckMarker + `'
trap 'exit 0' TERM INT
while :; do sleep 10; done
`
	stage := record.Witness.Stage
	metadata := object{
		"name": "fleetdm-mysql-recheck-" + record.Run, "namespace": fleetDMNamespace,
		"annotations": object{fleetDMRecheckOwner: record.Run + ":" + record.Source},
		"labels":      object{fleetDMStageLabel: record.Run},
	}
	pod := emptyV2FilesystemProbe(metadata, stage.Node, stage.Claim.Name, fleetDMMySQLImage, 999, verify)
	security := valueObject(pod, "spec", "securityContext")
	delete(security, "fsGroup")
	delete(security, "fsGroupChangePolicy")
	volume := value(pod, "spec", "volumes").([]any)[0].(object)
	valueObject(volume, "persistentVolumeClaim")["readOnly"] = true
	container := value(pod, "spec", "containers").([]any)[0].(object)
	value(container, "volumeMounts").([]any)[0].(object)["readOnly"] = true
	return pod
}

func (c client) readFleetDMDestinationRecheckPod(ctx context.Context, desired object, node string) (object, error) {
	pod, err := c.get(ctx, "pod", fleetDMNamespace, text(desired, "metadata", "name"), true)
	if err != nil || pod == nil {
		return pod, err
	}
	// A cancelled run can leave the same probe terminating. Validate its
	// immutable topology before waiting for its UID to disappear.
	target := maps.Clone(pod)
	metadata := maps.Clone(valueObject(pod, "metadata"))
	delete(metadata, "deletionTimestamp")
	target["metadata"] = metadata
	expected, err := c.expectedCopyPodTopology(ctx, target, desired, node)
	if err != nil || !matchStorageCopyVolumePod(target, target, expected, fleetDMNamespace, fleetDMRecheckOwner) ||
		!reflect.DeepEqual(value(target, "spec", "nodeSelector"), value(desired, "spec", "nodeSelector")) {
		return nil, errors.Join(err, errFleetDMDestinationRecheck)
	}
	return pod, nil
}

func (c client) recheckFleetDMRecoveredDestination(ctx context.Context, record fleetDMCutoverRecord) error {
	stage := record.Witness.Stage
	desired := fleetDMDestinationRecheckPod(record)
	pod, err := c.readFleetDMDestinationRecheckPod(ctx, desired, stage.Node)
	if err != nil {
		return err
	}
	if pod != nil {
		// Resuming after a cancellation always repeats the filesystem proof.
		if err := c.removeFleetDMDestinationRecheckPod(ctx, record, pod); err != nil {
			return err
		}
	}
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		return c.verifyFleetDMStageDetached(ctx, stage)
	}); err != nil {
		return err
	}
	activation := temporaryV2Activation{c: c, source: record.AttemptSource, owner: record.AttemptRun, pools: c.inventoryPools}
	storage, err := activation.observeRecoveryStorage(ctx, nil)
	if err != nil {
		return err
	}
	if err := c.verifyFleetDMPrePauseSource(ctx, record); err != nil {
		return err
	}
	created, err := c.create(ctx, record.AttemptSource, desired)
	if err != nil {
		return err
	}
	pod, err = c.readFleetDMDestinationRecheckPod(ctx, desired, stage.Node)
	if err != nil || pod == nil || benchmarkIdentity(created) != benchmarkIdentity(pod) {
		return errors.Join(err, errFleetDMDestinationRecheck)
	}
	proofErr := c.proveFleetDMDestinationRecheck(ctx, record, desired, benchmarkIdentity(pod), storage.Disks)
	if err := c.removeFleetDMDestinationRecheckPod(ctx, record, pod); err != nil {
		return errors.Join(proofErr, err)
	}
	detachErr := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		return c.verifyFleetDMStageDetached(ctx, stage)
	})
	return errors.Join(proofErr, detachErr)
}

func (c client) proveFleetDMDestinationRecheck(ctx context.Context, record fleetDMCutoverRecord, desired object,
	expected benchmarkResource, disks []cnpgRecoveryDiskBinding,
) error {
	stage := record.Witness.Stage
	return waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		pod, err := c.readFleetDMDestinationRecheckPod(ctx, desired, stage.Node)
		if err != nil || benchmarkIdentity(pod) != expected || text(pod, "metadata", "deletionTimestamp") != "" ||
			text(pod, "status", "phase") == "Failed" || text(pod, "status", "phase") == "Succeeded" {
			return errors.Join(errReadinessTerminal, err, errFleetDMDestinationRecheck)
		}
		if text(pod, "status", "phase") != "Running" || text(pod, "spec", "nodeName") != stage.Node ||
			!ready(valueObject(pod, "status")) {
			return errFleetDMDestinationRecheck
		}
		if err := c.verifyFleetDMStageConsumers(ctx, stage, expected); err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		claim, err := c.get(ctx, "persistentvolumeclaim", fleetDMNamespace, stage.Claim.Name, false)
		if err != nil || benchmarkIdentity(claim) != stage.Claim || !matchesFleetDMStageClaim(claim, stage.Run, stage.Source) {
			return errors.Join(errReadinessTerminal, err, errFleetDMDestinationRecheck)
		}
		pv, volume, err := readQualifiedV2Attachment(ctx, c, claim, stage.Node, fleetDMNamespace, fleetDMMySQLSize,
			fleetDMStageBytes, disks, errFleetDMDestinationRecheck)
		if err != nil || pv != stage.PV || volume != stage.Volume {
			return errors.Join(err, errFleetDMDestinationRecheck)
		}
		log, err := c.kubectl(ctx, nil, "logs", expected.Name, "--namespace="+fleetDMNamespace, "--container=verify")
		if err != nil || strings.TrimSpace(string(log)) != fleetDMRecheckMarker {
			return errors.Join(err, errFleetDMDestinationRecheck)
		}
		pod, err = c.readFleetDMDestinationRecheckPod(ctx, desired, stage.Node)
		if err != nil || benchmarkIdentity(pod) != expected || text(pod, "metadata", "deletionTimestamp") != "" {
			return errors.Join(errReadinessTerminal, err, errFleetDMDestinationRecheck)
		}
		return nil
	})
}

func (c client) removeFleetDMDestinationRecheckPod(ctx context.Context, record fleetDMCutoverRecord, observed object) error {
	desired := fleetDMDestinationRecheckPod(record)
	current, err := c.readFleetDMDestinationRecheckPod(ctx, desired, record.Witness.Stage.Node)
	if err != nil || current == nil {
		return err
	}
	if benchmarkIdentity(current) != benchmarkIdentity(observed) {
		return errFleetDMDestinationRecheck
	}
	if text(current, "metadata", "deletionTimestamp") == "" {
		path := "/api/v1/namespaces/" + fleetDMNamespace + "/pods/" + text(current, "metadata", "name")
		return removeScratch(ctx, c, record.AttemptSource, "pod", fleetDMNamespace, path, current)
	}
	return waitReadyWithin(ctx, time.Minute, func(ctx context.Context) error {
		pod, err := c.readFleetDMDestinationRecheckPod(ctx, desired, record.Witness.Stage.Node)
		if err != nil || pod == nil {
			return err
		}
		if benchmarkIdentity(pod) != benchmarkIdentity(observed) {
			return errors.Join(errReadinessTerminal, errFleetDMDestinationRecheck)
		}
		return errFleetDMDestinationRecheck
	})
}
