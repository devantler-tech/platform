package main

import (
	"strings"
	"testing"
)

func TestFleetDMStageStartsWithAnOwnedEmptyV2Claim(t *testing.T) {
	run, source := "7100001", strings.Repeat("a", 40)
	claim := fleetDMStageClaim(run, source)
	seen := valueObject(claim, "metadata")
	seen["uid"] = "94ebec25-77de-4a46-8b10-a06a258ff6af"
	seen["resourceVersion"] = "121"
	if !matchesFleetDMStageClaim(claim, run, source) {
		t.Fatal("the intended destination is not recognized")
	}
	for _, invalid := range []struct {
		field string
		value any
	}{
		{"dataSourceRef", object{"kind": "PersistentVolumeClaim", "name": fleetDMMySQLClaim}},
		{"storageClassName", "hcloud"},
		{"selector", object{"matchLabels": object{"foreign": "true"}}},
		{"volumeAttributesClassName", "another-profile"},
	} {
		spec := valueObject(claim, "spec")
		before, exists := spec[invalid.field]
		spec[invalid.field] = invalid.value
		if matchesFleetDMStageClaim(claim, run, source) {
			t.Errorf("the staging claim accepted %s", invalid.field)
		}
		if exists {
			spec[invalid.field] = before
		} else {
			delete(spec, invalid.field)
		}
	}
	if matchesFleetDMStageClaim(claim, run+"1", source) {
		t.Fatal("a prior or unrelated claim must not be used")
	}
}

func TestFleetDMStageOwnsTheClaimAndSeparatesRetryFromPhaseAdvancement(t *testing.T) {
	const node = "prod-worker-1"
	run, source := "7100001", strings.Repeat("a", 40)
	first := fleetDMStageRecord{Run: run, Source: source, AttemptRun: run, AttemptSource: source,
		Confirmation: strings.Repeat("b", 64), Node: node, Phase: "claim-requested"}
	second := first
	second.Claim = benchmarkResource{Namespace: fleetDMNamespace, Name: fleetDMStageClaimStem + run,
		UID: "94ebec25-77de-4a46-8b10-a06a258ff6af"}
	second.Phase = "probe-requested"
	third := second
	third.Probe = benchmarkResource{Namespace: fleetDMNamespace, Name: fleetDMStageProbeStem + run,
		UID: "d65de365-918f-40c7-8cb6-660a260837a4"}
	third.ProbeRun, third.Phase = run, "probe-started"
	if !first.accepts(second) || !second.accepts(third) || first.accepts(third) || third.accepts(second) {
		t.Fatal("only adjacent phases may advance and only a later attempt can reset a failed probe")
	}
	retry := third
	retry.AttemptRun, retry.AttemptSource = "7100002", strings.Repeat("c", 40)
	reset := retry
	reset.Probe, reset.ProbeRun, reset.Phase = benchmarkResource{}, "", "probe-requested"
	if !third.accepts(retry) || !retry.accepts(reset) || third.accepts(reset) {
		t.Fatal("retry must retain the existing target and take ownership before resetting its probe")
	}
	if !second.accepts(retry) {
		t.Fatal("a retry can journal the proven pending probe from the previous attempt")
	}
	newProbe := retry
	newProbe.ProbeRun = retry.AttemptRun
	if second.accepts(newProbe) {
		t.Fatal("a retry cannot attribute an unrecorded existing probe to itself")
	}
	reset.Claim.UID = "e5012fb4-3648-4994-8463-1d35fd3919e2"
	if retry.accepts(reset) {
		t.Fatal("retry accepted a replacement claim")
	}
	cm, err := retry.object()
	if err != nil {
		t.Fatal(err)
	}
	valueObject(cm, "metadata")["uid"] = "94ebec25-77de-4a46-8b10-a06a258ff6af"
	valueObject(cm, "metadata")["resourceVersion"] = "4"
	if seen, err := readFleetDMStageRecord(cm); err != nil || seen != retry {
		t.Fatal("the complete canonical record did not round-trip")
	}
	valueObject(cm, "data")["record"] = text(cm, "data", "record") + " "
	if _, err := readFleetDMStageRecord(cm); err == nil {
		t.Fatal("a noncanonical record cannot confer ownership")
	}
}

func TestFleetDMStageProbeCannotMountTheOriginalOrUseApplicationCredentials(t *testing.T) {
	run, source := "7100001", strings.Repeat("a", 40)
	pod := fleetDMStageProbe(run, source, "prod-worker-1", "fleetdm-mysql-v2-"+run)
	spec := valueObject(pod, "spec")
	volumes := spec["volumes"].([]any)
	containers := spec["containers"].([]any)
	container := containers[0].(object)
	if len(volumes) != 1 || text(volumes[0].(object), "persistentVolumeClaim", "claimName") != "fleetdm-mysql-v2-"+run ||
		spec["automountServiceAccountToken"] != false || len(containers) != 1 || container["env"] != nil ||
		container["envFrom"] != nil || value(pod, "spec", "securityContext", "runAsUser") != float64(999) ||
		value(pod, "spec", "securityContext", "fsGroup") != float64(999) {
		t.Fatal("the stage probe must mount only its V2 destination as MySQL UID 999 without credentials")
	}
	if options := valueObject(container, "securityContext", "seLinuxOptions"); options == nil || len(options) != 0 {
		t.Fatal("the stage probe must declare the production container SELinux baseline")
	}
}

func TestFleetDMStageProbeMatchesTheExactBaselinePreference(t *testing.T) {
	run, source := "7100001", strings.Repeat("a", 40)
	desired := fleetDMStageProbe(run, source, "prod-worker-1", fleetDMStageClaimStem+run)
	observed := fleetDMStageProbe(run, source, "prod-worker-1", fleetDMStageClaimStem+run)
	spec := valueObject(observed, "spec")
	preference := object{"key": "ksail.io/autoscaled", "operator": "DoesNotExist"}
	spec["affinity"] = object{"nodeAffinity": object{
		"preferredDuringSchedulingIgnoredDuringExecution": []any{
			object{"weight": float64(100), "preference": object{"matchExpressions": []any{preference}}},
		},
	}}
	if mismatch := storageCopyVolumePodShapeMismatch(observed, desired, fleetDMNamespace, fleetDMStageOwner); mismatch != "" {
		t.Fatalf("the production-admitted preference is unrecognized: %s", mismatch)
	}
	preference["operator"] = "Exists"
	if matchStorageCopyVolumePodShape(observed, desired, fleetDMNamespace, fleetDMStageOwner) {
		t.Fatal("the probe must refuse a changed affinity")
	}
}

func TestFleetDMStageRecoveryRequiresThePriorAttemptCreationWindow(t *testing.T) {
	attempt := object{"run_started_at": "2026-01-02T03:04:05Z", "updated_at": "2026-01-02T03:10:05Z"}
	for _, tc := range []struct {
		name, created string
		ok            bool
	}{
		{"inside", "2026-01-02T03:06:05Z", true},
		{"older", "2026-01-02T03:04:04Z", false},
		{"newer", "2026-01-02T03:10:06Z", false},
		{"missing", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := object{"metadata": object{"creationTimestamp": tc.created}}
			if fleetDMStageProbeCreatedDuring(pod, attempt) != tc.ok {
				t.Fatal("the pending probe lifetime was attributed to the wrong workflow attempt")
			}
		})
	}
}
