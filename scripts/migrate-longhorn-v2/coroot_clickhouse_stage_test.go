package main

import (
	"strings"
	"testing"
)

func TestClickHouseStagingClaimIsExcludedFromVelero(t *testing.T) {
	claim := corootClickHouseStagingClaim("12345678901", strings.Repeat("a", 40))
	if text(claim, "metadata", "labels", "velero.io/exclude-from-backup") != "true" {
		t.Fatal("Velero can snapshot the empty migration claim and reserve another copy of its storage")
	}
	probe := corootClickHouseStagingPod("12345678901", strings.Repeat("a", 40), "prod-worker-1", text(claim, "metadata", "name"))
	volumes := value(probe, "spec", "volumes").([]any)
	if len(volumes) != 1 || text(volumes[0].(object), "name") != "destination" ||
		text(probe, "metadata", "annotations", "backup.velero.io/backup-volumes-excludes") != "destination" {
		t.Fatal("Velero must skip the staging probe's destination in filesystem backups")
	}
}

func TestClickHouseStageConfirmationChecksOperationAndOrdinal(t *testing.T) {
	input := map[string]string{
		"LONGHORN_V2_OPERATION": corootClickHouseStageOperation,
		"LONGHORN_V2_CONFIRM":   corootClickHouseStageOperation + ":1:" + strings.Repeat("a", 64),
		"GITHUB_EVENT_NAME":     "workflow_dispatch",
		"GITHUB_REF":            "refs/heads/main",
		"GITHUB_RUN_ATTEMPT":    "1",
		"GITHUB_ACTIONS":        "true",
		"GITHUB_REPOSITORY":     "devantler-tech/platform",
		"GITHUB_WORKFLOW_REF":   "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
		"RUNNER_ENVIRONMENT":    "github-hosted",
		"GITHUB_SHA":            strings.Repeat("b", 40),
		"GITHUB_RUN_ID":         "12345678901",
	}
	get := func(name string) string { return input[name] }
	ordinal, digest, err := authorizeCorootClickHouseStage(get)
	if err != nil || ordinal != 1 || digest != strings.Repeat("a", 64) {
		t.Fatalf("the reviewed second member must be admitted, got ordinal=%d, error=%v", ordinal, err)
	}
	input["LONGHORN_V2_CONFIRM"] = corootClickHouseStageOperation + ":2:" + strings.Repeat("a", 64)
	if _, _, err := authorizeCorootClickHouseStage(get); err == nil {
		t.Fatal("the third ordinal must be refused")
	}
	input["LONGHORN_V2_CONFIRM"] = corootClickHouseStageOperation + ":0:" + strings.Repeat("a", 64)
	input["LONGHORN_V2_DATABASE"] = "unrelated"
	if _, _, err := authorizeCorootClickHouseStage(get); err == nil {
		t.Fatal("an unrelated selector must be refused")
	}
}

func TestClickHouseStagingClaimNeverAdoptsADataSourceOrDifferentOwner(t *testing.T) {
	desired := object{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": object{
			"namespace": corootClickHouseNamespace, "name": "coroot-clickhouse-v2-data-12345678901",
			"annotations": object{corootClickHouseCopyOwner: "fixture"},
		},
		"spec": object{
			"storageClassName": "longhorn-v2", "volumeMode": "Filesystem",
			"accessModes": []any{"ReadWriteOnce"}, "resources": object{"requests": object{"storage": "35Gi"}},
		},
	}
	current := object{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": object{
			"namespace": corootClickHouseNamespace, "name": "coroot-clickhouse-v2-data-12345678901",
			"uid": "44444444-4444-4444-8444-444444444444", "resourceVersion": "22",
			"annotations": object{corootClickHouseCopyOwner: "fixture"},
		},
		"spec": object{
			"storageClassName": "longhorn-v2", "volumeMode": "Filesystem",
			"accessModes": []any{"ReadWriteOnce"}, "resources": object{"requests": object{"storage": "35Gi"}},
			"volumeName": "pvc-44444444-4444-4444-8444-444444444444",
		},
	}
	if !matchesCorootClickHouseStageClaim(current, desired) {
		t.Fatal("the exact allocated V2 claim must match")
	}
	valueObject(current, "spec")["dataSource"] = object{"name": "some-volume"}
	if matchesCorootClickHouseStageClaim(current, desired) {
		t.Fatal("the staging claim must not clone data from another volume")
	}
	delete(valueObject(current, "spec"), "dataSource")
	valueObject(current, "metadata", "annotations")[corootClickHouseCopyOwner] = "unrelated"
	if matchesCorootClickHouseStageClaim(current, desired) {
		t.Fatal("an unrelated stage must not be adopted")
	}
}

func TestClickHouseStageJournalReusesOnlyItsOriginalClaim(t *testing.T) {
	before := clickHousePlanFixture()
	digest, err := corootClickHouseCopyConfirmation(before, 0)
	if err != nil {
		t.Fatal(err)
	}
	claim := benchmarkResource{
		Name: "coroot-clickhouse-v2-data-12345678901", Namespace: corootClickHouseNamespace,
		UID: "88888888-8888-4888-8888-888888888888",
	}
	r := corootClickHouseStageRecord{
		Run: "12345678901", Source: strings.Repeat("a", 40), AttemptRun: "12345678902",
		AttemptSource: strings.Repeat("b", 40), Phase: "probe-create-requested", Claim: claim,
		Before: before, Confirmation: digest,
		Budget: benchmarkResource{
			Name: corootClickHouseBudgetName, Namespace: corootClickHouseNamespace, UID: "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		},
	}
	if !r.validate() {
		t.Fatal("a new protected attempt may reuse the original assigned claim")
	}
	stage := corootClickHouseStage{record: r}
	probe := stage.probe()
	volumes := value(probe, "spec", "volumes").([]any)
	if len(volumes) != 1 || text(volumes[0].(object), "persistentVolumeClaim", "claimName") != r.Claim.Name ||
		text(probe, "metadata", "name") != "coroot-clickhouse-stage-"+r.AttemptRun ||
		text(probe, "metadata", "annotations", corootClickHouseCopyOwner) != r.AttemptRun+":"+r.AttemptSource {
		t.Fatal("the new probe must mount only the journaled destination")
	}
	r.Claim.Name = "coroot-clickhouse-v2-data-" + r.AttemptRun
	if r.validate() {
		t.Fatal("an attempt must never substitute a new destination claim")
	}
	r.Claim = claim
	r.Phase = "reservation-verified"
	r.Pod = benchmarkResource{
		Name: "coroot-clickhouse-stage-" + r.AttemptRun, Namespace: corootClickHouseNamespace,
		UID: "99999999-9999-4999-8999-999999999999",
	}
	r.PV = benchmarkResource{Name: "pvc-" + claim.UID, UID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}
	r.Volume = benchmarkResource{
		Name: r.PV.Name, Namespace: "longhorn-system", UID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
	}
	r.FreeBytes = 32 << 30
	if !r.validate() {
		t.Fatal("the complete fixture may advance to detached storage verification")
	}
	r.Volume.Name = "foreign-longhorn-volume"
	if r.validate() {
		t.Fatal("the stage may never advance a different backend")
	}
}
