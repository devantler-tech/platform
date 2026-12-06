package main

import (
	"reflect"
	"testing"
)

const (
	archiveFixtureNamespace = "longhorn-archive-123"
	archiveFixtureOwner     = "123:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	archiveFixtureClaimUID  = "d60ec596-93d6-4d86-b033-76259c04a96b"
)

func releasedArchiveFixture() detachedV1Fixture {
	f := detachedFixture()
	valueObject(f.pv, "status")["phase"] = "Released"
	spec := valueObject(f.pv, "spec")
	spec["accessModes"] = []any{"ReadWriteOnce"}
	spec["volumeMode"] = "Filesystem"
	valueObject(spec, "csi")["fsType"] = "ext4"
	ref := valueObject(spec, "claimRef")
	ref["apiVersion"], ref["kind"], ref["resourceVersion"] = "v1", "PersistentVolumeClaim", "7"
	valueObject(f.volume, "spec")["encrypted"] = false
	valueObject(f.volume, "spec")["accessMode"] = "rwo"
	f.claim = nil
	return f
}

func TestReleasedV1ArchiveRebindUsesTheOwnedPendingClaim(t *testing.T) {
	f := releasedArchiveFixture()
	observed, err := bindDetachedV1Source(f.pv, nil, f.volume, f.tickets, f.pods, f.attachments)
	if err != nil {
		t.Fatal(err)
	}
	archive, err := newReleasedV1Archive(f.pv, nil, f.volume, f.tickets, f.attachments, observed.Digest)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := archive.claim(archiveFixtureNamespace, archiveFixtureOwner)
	if err != nil || text(claim, "metadata", "namespace") != archiveFixtureNamespace ||
		text(claim, "spec", "volumeName") != detachedFixturePV || text(claim, "spec", "storageClassName") != "longhorn" ||
		text(claim, "spec", "resources", "requests", "storage") != "10Gi" ||
		text(claim, "metadata", "labels", "velero.io/exclude-from-backup") != "true" || value(claim, "spec", "dataSource") != nil {
		t.Fatalf("unexpected archive PVC: %v", err)
	}
	meta := valueObject(claim, "metadata")
	meta["uid"], meta["resourceVersion"] = archiveFixtureClaimUID, "71"
	claim["status"] = object{"phase": "Pending"}

	tests, err := archive.bindChanges(f.pv, claim, archiveFixtureNamespace, archiveFixtureOwner)
	if err != nil || len(tests) != 4 ||
		!reflect.DeepEqual(tests[0], object{"op": "test", "path": "/spec/claimRef", "value": valueObject(f.pv, "spec", "claimRef")}) ||
		text(tests[3], "value", "uid") != archiveFixtureClaimUID {
		t.Fatalf("unexpected rebind changes: %v", err)
	}
	valueObject(claim, "status")["phase"] = "Bound"
	if _, err := archive.bindChanges(f.pv, claim, archiveFixtureNamespace, archiveFixtureOwner); err == nil {
		t.Fatal("accepted a PVC already bound by another operation")
	}
	valueObject(claim, "status")["phase"] = "Pending"
	valueObject(claim, "spec")["volumeName"] = "pvc-other"
	if _, err := archive.bindChanges(f.pv, claim, archiveFixtureNamespace, archiveFixtureOwner); err == nil {
		t.Fatal("accepted the wrong prebinding")
	}
}

func TestReleasedV1ArchiveRejectsAnUnsafeOrReplacedOriginal(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		change func(detachedV1Fixture)
	}{
		{"encrypted", func(f detachedV1Fixture) { valueObject(f.volume, "spec")["encrypted"] = true }},
		{"unknown encryption", func(f detachedV1Fixture) { delete(valueObject(f.volume, "spec"), "encrypted") }},
		{"filesystem mismatch", func(f detachedV1Fixture) { valueObject(f.pv, "spec", "csi")["fsType"] = "xfs" }},
		{"CSI credential", func(f detachedV1Fixture) {
			valueObject(f.pv, "spec", "csi")["nodeStageSecretRef"] = object{"name": "excluded"}
		}},
		{"unexpected mount option", func(f detachedV1Fixture) { valueObject(f.pv, "spec")["mountOptions"] = []any{"discard"} }},
		{"multiwriter", func(f detachedV1Fixture) { valueObject(f.pv, "spec")["accessModes"] = []any{"ReadWriteMany"} }},
		{"unexpected owner", func(f detachedV1Fixture) {
			valueObject(f.pv, "metadata")["ownerReferences"] = []any{object{"name": "another-owner"}}
		}},
		{"changed source", func(f detachedV1Fixture) { valueObject(f.volume, "metadata")["uid"] = archiveFixtureClaimUID }},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := releasedArchiveFixture()
			original, err := bindDetachedV1Source(f.pv, nil, f.volume, f.tickets, f.pods, f.attachments)
			if err != nil {
				t.Fatal(err)
			}
			scenario.change(f)
			if _, err := newReleasedV1Archive(f.pv, nil, f.volume, f.tickets, f.attachments, original.Digest); err == nil {
				t.Fatal("accepted an unsafe or changed historical original")
			}
		})
	}
}

func TestReleasedV1ArchiveRestorationRequiresTheRetiredExactTemporaryClaim(t *testing.T) {
	f := releasedArchiveFixture()
	observed, err := bindDetachedV1Source(f.pv, nil, f.volume, f.tickets, f.pods, f.attachments)
	if err != nil {
		t.Fatal(err)
	}
	archive, err := newReleasedV1Archive(f.pv, nil, f.volume, f.tickets, f.attachments, observed.Digest)
	if err != nil {
		t.Fatal(err)
	}
	oldReference := valueObject(f.pv, "spec", "claimRef")
	temporaryRef := object{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim", "namespace": archiveFixtureNamespace,
		"name": "original-v1", "uid": archiveFixtureClaimUID, "resourceVersion": "71",
	}
	valueObject(f.pv, "spec")["claimRef"] = temporaryRef
	changes, err := archive.restoreChanges(f.pv, nil, f.volume, f.tickets, f.attachments, archiveFixtureNamespace, archiveFixtureOwner, archiveFixtureClaimUID)
	if err != nil || len(changes) != 4 ||
		!reflect.DeepEqual(changes[3], object{"op": "replace", "path": "/spec/claimRef", "value": oldReference}) {
		t.Fatalf("the exact original claim reference must be restored: %v", err)
	}
	if _, err := archive.restoreChanges(f.pv, nil, f.volume, f.tickets, f.attachments, archiveFixtureNamespace, archiveFixtureOwner, detachedFixtureClaimUID); err == nil {
		t.Fatal("accepted a different archive claim UID")
	}
	if _, err := archive.restoreChanges(f.pv, object{}, f.volume, f.tickets, f.attachments, archiveFixtureNamespace, archiveFixtureOwner, archiveFixtureClaimUID); err == nil {
		t.Fatal("accepted a temporary claim that still exists")
	}
	valueObject(f.pv, "status")["phase"] = "Bound"
	if _, err := archive.restoreChanges(f.pv, nil, f.volume, f.tickets, f.attachments, archiveFixtureNamespace, archiveFixtureOwner, archiveFixtureClaimUID); err == nil {
		t.Fatal("accepted a source that is not Released")
	}
	valueObject(f.pv, "status")["phase"] = "Released"
	valueObject(f.tickets, "spec", "attachmentTickets")["late-request"] = object{}
	if _, err := archive.restoreChanges(f.pv, nil, f.volume, f.tickets, f.attachments, archiveFixtureNamespace, archiveFixtureOwner, archiveFixtureClaimUID); err == nil {
		t.Fatal("accepted a late native attachment")
	}
}

func TestReleasedV1ArchiveBindingAcceptsOnlyItsExactOwnedClaim(t *testing.T) {
	f := releasedArchiveFixture()
	s, err := bindDetachedV1Source(f.pv, nil, f.volume, f.tickets, f.pods, f.attachments)
	if err != nil {
		t.Fatal(err)
	}
	a, err := newReleasedV1Archive(f.pv, nil, f.volume, f.tickets, f.attachments, s.Digest)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := a.claim(archiveFixtureNamespace, archiveFixtureOwner)
	if err != nil {
		t.Fatal(err)
	}
	metadata := valueObject(claim, "metadata")
	metadata["uid"], metadata["resourceVersion"] = archiveFixtureClaimUID, "71"
	claim["status"] = object{"phase": "Bound"}
	valueObject(f.pv, "spec")["claimRef"] = object{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim", "name": releasedV1ArchiveClaim,
		"namespace": archiveFixtureNamespace, "uid": archiveFixtureClaimUID,
	}
	valueObject(f.pv, "status")["phase"] = "Bound"
	if !a.matchesBoundArchiveClaim(f.pv, claim, archiveFixtureNamespace, archiveFixtureOwner, archiveFixtureClaimUID) {
		t.Fatal("refused the exact native Bound claim")
	}
	valueObject(f.pv, "spec", "claimRef")["namespace"] = "wedding-app"
	if a.matchesBoundArchiveClaim(f.pv, claim, archiveFixtureNamespace, archiveFixtureOwner, archiveFixtureClaimUID) {
		t.Fatal("accepted a claimRef outside the isolated archive namespace")
	}
}
