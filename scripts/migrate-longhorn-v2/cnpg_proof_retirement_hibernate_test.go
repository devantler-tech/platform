package main

import "testing"

func TestCNPGProofRequiresConfirmedHibernation(t *testing.T) {
	for _, trial := range []struct {
		mode, status, reason string
		confirmed            bool
	}{
		{"on", "True", "Hibernated", true},
		{"off", "True", "Hibernated", false},
		{"on", "False", "Hibernated", false},
		{"on", "True", "Hibernating", false},
		{"on", "", "", false},
	} {
		cluster := object{
			"metadata": object{"annotations": object{cnpgHibernationAnnotation: trial.mode}},
			"status": object{"conditions": []any{object{
				"type": cnpgHibernationAnnotation, "status": trial.status, "reason": trial.reason,
			}}},
		}
		if got := cnpgProofHibernated(cluster); got != trial.confirmed {
			t.Errorf("%+v: hibernated=%t", trial, got)
		}
	}
}

func TestCNPGProofHibernationPatchIsLimitedToTheOwnedRestore(t *testing.T) {
	record := recoveredArchiveReceiptFixture(t)
	record.Phase = cnpgArchiveCredentialRetired
	restoredCluster := newRecoveredStorageFixture(t).cluster
	tests := []struct {
		name        string
		change      func(object)
		wantPath    string
		wantRefusal bool
	}{
		{name: "first annotation", wantPath: "/metadata/annotations"},
		{name: "keeps existing annotation", change: func(cluster object) {
			valueObject(cluster, "metadata")["annotations"] = object{"keep": "unchanged"}
		}, wantPath: "/metadata/annotations/cnpg.io~1hibernation"},
		{name: "already requested", change: func(cluster object) {
			valueObject(cluster, "metadata")["annotations"] = object{"cnpg.io/hibernation": "on"}
		}},
		{name: "explicit hibernation disagreement", change: func(cluster object) {
			valueObject(cluster, "metadata")["annotations"] = object{"cnpg.io/hibernation": "off"}
		}, wantRefusal: true},
		{name: "source cluster is untouched", change: func(cluster object) {
			valueObject(cluster, "metadata")["namespace"] = "umami"
		}, wantRefusal: true},
		{name: "replacement object is untouched", change: func(cluster object) {
			valueObject(cluster, "metadata")["uid"] = "99999999-1234-4555-8666-111111111111"
		}, wantRefusal: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster, err := cloneRecoverySpec(restoredCluster)
			if err != nil {
				t.Fatal(err)
			}
			delete(valueObject(cluster, "metadata"), "annotations")
			if tt.change != nil {
				tt.change(cluster)
			}
			patch, err := cnpgProofHibernationPatch(record, cluster)
			if (err != nil) != tt.wantRefusal {
				t.Fatalf("unexpected hibernation admission: %v", err)
			}
			if tt.wantPath == "" {
				if len(patch) != 0 {
					t.Fatal("declined or already hibernating instance received a write")
				}
				return
			}
			if len(patch) != 1 || text(patch[0], "op") != "add" || text(patch[0], "path") != tt.wantPath {
				t.Fatal("patch alters fields beyond its hibernation annotation")
			}
		})
	}
}
