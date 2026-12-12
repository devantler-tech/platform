package main

import (
	"strings"
	"testing"
)

func TestFleetDMTemplateHandbackRefusesStorageDriftAndForeignCustody(t *testing.T) {
	run, source := "7100001", strings.Repeat("a", 40)
	id := benchmarkResource{Namespace: fleetDMNamespace, Name: fleetDMNamespace, UID: "94ebec25-77de-4a46-8b10-a06a258ff6af"}
	record := fleetDMTemplateAdoptionRecord{Run: run, Source: source, Release: id, ExplicitHelmSuspend: true}
	for _, trial := range []struct {
		name   string
		change func(object)
		want   int
	}{
		{name: "owned hold", want: 5},
		{name: "released", change: func(release object) { delete(valueObject(release, "metadata"), "annotations") }, want: 0},
		{name: "foreign hold", change: func(release object) {
			valueObject(release, "metadata", "annotations")[fleetDMPauseOwner] = "foreign"
		}, want: -1},
		{name: "label hold", change: func(release object) {
			valueObject(release, "metadata")["labels"] = object{fleetDMFluxReconcile: "disabled"}
		}, want: -1},
		{name: "V1 revert", change: func(release object) {
			valueObject(release, "spec", "values", "mysql", "primary", "persistence")["storageClass"] = "hcloud"
		}, want: -1},
		{name: "stale Ready", change: func(release object) {
			valueObject(release, "status")["observedGeneration"] = float64(8)
		}, want: -1},
	} {
		t.Run(trial.name, func(t *testing.T) {
			release := object{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
				"metadata": object{"name": id.Name, "namespace": id.Namespace, "uid": id.UID, "resourceVersion": "12", "generation": float64(9),
					"annotations": object{fleetDMPauseOwner: run + ":" + source, fleetDMFluxReconcile: "disabled"}},
				"spec": object{"suspend": false, "chart": object{"spec": object{"version": fleetDMMySQLChartVersion}},
					"values": object{"mysql": object{"primary": object{"persistence": object{"storageClass": "longhorn-v2"}}}}},
				"status": object{"lastAttemptedRevision": fleetDMMySQLChartVersion, "observedGeneration": float64(9),
					"conditions": []any{object{"type": "Ready", "status": "True"}}},
			}
			if trial.change != nil {
				trial.change(release)
			}
			changes, err := fleetDMTemplateHandbackChanges(release, record)
			if (err != nil) != (trial.want < 0) || err == nil && len(changes) != trial.want {
				t.Fatalf("unexpected handback decision: %v, %v", changes, err)
			}
			for _, change := range changes {
				if op, path := text(change, "op"), text(change, "path"); op != "test" && !strings.HasPrefix(path, "/metadata/annotations/") {
					t.Fatal("handback attempted to change the serving release spec")
				}
			}
		})
	}
}

func TestFleetDMTemplateHandbackRequiresUnheldDeclarativeV2(t *testing.T) {
	const ready = `apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: fleetdm
  namespace: fleetdm
spec:
  values:
    mysql:
      primary:
        persistence:
          storageClass: longhorn-v2
`
	for _, trial := range []struct {
		name   string
		render string
		allow  bool
	}{
		{name: "V2", render: ready, allow: true},
		{name: "original class", render: strings.Replace(ready, "longhorn-v2", "hcloud", 1)},
		{name: "suspended", render: strings.Replace(ready, "spec:\n", "spec:\n  suspend: true\n", 1)},
		{name: "held", render: strings.Replace(ready, "spec:\n", "  annotations:\n    "+fleetDMFluxReconcile+": disabled\nspec:\n", 1)},
		{name: "held by label", render: strings.Replace(ready, "spec:\n", "  labels:\n    "+fleetDMFluxReconcile+": disabled\nspec:\n", 1)},
		{name: "wrong namespace", render: strings.Replace(ready, "namespace: fleetdm", "namespace: other", 1)},
		{name: "duplicate target", render: ready + "---\n" + ready},
	} {
		t.Run(trial.name, func(t *testing.T) {
			if got := fleetDMTemplateGitOpsV2([]byte(trial.render)); got != trial.allow {
				t.Fatalf("V2 handback eligibility = %t, want %t", got, trial.allow)
			}
		})
	}
}
