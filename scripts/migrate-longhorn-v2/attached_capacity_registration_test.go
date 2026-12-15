package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestAttachedRegistrationRequiresTheCompletedPreparationHandoff(t *testing.T) {
	source, digest := strings.Repeat("a", 40), strings.Repeat("b", 64)
	env := map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main",
		"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
		"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
		"GITHUB_SHA":          strings.Repeat("c", 40), "GITHUB_RUN_ID": "500", "GITHUB_ACTOR": "devantler",
		"LONGHORN_V2_OPERATION": registerAttachedV2Capacity, "LONGHORN_V2_NODE": "temporary-v1-1",
		"LONGHORN_V2_CONFIRM": "register-attached-v2-capacity:temporary-v1-1:123:" + source + ":" + digest,
	}
	get := func(key string) string { return env[key] }
	input, err := authorizeAttachedRegistration(get)
	if err != nil || input != (attachedRegistrationInput{Run: "123", Source: source, Digest: digest}) {
		t.Fatal("the preparation handoff did not authorize enrollment", err)
	}
	for field, wrong := range map[string]string{
		"GITHUB_RUN_ATTEMPT": "2", "GITHUB_RUN_ID": "123", "GITHUB_ACTOR": "botantler-1[bot]",
		"LONGHORN_V2_NODE": "temporary-v1-2", "LONGHORN_V2_CONFIRM": strings.ReplaceAll(env["LONGHORN_V2_CONFIRM"], digest, "invalid"),
	} {
		original := env[field]
		env[field] = wrong
		if _, err := authorizeAttachedRegistration(get); err == nil {
			t.Fatalf("the registration accepted a changed %s", field)
		}
		env[field] = original
	}
	t.Run("enable consumes the separate protected registration", func(t *testing.T) {
		env["LONGHORN_V2_OPERATION"] = enableAttachedV2Capacity
		env["LONGHORN_V2_CONFIRM"] = "enable-attached-v2-capacity:temporary-v1-1:123:" + source
		run, revision, err := authorizeAttachedScheduling(get)
		if err != nil || run != "123" || revision != source {
			t.Fatal("the exact registration did not authorize scheduling", err)
		}
		env["LONGHORN_V2_CONFIRM"] += ":" + digest
		if _, _, err := authorizeAttachedScheduling(get); err == nil {
			t.Fatal("the scheduling step accepted preparation confirmation syntax")
		}
	})
}

func TestAttachedSchedulingRollbackOnlyClosesTheOwningRunsDisk(t *testing.T) {
	const ourRun, otherRun = "123:our-source", "456:other-source"
	cause := errors.New("the current recovery placement changed")
	for _, owner := range []string{ourRun, otherRun} {
		t.Run(owner, func(t *testing.T) {
			writes := 0
			state := reserveEnabled
			node := object{"metadata": object{"name": "worker", "uid": "the-worker-uid", "resourceVersion": "41",
				"annotations": object{attachedSchedulingOwner: owner}}}
			a := temporaryV2Activation{c: client{context: "admin@prod",
				run: func(ctx context.Context, payload []byte, program string, args ...string) ([]byte, error) {
					if ctx.Err() != nil || program != "kubectl" || len(args) < 6 ||
						args[2] != "patch" || args[3] != "nodes.longhorn.io" || args[4] != "worker" {
						t.Fatal("rollback escaped the selected Longhorn node")
					}
					var operations []object
					if json.Unmarshal(payload, &operations) != nil || len(operations) != 5 ||
						text(operations[2], "path") != "/metadata/annotations/storage.platform.devantler.tech~1longhorn-v2-attached-scheduling" ||
						text(operations[2], "value") != ourRun || text(operations[4], "path") != "/spec/disks/longhorn-v2-attached/allowScheduling" ||
						value(operations[4], "value") != false {
						t.Fatal("rollback lost the owning run or precise scheduling change")
					}
					writes++
					state = reserveHeld
					return nil, nil
				}}}
			ctx, stop := context.WithCancel(t.Context())
			stop()
			err := a.rollbackAttachedScheduling(ctx, func(context.Context) (object, reserveState, error) {
				return node, state, nil
			}, ourRun, cause)
			if !errors.Is(err, cause) {
				t.Fatal("rollback lost the original hold reason")
			}
			if owner == ourRun && (writes != 1 || state != reserveHeld) {
				t.Fatal("the owning run's scheduling flag remained open")
			}
			if owner == otherRun && (writes != 0 || state != reserveEnabled || !errors.Is(err, errReadinessTerminal)) {
				t.Fatal("rollback touched another run's scheduling flag")
			}
		})
	}
}

func TestAttachedRegistrationSealsOnlyTheExpectedEmptyDisabledDisk(t *testing.T) {
	const uid, diskUUID = "8f83a4ea-349f-4968-8da8-ff1a333d4267", "cb077216-6a43-4af6-b9cd-909bce2446d9"
	const node = "autoscale-longhorn-v1-r1"
	b := cnpgRecoveryDiskBinding{Selection: "temporary-v1-1", Node: node, NodeUID: uid, DiskName: temporaryAttachedDiskName, InstanceManager: "pinned-manager"}
	record := attachedRegistration{ActivationUID: uid, Disk: b}
	receipt := object{"metadata": object{"uid": diskUUID}}
	diskSpec := attachedRegistrationDiskSpec(false)
	status := object{"diskUUID": diskUUID, "diskPath": "/dev/mapper/luks2-r-longhorn-attached",
		"diskType": "block", "diskDriver": "aio", "instanceManagerName": b.InstanceManager,
		"storageMaximum": float64(55 * recoveryGiB), "storageAvailable": float64(55 * recoveryGiB),
		"storageScheduled": float64(0), "scheduledReplica": object{},
		"conditions": []any{object{"type": "Ready", "status": "True"}, object{"type": "Schedulable", "status": "True"}}}
	annotations := object{temporaryActivationOwner: uid, attachedRegistrationOwner: diskUUID}
	worker := object{"apiVersion": "longhorn.io/v1beta2", "kind": "Node",
		"metadata": object{"name": node, "namespace": "longhorn-system", "uid": uid, "resourceVersion": "1", "annotations": annotations},
		"spec":     object{"disks": object{temporaryAttachedDiskName: diskSpec}},
		"status":   object{"diskStatus": object{temporaryAttachedDiskName: status, "longhorn-v2": object{"instanceManagerName": b.InstanceManager}}}}
	if classifyAttachedRegistration(worker, receipt, record) != reservePending {
		t.Fatal("the owned disabled disk did not reach pending registration")
	}
	verify := func() (cnpgRecoveryDiskBinding, error) {
		return inactiveAdditionalRecoveryDisk(worker, b, temporaryAttachedDiskName, temporaryAttachedRawID,
			(attachedCapacityGB-2)*recoveryGiB, attachedDeviceSizeBytes)
	}
	bound, err := verify()
	if err != nil || bound.DiskUUID != diskUUID {
		t.Fatal("the exact empty disk failed qualification", err)
	}
	diskSpec["allowScheduling"] = true
	if classifyAttachedRegistration(worker, receipt, record) != reserveUnproven {
		t.Fatal("an unsealed disk was allowed to schedule")
	}
	diskSpec["allowScheduling"] = false
	for field, changed := range map[string]any{
		"diskPath": "/dev/mapper/luks2-r-longhorn", "instanceManagerName": "another-manager",
		"storageMaximum": float64(53 * recoveryGiB), "scheduledReplica": object{"unexpected": float64(recoveryGiB)},
	} {
		original := status[field]
		status[field] = changed
		if _, err := verify(); err == nil {
			t.Fatalf("an empty-disk readback accepted a changed %s", field)
		}
		status[field] = original
	}
	receipt["immutable"], record.Disk = true, bound
	if classifyAttachedRegistration(worker, receipt, record) != reserveHeld {
		t.Fatal("the sealed disk was not held closed")
	}
	annotations[attachedRegistrationOwner] = uid
	if classifyAttachedRegistration(worker, receipt, record) != reserveUnproven {
		t.Fatal("a replaced registration owner was accepted")
	}
}
