package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestKubescapeReclaimRequiresTheExactReleasedScratch(t *testing.T) {
	scope := kubescapeReplayPrefix + kubescapeReplayTestRun
	claim := benchmarkResource{Name: kubescapeReplayClaim, Namespace: scope, UID: rustFSFixtureUID(182)}
	pvName := "pvc-" + claim.UID
	storage := filesystemReplayStorage{
		Pod:   benchmarkResource{Name: "storage-123-45678", Namespace: scope, UID: rustFSFixtureUID(183)},
		Claim: claim, PV: benchmarkResource{Name: pvName, UID: rustFSFixtureUID(184)},
		Volume: benchmarkResource{Name: pvName, Namespace: "longhorn-system", UID: rustFSFixtureUID(185)},
	}
	for _, test := range []struct {
		name        string
		phase       string
		policy      string
		started     bool
		alias       bool
		replacement bool
		consumer    bool
		attached    bool
		gone        bool
		want        bool
	}{
		{name: "exact released retained PV with no attachments", phase: "Released", policy: "Retain", want: true},
		{name: "claim disappeared but PV is still Bound", phase: "Bound", policy: "Retain"},
		{name: "unrecorded Delete policy", phase: "Released", policy: "Delete"},
		{name: "readback after an admitted reclaim", phase: "Released", policy: "Delete", started: true, want: true},
		{name: "replaced claim with the same name", phase: "Released", policy: "Retain", replacement: true},
		{name: "another Pod still references the scratch claim", phase: "Released", policy: "Retain", consumer: true},
		{name: "foreign PV refers to the same backend", phase: "Released", policy: "Retain", alias: true},
		{name: "released PV still has an attached backend", phase: "Released", policy: "Retain", attached: true},
		{name: "PV disappeared before reclaim was admitted", gone: true},
		{name: "PV disappeared during admitted reclaim", gone: true, started: true, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			pv := rustFSObject("v1", "PersistentVolume", "", pvName, 184, object{
				"claimRef":         object{"uid": claim.UID, "name": claim.Name, "namespace": claim.Namespace},
				"csi":              object{"driver": "driver.longhorn.io", "volumeHandle": pvName},
				"storageClassName": "longhorn-v2", "persistentVolumeReclaimPolicy": test.policy,
				"accessModes": []any{"ReadWriteOnce"}, "volumeMode": "Filesystem",
			}, object{"phase": test.phase})
			state := "detached"
			if test.attached {
				state = "attached"
			}
			volume := rustFSObject("longhorn.io/v1beta2", "Volume", "longhorn-system", pvName, 185,
				object{"dataEngine": "v2"}, object{"state": state})
			ticket := rustFSObject("longhorn.io/v1beta2", "VolumeAttachment", "longhorn-system", pvName, 186,
				object{"volume": pvName}, nil)
			valueObject(ticket, "metadata")["ownerReferences"] = []any{
				object{"apiVersion": "longhorn.io/v1beta2", "kind": "Volume", "name": pvName, "uid": storage.Volume.UID},
			}
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if len(data) != 0 || program != "kubectl" || len(args) < 4 || args[2] != "get" {
					t.Fatalf("the readback issued a write: %s %v", program, args)
				}
				items := []object{}
				switch args[3] {
				case "persistentvolumeclaims":
					if test.replacement {
						items = append(items, rustFSObject("v1", "PersistentVolumeClaim", scope, claim.Name, 187, nil, nil))
					}
				case "persistentvolumes":
					if !test.gone {
						items = append(items, pv)
					}
					if test.alias {
						alias := cloneKubescapeReplayFixture(pv)
						meta := valueObject(alias, "metadata")
						meta["name"], meta["uid"] = "foreign-pv", rustFSFixtureUID(188)
						items = append(items, alias)
					}
				case "pod":
					return nil, nil
				case "pods":
					if test.consumer {
						spec := object{"volumes": []any{object{
							"name": "unexpected", "persistentVolumeClaim": object{"claimName": claim.Name},
						}}}
						items = append(items, rustFSObject("v1", "Pod", scope, "other-reader", 189, spec, nil))
					}
				case "volumes.longhorn.io":
					return json.Marshal(volume)
				case "volumeattachments.longhorn.io":
					return json.Marshal(ticket)
				case "volumeattachments.storage.k8s.io":
				default:
					return nil, errors.New("unexpected fixture request")
				}
				return json.Marshal(object{"items": items})
			}}
			selected, err := readReleasedKubescapeScratch(t.Context(), c, storage, test.started)
			if (err == nil) != test.want || test.want && (selected == nil) != test.gone {
				t.Fatalf("released storage result: PV present=%t err=%v, want accepted=%t", selected != nil, err, test.want)
			}
		})
	}
}

func TestKubescapeRetirementCannotSkipTheClaimReleaseRecord(t *testing.T) {
	j := kubescapeReplayJournal{Record: kubescapeReplayRecord{
		Retirement: kubescapeRetireVerifier,
		Result:     &benchmarkResource{Name: "verified-restore", Namespace: "velero", UID: rustFSFixtureUID(192)},
	}}
	c := client{run: func(context.Context, []byte, string, ...string) ([]byte, error) {
		t.Fatal("an out-of-order reclaim reached Kubernetes")
		return nil, nil
	}}
	if err := j.setKubescapeRetirement(t.Context(), c, kubescapeReclaimScratch); err == nil {
		t.Fatal("the journal changed to reclaim without recording claim release")
	}
}
