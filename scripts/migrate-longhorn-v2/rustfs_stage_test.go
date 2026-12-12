package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestRustFSStageIdentitiesAndProbeScope(t *testing.T) {
	r := rustFSStageFixture()
	if !r.valid() {
		t.Fatal("a new stage must have an exact reserved owner and source")
	}
	cm, err := r.object()
	if err != nil {
		t.Fatal(err)
	}
	metadata := valueObject(cm, "metadata")
	metadata["uid"] = rustFSFixtureUID(11)
	metadata["resourceVersion"] = "33"
	if got, err := readRustFSStageRecord(cm); err != nil || got != r {
		t.Fatalf("the owned journal was not read back: %v", err)
	}
	valueObject(cm, "metadata", "annotations")[rustFSStageOwner] = "12345678901:" + strings.Repeat("d", 40)
	if _, err := readRustFSStageRecord(cm); err == nil {
		t.Fatal("a foreign journal owner must be refused")
	}
	claim := rustFSStageClaim(r)
	valueObject(claim, "metadata")["uid"] = rustFSFixtureUID(12)
	valueObject(claim, "metadata")["resourceVersion"] = "41"
	if !matchesRustFSStageClaim(claim, r) {
		t.Fatal("the exact retained target should be eligible")
	}
	valueObject(claim, "spec")["dataSource"] = object{"kind": "PersistentVolumeClaim", "name": rustFSClaim}
	if matchesRustFSStageClaim(claim, r) {
		t.Fatal("the stage must refuse clones or populated sources")
	}
	pod := rustFSStageProbe(r)
	if !podReferencesClaim(pod, rustFSTarget) || podReferencesClaim(pod, rustFSClaim) ||
		value(pod, "spec", "securityContext", "runAsUser") != float64(10001) ||
		value(pod, "spec", "automountServiceAccountToken") != false {
		t.Fatal("the probe must be confined to the empty destination with the real application identity")
	}
}

func TestRustFSStageDoesNotReplaceRecordedStorage(t *testing.T) {
	r := rustFSStageFixture()
	claimed := r
	claimed.Claim = benchmarkResource{Name: rustFSTarget, Namespace: rustFSNamespace, UID: rustFSFixtureUID(12)}
	if !r.accepts(claimed) {
		t.Fatal("the initial claim identity should be recordable")
	}
	foreign := claimed
	foreign.Claim.UID = rustFSFixtureUID(13)
	if claimed.accepts(foreign) {
		t.Fatal("a later attempt must not replace the target claim identity")
	}
	retry := claimed
	retry.AttemptRun = "12345678902"
	retry.Confirmation = strings.Repeat("c", 64)
	if !claimed.accepts(retry) {
		t.Fatal("a retry can use a fresh process observation on the exact same original storage")
	}
	retry.OriginalPV.UID = rustFSFixtureUID(17)
	if claimed.accepts(retry) {
		t.Fatal("a fresh observation must not substitute a different original PV")
	}
	probed := claimed
	probed.Probe = benchmarkResource{Name: probed.probeName(), Namespace: rustFSNamespace, UID: rustFSFixtureUID(13)}
	probed.ProbeRun = probed.AttemptRun
	if !claimed.accepts(probed) {
		t.Fatal("the owned probe identity should be recordable")
	}
	verified := probed
	verified.PV = benchmarkResource{Name: "pvc-" + probed.Claim.UID, UID: rustFSFixtureUID(14)}
	verified.Volume = benchmarkResource{Name: verified.PV.Name, Namespace: "longhorn-system", UID: rustFSFixtureUID(15)}
	if !probed.accepts(verified) {
		t.Fatal("a proven binding should be recordable")
	}
	foreign = verified
	foreign.Volume.UID = rustFSFixtureUID(16)
	if verified.accepts(foreign) {
		t.Fatal("a later attempt must not replace the recorded backend UID")
	}
	detached := verified
	detached.Detached = true
	if !verified.accepts(detached) {
		t.Fatal("detached destination proof should complete staging")
	}
	unverified := claimed
	unverified.Detached = true
	if claimed.accepts(unverified) {
		t.Fatal("detachment cannot stand in for proof of provisioning")
	}
}

func TestRustFSStageRefusesExistingTargetWithoutTheJournal(t *testing.T) {
	record := rustFSStageFixture()
	claim := rustFSStageClaim(record)
	metadata := valueObject(claim, "metadata")
	metadata["uid"], metadata["resourceVersion"] = rustFSFixtureUID(11), "23"
	reads := 0
	c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
		if program != "kubectl" || data != nil || len(args) < 4 || args[2] != "get" {
			t.Fatalf("unexpected stage command: %s %v", program, args)
		}
		reads++
		switch strings.Join(args[3:], " ") {
		case "configmap longhorn-v2-rustfs-stage --output=json --namespace=longhorn-system --ignore-not-found":
			return nil, nil
		case "configmap longhorn-v2-rustfs-copy --output=json --namespace=longhorn-system --ignore-not-found":
			return nil, nil
		case "persistentvolumeclaim rustfs-data-v2 --output=json --namespace=ate-system --ignore-not-found":
			return json.Marshal(claim)
		default:
			t.Fatalf("unexpected stage resource: %v", args)
			return nil, nil
		}
	}}
	if err := c.openRustFSStage(t.Context(), record, "prod-worker-1"); err == nil || reads != 3 {
		t.Fatalf("expected a refusal after the three initial reads, got %d: %v", reads, err)
	}
}

func TestRustFSStageDryRunRefusesAnInjectedSourceMount(t *testing.T) {
	record := rustFSStageFixture()
	for _, injected := range []bool{false, true} {
		c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
			if program != "kubectl" || !slices.Equal(args, []string{
				"--context=admin@prod", "--request-timeout=20s", "create", "--filename=/dev/stdin", "--dry-run=server", "--output=json",
			}) {
				t.Fatalf("unexpected stage command: %s %v", program, args)
			}
			var admitted object
			if err := json.Unmarshal(data, &admitted); err != nil || !podReferencesClaim(admitted, rustFSTarget) ||
				podReferencesClaim(admitted, rustFSClaim) {
				t.Fatal("the admission request did not carry the exact stage Pod")
			}
			if injected {
				spec := valueObject(admitted, "spec")
				spec["volumes"] = append(spec["volumes"].([]any),
					object{"name": "source", "persistentVolumeClaim": object{"claimName": rustFSClaim}})
			}
			return json.Marshal(admitted)
		}}
		if err := c.verifyRustFSStageAdmission(t.Context(), record); (err != nil) != injected {
			t.Fatalf("dry-run with injected=%t returned %v", injected, err)
		}
	}
}

func rustFSStageFixture() rustFSStageRecord {
	original := rustFSFixtureUID(4)
	pv := "pvc-" + original
	return rustFSStageRecord{
		Run: "12345678901", Source: strings.Repeat("a", 40),
		AttemptRun: "12345678901", AttemptSource: strings.Repeat("a", 40),
		Node: "prod-worker-1", Confirmation: strings.Repeat("b", 64),
		Original:       benchmarkResource{Name: rustFSClaim, Namespace: rustFSNamespace, UID: original},
		OriginalPV:     benchmarkResource{Name: pv, UID: rustFSFixtureUID(5)},
		OriginalVolume: benchmarkResource{Name: pv, Namespace: "longhorn-system", UID: rustFSFixtureUID(6)},
	}
}

func TestRustFSStageDetachedReadback(t *testing.T) {
	tests := []string{"detached target", "foreign target consumer", "native ticket remains", "inline CSI attachment remains", "idle PV alias remains"}
	for _, test := range tests {
		t.Run(test, func(t *testing.T) {
			r := rustFSStageFixture()
			claim := rustFSStageClaim(r)
			metadata := valueObject(claim, "metadata")
			metadata["uid"], metadata["resourceVersion"] = rustFSFixtureUID(11), "23"
			r.Claim = benchmarkIdentity(claim)
			r.Probe = benchmarkResource{Name: r.probeName(), Namespace: rustFSNamespace, UID: rustFSFixtureUID(12)}
			r.ProbeRun = r.AttemptRun
			handle := "pvc-" + r.Claim.UID
			valueObject(claim, "spec")["volumeName"] = handle
			claim["status"] = object{"phase": "Bound"}
			pv := rustFSObject("v1", "PersistentVolume", "", handle, 13,
				object{"persistentVolumeReclaimPolicy": "Retain", "storageClassName": "longhorn-v2",
					"volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"}, "capacity": object{"storage": rustFSSize},
					"csi":      object{"driver": "driver.longhorn.io", "volumeHandle": handle},
					"claimRef": object{"name": rustFSTarget, "namespace": rustFSNamespace, "uid": r.Claim.UID}},
				object{"phase": "Bound"})
			backend := rustFSObject("longhorn.io/v1beta2", "Volume", "longhorn-system", handle, 14,
				object{"dataEngine": "v2", "size": rustFSBytes}, object{"state": "detached"})
			r.PV, r.Volume = benchmarkIdentity(pv), benchmarkIdentity(backend)
			ticket := rustFSObject("longhorn.io/v1beta2", "VolumeAttachment", "longhorn-system", handle, 15,
				object{"volume": handle}, object{})
			valueObject(ticket, "metadata")["ownerReferences"] = []any{
				object{"apiVersion": "longhorn.io/v1beta2", "kind": "Volume", "name": handle, "uid": r.Volume.UID},
			}
			pods, csi, pvs := []object{}, []object{}, []object{pv}
			switch test {
			case "idle PV alias remains":
				pvs = append(pvs, rustFSObject("v1", "PersistentVolume", "", "unexpected-alias", 17,
					object{"csi": object{"driver": "driver.longhorn.io", "volumeHandle": handle}}, object{"phase": "Available"}))
			case "foreign target consumer":
				pods = append(pods, rustFSObject("v1", "Pod", rustFSNamespace, "someone-elses-pod", 16,
					object{"volumes": []any{object{"persistentVolumeClaim": object{"claimName": rustFSTarget}}}}, nil))
			case "native ticket remains":
				valueObject(ticket, "spec")["attachmentTickets"] = object{"probe": object{}}
			case "inline CSI attachment remains":
				csi = append(csi, object{"spec": object{"source": object{"inlineVolumeSpec": object{"csi": object{"volumeHandle": handle}}}}})
			}
			readback := map[string]any{
				"pods --output=json --namespace=ate-system":                                              object{"items": pods},
				"persistentvolumeclaim rustfs-data-v2 --output=json --namespace=ate-system":              claim,
				"persistentvolumes --output=json":                                                        object{"items": pvs},
				"volumes.longhorn.io " + handle + " --output=json --namespace=longhorn-system":           backend,
				"volumeattachments.longhorn.io " + handle + " --output=json --namespace=longhorn-system": ticket,
				"volumeattachments.storage.k8s.io --output=json":                                         object{"items": csi},
			}
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if data != nil || program != "kubectl" || len(args) < 4 || args[2] != "get" {
					t.Fatalf("unexpected stage readback command: %s %v", program, args)
				}
				request := strings.Join(args[3:], " ")
				if request == "pod "+r.Probe.Name+" --output=json --namespace=ate-system --ignore-not-found" {
					return nil, nil
				}
				response, ok := readback[request]
				if !ok {
					t.Fatalf("unexpected stage readback request: %s", request)
				}
				return json.Marshal(response)
			}}
			err := c.verifyRustFSStageDetached(t.Context(), r)
			if (err == nil) != (test == "detached target") {
				t.Fatalf("unexpected detached readback: %v", err)
			}
		})
	}
}
