package main

import (
	"strings"
	"testing"
)

func TestFleetDMReleasePausePreservesExistingAnnotations(t *testing.T) {
	run, source := "7100001", strings.Repeat("a", 40)
	owner := run + ":" + source
	for _, drift := range []string{"", "somebody else paused it", "already reconciling", "revision moved", "observed generation stale", "wrong release UID"} {
		t.Run(drift, func(t *testing.T) {
			original := benchmarkResource{Name: fleetDMNamespace, Namespace: fleetDMNamespace, UID: "10000000-0000-0000-0000-000000000001"}
			release := object{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease", "metadata": object{
				"name": original.Name, "namespace": original.Namespace, "uid": original.UID, "generation": float64(8),
				"resourceVersion": "93", "annotations": object{"example.test/app": "keep"},
			}, "spec": object{"chart": object{"spec": object{"version": fleetDMMySQLChartVersion}}},
				"status": object{"observedGeneration": float64(8), "lastAttemptedRevision": fleetDMMySQLChartVersion,
					"conditions": readyConditions()},
			}
			switch drift {
			case "somebody else paused it":
				valueObject(release, "metadata", "annotations")[fleetDMFluxReconcile] = "disabled"
			case "already reconciling":
				conditions := append(readyConditions(), object{"type": "Reconciling", "status": "True"})
				valueObject(release, "status")["conditions"] = conditions
			case "revision moved":
				valueObject(release, "status")["lastAttemptedRevision"] = "another-chart"
			case "observed generation stale":
				valueObject(release, "status")["observedGeneration"] = float64(7)
			case "wrong release UID":
				valueObject(release, "metadata")["uid"] = "10000000-0000-0000-0000-000000000002"
			}
			changes, err := fleetDMPauseReleaseChanges(release, original, run, source)
			if (err == nil) != (drift == "") {
				t.Fatalf("unexpected pause result %v", err)
			}
			if drift != "" {
				return
			}
			annotations := valueObject(changes[0], "value")
			if annotations["example.test/app"] != "keep" || annotations[fleetDMFluxReconcile] != "disabled" ||
				annotations[fleetDMPauseOwner] != owner || value(changes[1], "value") != true ||
				text(release, "metadata", "annotations", fleetDMFluxReconcile) != "" {
				t.Fatal("the plan changed unrelated state or omitted an owned reconciliation fence")
			}
			valueObject(release, "metadata")["annotations"] = annotations
			valueObject(release, "spec")["suspend"] = true
			restoration, err := fleetDMRestoreReleaseChanges(release, original, run, source, false)
			if err != nil || len(restoration) != 4 || text(restoration[3], "op") != "remove" || text(restoration[3], "path") != "/spec/suspend" {
				t.Fatalf("the exact original HelmRelease shape could not be restored: %v", err)
			}
			if _, err := fleetDMRestoreReleaseChanges(release, original, "7100002", source, false); err == nil {
				t.Fatal("a foreign workflow was permitted to restore the hold")
			}
		})
	}
}
