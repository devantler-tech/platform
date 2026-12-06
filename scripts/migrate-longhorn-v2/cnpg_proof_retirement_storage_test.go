package main

import "testing"

func TestCNPGProofRetirementStorageBindsOnlyTheIsolatedClaimAndBackend(t *testing.T) {
	record := recoveredArchiveReceiptFixture(t)
	record.Phase = cnpgArchiveCredentialRetired
	restored := newRecoveredStorageFixture(t)
	tests := map[string]func(object, object, object, object){
		"owned and still retained": nil,
		"namespace was recreated": func(ns, _, _, _ object) {
			valueObject(ns, "metadata")["uid"] = "99999999-1234-4555-8666-111111111111"
		},
		"namespace belongs to another run": func(ns, _, _, _ object) {
			valueObject(ns, "metadata", "labels")["storage.platform.devantler.tech/recovery-run"] = "4321"
		},
		"cluster scope points at a serving database": func(_, cluster, _, _ object) {
			valueObject(cluster, "metadata")["namespace"] = "umami"
		},
		"the current claim is a replacement": func(_, _, claim, _ object) {
			valueObject(claim, "metadata")["uid"] = "99999999-1234-4555-8666-111111111111"
		},
		"claim is about to be deleted": func(_, _, claim, _ object) {
			valueObject(claim, "metadata")["deletionTimestamp"] = "2026-12-05T15:00:00Z"
		},
		"PV now refers to another backend": func(_, _, _, pv object) {
			valueObject(pv, "spec", "csi")["volumeHandle"] = "another-backend"
		},
		"PV policy changed before retirement intent": func(_, _, _, pv object) {
			valueObject(pv, "spec")["persistentVolumeReclaimPolicy"] = "Delete"
		},
	}
	for name, drift := range tests {
		t.Run(name, func(t *testing.T) {
			f := restored.copyBindingObjects(t)
			ns := object{
				"apiVersion": "v1", "kind": "Namespace",
				"metadata": object{
					"name": record.Resources["Namespace"].Name, "uid": record.Resources["Namespace"].UID, "resourceVersion": "1",
					"labels": object{"app.kubernetes.io/managed-by": "github-actions", "storage.platform.devantler.tech/recovery-run": record.Run,
						"pod-security.kubernetes.io/enforce": "restricted"},
				},
				"status": object{"phase": "Active"},
			}
			if drift != nil {
				drift(ns, f.cluster, f.claim, f.pv)
			}
			err := verifyCNPGProofRetirementStorage(record, ns, f.cluster, f.claim, f.pv, "Retain")
			if (err != nil) != (drift != nil) {
				t.Fatalf("unexpected recovered storage retirement qualification: %v", err)
			}
		})
	}
}
