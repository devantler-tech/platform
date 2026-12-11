package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestReleasedV1ArchiveReadsBackTheCommittedBindingAfterResponseLoss(t *testing.T) {
	f := releasedArchiveFixture()
	ref := valueObject(f.pv, "spec", "claimRef")
	ref["namespace"], ref["name"] = "wedding-app", "wedding-db-1"
	valueObject(f.pv, "spec")["storageClassName"] = "longhorn-wffc"
	valueObject(f.pv, "spec", "capacity")["storage"] = "2Gi"
	valueObject(f.volume, "spec")["size"] = "2147483648"
	observed, err := bindDetachedV1Source(f.pv, nil, f.volume, f.tickets, f.pods, f.attachments)
	if err != nil {
		t.Fatal(err)
	}
	source, err := newReleasedV1Archive(f.pv, nil, f.volume, f.tickets, f.attachments, observed.Digest)
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("a", 40)
	r := releasedV1ArchiveRecord{
		Run: "123", Source: sha, AttemptRun: "123", AttemptSource: sha, Node: "prod-worker-1",
		Confirmation: observed.Digest, SourceVolume: source, Phase: "source-bind-requested",
		Namespace:      benchmarkResource{Name: archiveFixtureNamespace, UID: "55ab4f0e-d09b-4c0a-a1ee-eb6bbd05a7d6"},
		Destination:    benchmarkResource{Name: releasedV1ArchiveDestination, Namespace: archiveFixtureNamespace, UID: "62136f91-2439-4c20-99e9-c91ece6cd9de"},
		Initializer:    benchmarkResource{Name: "initialize-archive-destination", Namespace: archiveFixtureNamespace, UID: "a61cc896-ab5f-498f-b1fc-b55febb32b66"},
		PV:             benchmarkResource{Name: "pvc-62136f91-2439-4c20-99e9-c91ece6cd9de", UID: "fe331818-e06a-4a46-889f-41ac49fcce72"},
		Volume:         benchmarkResource{Name: "pvc-62136f91-2439-4c20-99e9-c91ece6cd9de", Namespace: "longhorn-system", UID: "fc234cb1-e992-4d08-9eb3-06c0882afc90"},
		TemporaryClaim: benchmarkResource{Name: releasedV1ArchiveClaim, Namespace: archiveFixtureNamespace, UID: archiveFixtureClaimUID},
	}
	a, err := r.assets()
	if err != nil || !r.valid() {
		t.Fatal("invalid binding fixture")
	}
	claim, err := source.claim(a.scope(), a.owner())
	if err != nil {
		t.Fatal(err)
	}
	valueObject(claim, "metadata")["uid"], valueObject(claim, "metadata")["resourceVersion"] = archiveFixtureClaimUID, "71"
	claim["status"] = object{"phase": "Pending"}
	namespace := a.namespace()
	valueObject(namespace, "metadata")["uid"], valueObject(namespace, "metadata")["resourceVersion"] = r.Namespace.UID, "18"
	namespace["status"] = object{"phase": "Active"}
	initial := r
	initial.Phase, initial.Namespace, initial.Destination, initial.Initializer, initial.PV, initial.Volume, initial.TemporaryClaim =
		"namespace-requested", benchmarkResource{}, benchmarkResource{}, benchmarkResource{}, benchmarkResource{}, benchmarkResource{}, benchmarkResource{}
	cm, err := initial.configMap()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	valueObject(cm, "data")["record"] = string(raw)
	valueObject(cm, "metadata")["uid"], valueObject(cm, "metadata")["resourceVersion"] = "9dbfd538-c7fc-4ed8-b12c-261b0265feb1", "70"
	writes := 0
	c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
		if program == "git" {
			return []byte(sha + "\trefs/heads/main\n"), nil
		}
		if args[2] == "patch" {
			writes++
			var patch []object
			if json.Unmarshal(data, &patch) != nil || len(patch) != 6 ||
				text(patch[0], "value") != source.PVUID || text(patch[1], "value") != "42" ||
				text(patch[2], "path") != "/spec/claimRef" || text(patch[5], "value", "uid") != archiveFixtureClaimUID {
				t.Fatal("the patch does not prove the observed PV and exact replacement claim")
			}
			valueObject(f.pv, "spec")["claimRef"] = value(patch[5], "value")
			valueObject(f.pv, "status")["phase"], valueObject(claim, "status")["phase"] = "Bound", "Bound"
			return nil, errors.New("connection dropped after patch")
		}
		switch args[3] {
		case "persistentvolume":
			return json.Marshal(f.pv)
		case "persistentvolumeclaim":
			if args[4] == releasedV1ArchiveClaim {
				return json.Marshal(claim)
			}
			return nil, nil
		case "namespace":
			return json.Marshal(namespace)
		case "configmap":
			return json.Marshal(cm)
		case "volumes.longhorn.io":
			return json.Marshal(f.volume)
		case "volumeattachments.longhorn.io":
			return json.Marshal(f.tickets)
		case "volumeattachments.storage.k8s.io":
			return json.Marshal(object{"items": []object{}})
		default:
			t.Fatalf("unexpected resource %q", args[3])
			return nil, nil
		}
	}}
	for range 2 {
		if err := c.bindReleasedV1ArchiveSource(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}
	if writes != 1 {
		t.Fatalf("retry wrote the PV reference %d times", writes)
	}
}
