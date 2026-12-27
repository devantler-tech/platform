package main

import (
	"slices"
	"strconv"
	"testing"
)

func TestStagingBudgetPreservesFullCopiesAndWorkingSpace(t *testing.T) {
	s := inventory{}
	// The current 20 claims total 117 GiB. Use 40 GiB actual to round up.
	for _, size := range []uint64{2, 2, 2, 2, 2, 2, 5, 5, 5, 5, 5, 5, 5, 10, 10, 10, 10, 10, 10, 10} {
		s.volumes = append(s.volumes, object{
			"spec":   object{"size": strconv.FormatUint(size<<30, 10), "dataEngine": "v1"},
			"status": object{"actualSize": float64(2 << 30)},
		})
	}
	if err := verifyRebuildBudget("prod-worker-1", s); err == nil {
		t.Fatal("117 GiB fit on the original permanent disk")
	}
	if err := verifyStagingBudget(s); err != nil {
		t.Fatalf("larger staging disk rejected the measured migration footprint: %v", err)
	}
	// Adding 18 GiB to an existing 2 GiB volume crosses the 134 GiB limit.
	s.volumes[0]["spec"].(object)["size"] = strconv.FormatUint(20<<30, 10)
	if err := verifyStagingBudget(s); err == nil {
		t.Fatal("staging budget spent reserved logical headroom")
	}
	s.volumes[0]["spec"].(object)["size"] = strconv.FormatUint(2<<30, 10)
	s.volumes[0]["status"].(object)["actualSize"] = float64(61 << 30)
	if err := verifyStagingBudget(s); err == nil {
		t.Fatal("staging budget spent the physical free-space floor")
	}
}

func TestReplacementBudgetCountsTheV2CopiesEachSurvivorHolds(t *testing.T) {
	volume := func(engine string, sizeGiB, actualGiB uint64) object {
		return object{
			"spec":   object{"size": strconv.FormatUint(sizeGiB<<30, 10), "dataEngine": engine},
			"status": object{"actualSize": float64(actualGiB << 30)},
		}
	}
	// Shaped like the V2 pool after a member loss: each survivor holds 400 GiB
	// reserved and 90 GiB written, beside V1 claims on the permanent workers.
	s := inventory{}
	for range 10 {
		s.volumes = append(s.volumes, volume("v2", 40, 9))
	}
	for range 12 {
		s.volumes = append(s.volumes, volume("v1", 10, 8))
	}
	if err := verifyReplacementBudget(s); err != nil {
		t.Fatalf("replacement refused the copies every survivor already holds: %v", err)
	}
	if err := verifyStagingBudget(s); err == nil {
		t.Fatal("the migration budget began over-provisioning")
	}
	r, _ := replacementFixture(t, temporaryActivationRecord{}, "autoscale-longhorn-v1-1", "autoscale-longhorn-v1-3")
	plan := replacementPlan{selection: "temporary-v1-1", survivors: []temporaryV2Binding{{Selection: "temporary-v1-2", Name: "autoscale-longhorn-v1-2"}}}
	if err := r.preparation(plan).capacityBudget(s); err != nil {
		t.Fatalf("the replacement's preparation kept the migration budget: %v", err)
	}
	if prepared := r.preparation(plan); !prepared.staging || !prepared.preStaged {
		t.Fatal("the replacement cannot accept a member its pool created with the staging layout")
	}
	if err := (temporaryPreparation{staging: true}).capacityBudget(s); err == nil {
		t.Fatal("a staging preparation lost the migration budget")
	}

	// 416 GiB reserved crosses the 415.4 GiB over-provisioned limit.
	grown := s
	grown.volumes = append(slices.Clone(s.volumes), volume("v2", 16, 0))
	if err := verifyReplacementBudget(grown); err == nil {
		t.Fatal("replacement budget spent reserved logical headroom")
	}
	// 99 GiB written crosses the 98 GiB free-space floor.
	written := s
	written.volumes = slices.Clone(s.volumes)
	written.volumes[0] = volume("v2", 40, 18)
	if err := verifyReplacementBudget(written); err == nil {
		t.Fatal("replacement budget spent the physical free-space floor")
	}
	// V1 data lives on other disks and never counts.
	v1 := s
	v1.volumes = slices.Clone(s.volumes)
	v1.volumes[len(v1.volumes)-1] = volume("v1", 10, 100)
	if err := verifyReplacementBudget(v1); err != nil {
		t.Fatalf("V1 data counted against the replacement's disk: %v", err)
	}
	// Activation can leave every volume on V1: nothing to rebuild yet.
	if err := verifyReplacementBudget(inventory{volumes: []object{volume("v1", 10, 1)}}); err != nil {
		t.Fatalf("a V1-only pool was refused a replacement: %v", err)
	}
	if err := verifyReplacementBudget(inventory{}); err == nil {
		t.Fatal("replacement budget passed without capacity evidence")
	}
}

func TestStagingLayoutRequiresTheLargerEncryptedPartition(t *testing.T) {
	raw, ephemeral := desiredConfigFixture()
	if err := verifyStagingLayout(raw, ephemeral); err == nil {
		t.Fatal("original layout accepted as larger staging capacity")
	}
	rawPartition := valueObject(raw, "spec", "provisioning", "partitionSpec")
	rawPartition["minSize"], rawPartition["maxSize"] = float64(144<<30), float64(144<<30)
	ephemeralPartition := valueObject(ephemeral, "spec", "provisioning", "partitionSpec")
	ephemeralPartition["maxSize"] = float64(152 << 30)
	if err := verifyStagingLayout(raw, ephemeral); err != nil {
		t.Fatal(err)
	}
	if err := verifyStagingResetLayout(raw, ephemeral, true); err == nil {
		t.Fatal("relative EPHEMERAL sizing accepted a reset beside the preserved raw partition")
	}
	ephemeralPartition["maxSize"] = float64(149 << 30)
	delete(ephemeralPartition, "negativeMaxSize")
	if err := verifyStagingResetLayout(raw, ephemeral, true); err != nil {
		t.Fatal(err)
	}
	if err := verifyStagingLayout(raw, ephemeral); err != nil {
		t.Fatal(err)
	}
	if err := verifyStagingResetLayout(raw, ephemeral, false); err == nil {
		t.Fatal("absolute EPHEMERAL sizing accepted before the raw partition was reserved")
	}
	ephemeralPartition["maxSize"] = float64(150 << 30)
	if err := verifyStagingLayout(raw, ephemeral); err == nil {
		t.Fatal("unreviewed absolute EPHEMERAL sizing accepted")
	}
	if err := verifyDesiredLayout(raw, ephemeral); err == nil {
		t.Fatal("staging layout accepted for a permanent worker")
	}
}
