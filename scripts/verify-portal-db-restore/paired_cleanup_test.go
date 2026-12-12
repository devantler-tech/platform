package main

import (
	"context"

	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestPairedCleanupWaitsForOwnedStorageAndReaders(t *testing.T) {
	f := &pairedCleanupFixture{hasNamespace: true}
	if err := f.client(t).cleanupPaired("5678", cleanupFixtureUID); err != nil {
		t.Fatal(err)
	}
	if f.deletions != 1 || f.volumeReads != 2 || f.readerReads < 6 {
		t.Fatalf("cleanup did not verify both storage and RBAC: %+v", f)
	}
	if err := f.client(t).cleanupPaired("5678", cleanupFixtureUID); err != nil || f.deletions != 1 {
		t.Fatalf("cleanup was not safely repeatable: %v, %d deletions", err, f.deletions)
	}
}

func TestPairedCleanupRefusesForeignOrIncompleteResources(t *testing.T) {
	for _, test := range []struct {
		name      string
		uid       string
		before    string
		deletions int
	}{
		{name: "missing UID", before: "namespace"},
		{name: "foreign namespace UID", uid: "10000000-0000-4000-8000-000000000009", before: "namespace"},
		{name: "foreign reader", uid: cleanupFixtureUID, before: "foreign reader"},
		{name: "storage retained", uid: cleanupFixtureUID, before: "retain", deletions: 1},
		{name: "namespace replaced during cleanup", uid: cleanupFixtureUID, before: "replacement", deletions: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := &pairedCleanupFixture{hasNamespace: true, fault: test.before}
			if err := f.client(t).cleanupPaired("5678", test.uid); !errors.Is(err, errRefused) || f.deletions != test.deletions {
				t.Fatalf("unexpected result: %v, %d deletions", err, f.deletions)
			}
		})
	}
}

func TestPairedCleanupRecoversOnlyTheRecordedCreationMarker(t *testing.T) {
	for _, trial := range []struct {
		name, foundMarker, wantMarker, recordedUID string
		deletions                                  int
		late                                       bool
	}{
		{name: "lost creation response", foundMarker: cleanupFixtureMark, wantMarker: cleanupFixtureMark, deletions: 1},
		{name: "late creation", foundMarker: cleanupFixtureMark, wantMarker: cleanupFixtureMark, deletions: 1, late: true},
		{name: "foreign marker", foundMarker: strings.Repeat("b", 64), wantMarker: cleanupFixtureMark},
		{name: "no marker on existing namespace", wantMarker: cleanupFixtureMark},
		{name: "missing marker from workflow", foundMarker: cleanupFixtureMark},
		{name: "recorded UID disagrees", foundMarker: cleanupFixtureMark, wantMarker: cleanupFixtureMark,
			recordedUID: "10000000-0000-4000-8000-000000000009"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			f := &pairedCleanupFixture{hasNamespace: !trial.late, marker: trial.foundMarker}
			if trial.late {
				f.fault = "late creation"
			}
			err := f.client(t).cleanupPairedCreation("5678", trial.recordedUID, trial.wantMarker)
			if (err == nil) != (trial.deletions > 0) || f.deletions != trial.deletions {
				t.Fatalf("unexpected setup recovery: %v, %d deletions", err, f.deletions)
			}
		})
	}
}

const cleanupFixtureUID = "10000000-0000-4000-8000-000000000001"
const cleanupFixtureNamespace = "portal-recovery-5678"
const cleanupFixtureMark = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type pairedCleanupFixture struct {
	hasNamespace   bool
	fault          string
	marker         string
	namespaceReads int
	deletions      int
	volumeReads    int
	readerReads    int
}

func (f *pairedCleanupFixture) client(t *testing.T) client {
	return client{ctx: t.Context(), command: func(_ context.Context, args []string, input []byte) ([]byte, error) {
		switch strings.Join(args[3:], " ") {
		case "get namespaces " + cleanupFixtureNamespace + " --ignore-not-found=true -o json":
			f.namespaceReads++
			if f.fault == "late creation" && f.namespaceReads == 2 {
				f.hasNamespace = true
			}
			if !f.hasNamespace {
				if f.fault == "replacement" && f.volumeReads == 2 {
					return json.Marshal(cleanupFixtureNamespaceObject("10000000-0000-4000-8000-000000000009"))
				}
				return nil, nil
			}
			namespace := cleanupFixtureNamespaceObject(cleanupFixtureUID)
			if f.marker != "" {
				namespace["metadata"].(object)["annotations"] = object{pairedCreationMarkAnnotation: f.marker}
			}
			return json.Marshal(namespace)
		case "get clusterroles.rbac.authorization.k8s.io " + cleanupFixtureNamespace + " --ignore-not-found=true -o json":
			return f.reader("ClusterRole")
		case "get clusterrolebindings.rbac.authorization.k8s.io " + cleanupFixtureNamespace + " --ignore-not-found=true -o json":
			return f.reader("ClusterRoleBinding")
		case "delete --raw=/api/v1/namespaces/" + cleanupFixtureNamespace + " -f -":
			if f.deletions != 0 || !f.hasNamespace {
				t.Fatal("extra namespace deletion")
			}
			var options object
			if json.Unmarshal(input, &options) != nil || str(options, "preconditions", "uid") != cleanupFixtureUID ||
				str(options, "propagationPolicy") != "Foreground" || str(options, "kind") != "DeleteOptions" {
				t.Fatalf("unsafe delete options: %s", input)
			}
			f.deletions++
			f.hasNamespace = false
			return nil, nil
		case "wait --for=delete namespace/" + cleanupFixtureNamespace + " --timeout=10m":
			return nil, nil
		case "get persistentvolumes -o json":
			f.volumeReads++
			items := []object{}
			if f.volumeReads == 1 {
				policy := "Delete"
				if f.fault == "retain" {
					policy = "Retain"
				}
				items = append(items, object{"spec": object{"claimRef": object{"namespace": cleanupFixtureNamespace}, "persistentVolumeReclaimPolicy": policy}})
			}
			return json.Marshal(object{"items": items})
		default:
			t.Fatalf("unexpected Kubernetes request %q", args)
			return nil, errRefused
		}
	}}
}

func (f *pairedCleanupFixture) reader(kind string) ([]byte, error) {
	f.readerReads++
	if !f.hasNamespace && f.volumeReads > 1 {
		return nil, nil
	}
	uid := cleanupFixtureUID
	if f.fault == "foreign reader" {
		uid = "10000000-0000-4000-8000-000000000009"
	}
	meta := metadata(cleanupFixtureNamespace, "", "5678")
	delete(meta, "namespace")
	meta["ownerReferences"] = []object{{"apiVersion": "v1", "kind": "Namespace", "name": cleanupFixtureNamespace, "uid": uid}}
	return json.Marshal(object{"apiVersion": restoreRBAC + "/v1", "kind": kind, "metadata": meta})
}

func cleanupFixtureNamespaceObject(uid string) object {
	meta := metadata(cleanupFixtureNamespace, "", "5678")
	delete(meta, "namespace")
	meta["uid"] = uid
	meta["labels"].(object)["pod-security.kubernetes.io/enforce"] = "restricted"
	return object{"apiVersion": "v1", "kind": "Namespace", "metadata": meta}
}
