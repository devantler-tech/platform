package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestClickHouseCutoverRecordPinsTheDetachedStageAndOriginalProcess(t *testing.T) {
	record := clickHouseCutoverFixture(t)
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	cm := object{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{
			"name": record.journalName(), "namespace": "longhorn-system", "resourceVersion": "36",
			"uid":         "cc22ec52-03d2-48a4-a9b2-7f6d52f6cc0b",
			"annotations": object{corootClickHouseCopyOwner: record.Run + ":" + record.Source},
		},
		"data": object{"record": string(raw)},
	}
	decoded, err := readCorootClickHouseCutoverRecord(cm)
	if err != nil || decoded != record {
		t.Fatalf("the exact cutover record must survive readback: %v", err)
	}
	valueObject(cm, "data")["record"] = strings.Replace(string(raw), "planned", "claim-release-requested", 1)
	if _, err := readCorootClickHouseCutoverRecord(cm); err == nil {
		t.Fatal("a terminal-looking record with no intermediate receipts must be rejected")
	}
	record.Rebind.DestinationPV.UID = record.Stage.Volume.UID
	if record.validate() {
		t.Fatal("the staged PV and Longhorn backend must match their independent identities")
	}
}

func TestClickHouseCutoverJournalRejectsPhaseSkipsAndIdentityChanges(t *testing.T) {
	planned := clickHouseCutoverFixture(t)
	installed := planned
	for _, step := range []struct{ phase, uid string }{
		{"pod-policy-created", "ff40aa18-908a-48a6-ba06-25116e432071"},
		{"pod-binding-created", "d531657a-75ff-45a9-8431-6f99981e21c5"},
		{"claim-policy-created", "8a33adfc-417b-4569-8faa-172d4f7bdce9"},
		{"claim-binding-created", "71fa5c79-ade2-42d7-bea2-523bb2d754fb"},
	} {
		installed = recordClickHouseTestAsset(t, installed, step.phase, step.uid)
	}
	fenced := installed
	fenced.Phase = "fences-verified"
	if !validCorootClickHouseCutoverProgress(installed, fenced) || validCorootClickHouseCutoverProgress(planned, fenced) {
		t.Fatal("the two observed fences must allow the next phase")
	}
	eviction := fenced
	eviction.Phase = "eviction-requested"
	eviction.StopRequestedAt = "2026-12-03T01:02:03Z"
	if !validCorootClickHouseCutoverProgress(fenced, eviction) ||
		validCorootClickHouseCutoverProgress(planned, eviction) {
		t.Fatal("the eviction intent must be written only after both fences")
	}
	for _, trial := range []struct {
		name string
		edit func(*corootClickHouseCutoverRecord)
	}{
		{"second eviction", func(r *corootClickHouseCutoverRecord) { r.Phase = "eviction-requested" }},
		{"changed timestamps", func(r *corootClickHouseCutoverRecord) { r.StopRequestedAt = "2026-12-03T01:02:04Z" }},
		{"different admission fence", func(r *corootClickHouseCutoverRecord) { r.PodFence.BindingUID = r.ClaimFence.PolicyUID }},
		{"changed provider identity", func(r *corootClickHouseCutoverRecord) { r.Rebind.ProviderID = "983948" }},
	} {
		t.Run(trial.name, func(t *testing.T) {
			next := eviction
			next.Phase = "clean-shutdown"
			trial.edit(&next)
			if validCorootClickHouseCutoverProgress(eviction, next) {
				t.Fatal("the journal must reject a contradictory transition")
			}
		})
	}
}

func TestClickHouseCreationReceiptBindsIntentAndTheActualAPISpec(t *testing.T) {
	planned := clickHouseCutoverFixture(t)
	intent := planned
	intent.Creating = "pod-policy-created"
	_, desired, err := intent.creationAsset()
	if err != nil {
		t.Fatal(err)
	}
	current := clickHouseTestAPICreate(t, desired, "ff40aa18-908a-48a6-ba06-25116e432071")
	observed, err := intent.withCreatedAsset(desired, current)
	if err != nil || observed.PodFence.PolicyUID != text(current, "metadata", "uid") ||
		validCorootClickHouseCutoverProgress(planned, observed) {
		t.Fatalf("the API UID must require a persisted creation intent: %v", err)
	}
	for _, mutate := range []func(object){
		func(o object) { valueObject(o, "spec")["failurePolicy"] = "Ignore" },
		func(o object) { valueObject(o, "metadata", "annotations")[corootClickHouseCopyOwner] = "unowned" },
		func(o object) { delete(valueObject(o, "metadata"), "resourceVersion") },
	} {
		current := clickHouseTestAPICreate(t, desired, "ff40aa18-908a-48a6-ba06-25116e432071")
		mutate(current)
		if _, err := intent.withCreatedAsset(desired, current); err == nil {
			t.Fatal("a foreign object or changed API spec must never yield a receipt")
		}
	}
}

func recordClickHouseTestAsset(t *testing.T, before corootClickHouseCutoverRecord, phase, uid string) corootClickHouseCutoverRecord {
	t.Helper()
	intent := before
	intent.Creating = phase
	if !validCorootClickHouseCutoverProgress(before, intent) {
		t.Fatalf("could not record intent for %s", phase)
	}
	_, desired, err := intent.creationAsset()
	if err != nil {
		t.Fatal(err)
	}
	current := clickHouseTestAPICreate(t, desired, uid)
	after, err := intent.withCreatedAsset(desired, current)
	if err != nil {
		t.Fatal(err)
	}
	return after
}

func clickHouseTestAPICreate(t *testing.T, desired object, uid string) object {
	t.Helper()
	raw, err := json.Marshal(desired)
	if err != nil {
		t.Fatal(err)
	}
	var current object
	if err := json.Unmarshal(raw, &current); err != nil {
		t.Fatal(err)
	}
	meta := valueObject(current, "metadata")
	meta["uid"], meta["resourceVersion"] = uid, "37"
	return current
}

func clickHouseCutoverFixture(t *testing.T) corootClickHouseCutoverRecord {
	t.Helper()
	before := clickHousePlanFixture()
	confirm, err := corootClickHouseCopyConfirmation(before, 0)
	if err != nil {
		t.Fatal(err)
	}
	const stageRun = "12345678901"
	const claimUID = "e94aad2c-76fd-48d9-b2d7-08efb1d1b865"
	stage := corootClickHouseStageRecord{
		Run: stageRun, Source: strings.Repeat("a", 40), AttemptRun: stageRun, AttemptSource: strings.Repeat("a", 40),
		Phase: "staged-detached", Confirmation: confirm, Before: before, FreeBytes: 32 << 30,
		Budget: benchmarkResource{
			Name: corootClickHouseBudgetName, Namespace: corootClickHouseNamespace, UID: "ecb0bfc9-617e-4166-8d7f-598da66e429d",
		},
		Claim: benchmarkResource{Name: "coroot-clickhouse-v2-data-" + stageRun, Namespace: corootClickHouseNamespace, UID: claimUID},
		Pod:   benchmarkResource{Name: "coroot-clickhouse-stage-" + stageRun, Namespace: corootClickHouseNamespace, UID: "60ee691d-9e03-4963-a10f-20eeb1048658"},
		PV:    benchmarkResource{Name: "pvc-" + claimUID, UID: "f785e5fd-eca5-4035-8496-c411589e67e4"},
		Volume: benchmarkResource{
			Name: "pvc-" + claimUID, Namespace: "longhorn-system", UID: "8b41f5ad-91d2-4c64-94da-2bccb0fc05fb",
		},
	}
	controller := benchmarkResource{Name: "coroot", Namespace: corootClickHouseNamespace, UID: "a1000bc3-66d5-4e31-b96c-80becca0540e"}
	record, err := newCorootClickHouseCutoverRecord("12345678902", strings.Repeat("b", 40), "fixture-executor", stage, controller)
	if err != nil {
		t.Fatal(err)
	}
	return record
}
