package main

import (
	"testing"
)

func TestClickHouseProductionClaimRemainsEligibleForVelero(t *testing.T) {
	r, _, _, _ := clickHouseRebindFixture()
	claim := r.desiredClaim()
	valueObject(claim, "metadata")["uid"] = "cf636280-b6ff-4679-b8f4-4ea378adb580"
	valueObject(claim, "metadata")["resourceVersion"] = "22"
	if !r.matchesReplacementClaim(claim) || text(claim, "metadata", "labels", "velero.io/exclude-from-backup") == "true" {
		t.Fatal("the serving claim must remain eligible for its independent backup")
	}
	valueObject(claim, "metadata", "labels")["velero.io/exclude-from-backup"] = "true"
	if r.matchesReplacementClaim(claim) {
		t.Fatal("a replacement production claim marked as excluded from backup was accepted")
	}
}

func TestCorootClickHouseRebindPreservesBothRetainedVolumeIdentities(t *testing.T) {
	record, source, destination, backend := clickHouseRebindFixture()
	desired, err := record.replacement(source, destination, backend)
	if err != nil {
		t.Fatal(err)
	}
	if text(desired, "metadata", "name") != record.OriginalClaim.Name ||
		text(desired, "spec", "volumeName") != record.DestinationPV.Name ||
		text(desired, "spec", "storageClassName") != "longhorn-v2" {
		t.Fatal("the replacement must keep the workload's name and prebind only to the copied V2 volume")
	}
	newClaimUID := "88888888-8888-4888-8888-888888888888"
	valueObject(desired, "metadata")["uid"] = newClaimUID
	valueObject(desired, "metadata")["resourceVersion"] = "23"
	desired["status"] = object{"phase": "Pending"}
	bound, changes, err := record.step(source, destination, backend, desired)
	if err != nil || bound || len(changes) != 3 || text(changes[0], "value") != record.StagedClaim.UID ||
		text(changes[2], "value", "uid") != newClaimUID {
		t.Fatalf("unexpected binding action: bound=%v changes=%v error=%v", bound, changes, err)
	}

	valueObject(destination, "spec")["claimRef"] = changes[2]["value"]
	bound, changes, err = record.step(source, destination, backend, desired)
	if err != nil || bound || len(changes) != 0 {
		t.Fatalf("an applied claimRef must wait without repeating the write: bound=%v error=%v", bound, err)
	}
	valueObject(destination, "status")["phase"] = "Bound"
	valueObject(desired, "status")["phase"] = "Bound"
	bound, changes, err = record.step(source, destination, backend, desired)
	if err != nil || !bound || len(changes) != 0 {
		t.Fatalf("the exact new binding was not recognized: bound=%v error=%v", bound, err)
	}
	if text(source, "spec", "claimRef", "uid") != record.OriginalClaim.UID {
		t.Fatal("the source PV must retain its original claim identity")
	}
}

func TestCorootClickHouseRebindRejectsChangedSourceOrDestination(t *testing.T) {
	trials := []struct {
		name string
		edit func(source, destination, backend, replacement object)
	}{
		{"source policy changed", func(source, _, _, _ object) {
			valueObject(source, "spec")["persistentVolumeReclaimPolicy"] = "Delete"
		}},
		{"foreign destination claim", func(_, destination, _, _ object) {
			valueObject(destination, "spec", "claimRef")["uid"] = "99999999-9999-4999-8999-999999999999"
		}},
		{"the copied volume is still attached", func(_, _, backend, _ object) {
			valueObject(backend, "status")["state"] = "attached"
		}},
		{"wrong storage engine", func(_, _, backend, _ object) {
			valueObject(backend, "spec")["dataEngine"] = "v1"
		}},
		{"foreign workload controller", func(_, _, _, replacement object) {
			valueObject(replacement, "metadata")["ownerReferences"] = []any{object{"name": "unrelated"}}
		}},
	}
	for _, trial := range trials {
		t.Run(trial.name, func(t *testing.T) {
			record, source, destination, backend := clickHouseRebindFixture()
			replacement, err := record.replacement(source, destination, backend)
			if err != nil {
				t.Fatal(err)
			}
			valueObject(replacement, "metadata")["uid"] = "88888888-8888-4888-8888-888888888888"
			valueObject(replacement, "metadata")["resourceVersion"] = "23"
			replacement["status"] = object{"phase": "Pending"}
			trial.edit(source, destination, backend, replacement)
			if _, changes, err := record.step(source, destination, backend, replacement); err == nil || len(changes) != 0 {
				t.Fatal("contradictory custody must not generate a binding change")
			}
		})
	}
}

func clickHouseRebindFixture() (corootClickHouseRebind, object, object, object) {
	record := corootClickHouseRebind{
		Run: "12345678909", StageRun: "12345678901", Source: "0123456789abcdef0123456789abcdef01234567",
		Coroot:        benchmarkResource{Name: "coroot", Namespace: corootClickHouseNamespace, UID: "11111111-1111-4111-8111-111111111111"},
		OriginalClaim: benchmarkResource{Name: "data-coroot-clickhouse-shard-0-0", Namespace: corootClickHouseNamespace, UID: "22222222-2222-4222-8222-222222222222"},
		OriginalPV:    benchmarkResource{Name: "provider-source-pv", UID: "33333333-3333-4333-8333-333333333333"},
		StagedClaim:   benchmarkResource{Name: "coroot-clickhouse-v2-data-12345678901", Namespace: corootClickHouseNamespace, UID: "44444444-4444-4444-8444-444444444444"},
		DestinationPV: benchmarkResource{Name: "pvc-44444444-4444-4444-8444-444444444444", UID: "55555555-5555-4555-8555-555555555555"},
		Destination:   benchmarkResource{Name: "pvc-44444444-4444-4444-8444-444444444444", Namespace: "longhorn-system", UID: "66666666-6666-4666-8666-666666666666"},
		ProviderID:    "1234567",
	}
	releasedPV := func(pv, claim benchmarkResource, class, driver, handle string) object {
		return object{
			"apiVersion": "v1", "kind": "PersistentVolume", "metadata": object{"name": pv.Name, "uid": pv.UID, "resourceVersion": "22"},
			"spec": object{
				"persistentVolumeReclaimPolicy": "Retain", "storageClassName": class,
				"capacity": object{"storage": "35Gi"}, "volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"},
				"csi":      object{"driver": driver, "volumeHandle": handle},
				"claimRef": object{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "name": claim.Name, "namespace": claim.Namespace, "uid": claim.UID},
			},
			"status": object{"phase": "Released"},
		}
	}
	backend := object{
		"apiVersion": "longhorn.io/v1beta2", "kind": "Volume",
		"metadata": object{"name": record.Destination.Name, "namespace": record.Destination.Namespace, "uid": record.Destination.UID, "resourceVersion": "21"},
		"spec":     object{"dataEngine": "v2", "size": "37580963840", "numberOfReplicas": float64(3)},
		"status":   object{"state": "detached"},
	}
	return record,
		releasedPV(record.OriginalPV, record.OriginalClaim, "hcloud", hetznerCSIDriver, record.ProviderID),
		releasedPV(record.DestinationPV, record.StagedClaim, "longhorn-v2", "driver.longhorn.io", record.Destination.Name),
		backend
}
