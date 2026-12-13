package main

import (
	"context"
	"encoding/json"
	"errors"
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

func TestFleetDMRetriesPauseOnlyAfterAStatusOnlyReleaseUpdate(t *testing.T) {
	run, source := "7100001", strings.Repeat("a", 40)
	identity := benchmarkResource{Name: fleetDMNamespace, Namespace: fleetDMNamespace, UID: "10000000-0000-0000-0000-000000000001"}
	record := fleetDMCutoverRecord{Run: run, Source: source, AttemptSource: source,
		Witness: fleetDMMySQLCutoverSource{Original: fleetDMMySQLSource{HelmRelease: identity}}}
	for _, trial := range []struct {
		name        string
		drift       func(object)
		wantPatches int
		wantPaused  bool
	}{
		{"status-only update", nil, 2, true},
		{"changed spec", nil, 1, false},
		{"added annotation", nil, 1, false},
		{"foreign pause", nil, 1, false},
		{"restarted reconciliation", nil, 1, false},
		{"stable refusal", nil, 1, false},
		{"lost success response", nil, 1, true},
		{"initial status-only update", func(release object) {
			valueObject(release, "status")["lastHandledReconcileAt"] = "new-observation"
		}, 1, true},
		{"initial annotation drift", func(release object) {
			valueObject(release, "metadata", "annotations")["example.test/new"] = "new-owner-trail"
		}, 0, false},
		{"initial label drift", func(release object) {
			valueObject(release, "metadata")["labels"] = object{"example.test/writer": "changed"}
		}, 0, false},
		{"initial owner drift", func(release object) {
			valueObject(release, "metadata")["ownerReferences"] = []any{object{"name": "another-owner"}}
		}, 0, false},
		{"initial spec drift", func(release object) {
			valueObject(release, "spec")["interval"] = "2m"
		}, 0, false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			release := object{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease", "metadata": object{
				"name": identity.Name, "namespace": identity.Namespace, "uid": identity.UID, "generation": float64(8),
				"resourceVersion": "93", "annotations": object{"example.test/app": "keep"},
			}, "spec": object{"chart": object{"spec": object{"version": fleetDMMySQLChartVersion}}},
				"status": object{"observedGeneration": float64(8), "lastAttemptedRevision": fleetDMMySQLChartVersion,
					"conditions": readyConditions()},
			}
			preflightBytes, err := json.Marshal(release)
			var preflight object
			if err != nil || json.Unmarshal(preflightBytes, &preflight) != nil {
				t.Fatal("could not capture the preflight release")
			}
			if trial.drift != nil {
				trial.drift(release)
				valueObject(release, "metadata")["resourceVersion"] = "94"
			}
			patches := 0
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if program == "git" {
					return []byte(source + "\trefs/heads/main\n"), nil
				}
				if program != "kubectl" || len(args) < 3 {
					t.Fatal("unexpected operation")
				}
				switch args[2] {
				case "get":
					return json.Marshal(release)
				case "patch":
					patches++
					var changes []object
					if json.Unmarshal(data, &changes) != nil || len(changes) != 4 ||
						text(changes[0], "value") != identity.UID ||
						text(changes[1], "value") != text(release, "metadata", "resourceVersion") {
						t.Fatal("the patch used a stale release or omitted its atomic identity checks")
					}
					if patches == 2 || trial.name == "lost success response" || trial.name == "initial status-only update" {
						valueObject(release, "metadata")["annotations"] = value(changes[2], "value")
						valueObject(release, "spec")["suspend"] = true
						if trial.name != "lost success response" {
							return nil, nil
						}
					}
					if trial.name != "stable refusal" {
						valueObject(release, "metadata")["resourceVersion"] = "94"
					}
					switch trial.name {
					case "status-only update":
						valueObject(release, "status")["lastHandledReconcileAt"] = "new-observation"
					case "changed spec":
						valueObject(release, "spec")["interval"] = "2m"
					case "added annotation":
						valueObject(release, "metadata", "annotations")["example.test/new"] = "new-owner-trail"
					case "foreign pause":
						valueObject(release, "metadata", "annotations")[fleetDMPauseOwner] = "foreign"
					case "restarted reconciliation":
						valueObject(release, "status")["conditions"] =
							append(readyConditions(), object{"type": "Reconciling", "status": "True"})
					}
					return nil, errors.New("external command failed")
				default:
					t.Fatal("unexpected Kubernetes operation")
					return nil, nil
				}
			}}
			err = c.pauseCurrentFleetDMRelease(t.Context(), record, preflight)
			if (err == nil) != trial.wantPaused || patches != trial.wantPatches ||
				fleetDMOwnedPause(release, identity, run, source) != trial.wantPaused {
				t.Fatalf("unexpected pause result %v and %d patches", err, patches)
			}
		})
	}
}
