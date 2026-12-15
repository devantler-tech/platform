package main

import (
	"strings"
	"testing"
)

func TestRetainedOpenBaoSnapshotRequiresASettledUnownedFluxBinding(t *testing.T) {
	const flux = "flux-system"
	revision := "latest@sha256:" + strings.Repeat("a", 64)
	for _, trial := range []struct {
		name   string
		change func(source, layer, claim, pv object)
		want   bool
	}{
		{name: "settled source and orphaned claim", want: true},
		{name: "alternate verification", change: func(source, _, _, _ object) {
			valueObject(source, "spec", "verify")["provider"] = "notation"
		}},
		{name: "current artifact not verified", change: func(source, _, _, _ object) {
			valueObject(source, "status")["conditions"] = []any{snapshotFluxTestCondition("Ready")}
		}},
		{name: "obsolete inventory revision", change: func(_, layer, _, _ object) {
			valueObject(layer, "status")["lastAppliedRevision"] = "latest@sha256:" + strings.Repeat("b", 64)
		}},
		{name: "owner is reconciling", change: func(_, layer, _, _ object) {
			valueObject(layer, "status")["conditions"] = []any{snapshotFluxTestCondition("Ready"), snapshotFluxTestCondition("Reconciling")}
		}},
		{name: "duplicate readiness verdict", change: func(_, layer, _, _ object) {
			valueObject(layer, "status")["conditions"] = []any{
				object{"type": "Ready", "status": "False", "observedGeneration": float64(3)},
				snapshotFluxTestCondition("Ready"),
			}
		}},
		{name: "claim remains declared", change: func(_, layer, _, _ object) {
			valueObject(layer, "status", "inventory")["entries"] = []any{object{"id": "openbao_vault-snapshots-recovery__PersistentVolumeClaim"}}
		}},
		{name: "PV remains declared", change: func(_, layer, _, _ object) {
			valueObject(layer, "status", "inventory")["entries"] = []any{object{"id": "_pvc-original__PersistentVolume"}}
		}},
		{name: "missing inventory", change: func(_, layer, _, _ object) {
			delete(valueObject(layer, "status"), "inventory")
		}},
		{name: "owner reference", change: func(_, _, claim, _ object) {
			valueObject(claim, "metadata")["ownerReferences"] = []any{object{"kind": "StatefulSet"}}
		}},
		{name: "Helm claim", change: func(_, _, claim, _ object) {
			valueObject(claim, "metadata")["annotations"] = object{"meta.helm.sh/release-name": "openbao"}
		}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			source := object{
				"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "OCIRepository",
				"metadata": snapshotFluxTestMetadata(flux, flux),
				"spec":     object{"verify": object{"provider": "cosign"}},
				"status": object{"observedGeneration": float64(3), "artifact": object{"revision": revision},
					"conditions": []any{snapshotFluxTestCondition("Ready"), snapshotFluxTestCondition("SourceVerified")}},
			}
			layer := object{
				"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
				"metadata": snapshotFluxTestMetadata(flux, "infrastructure"),
				"spec":     object{"sourceRef": object{"kind": "OCIRepository", "name": flux}},
				"status": object{"observedGeneration": float64(3), "lastAppliedRevision": revision, "lastAttemptedRevision": revision,
					"inventory":  object{"entries": []any{object{"id": "openbao_vault-snapshots-recovery-v2__PersistentVolumeClaim"}}},
					"conditions": []any{snapshotFluxTestCondition("Ready")}},
			}
			claim := object{"metadata": snapshotFluxTestMetadata("openbao", "vault-snapshots-recovery")}
			valueObject(claim, "metadata")["labels"] = object{
				"kustomize.toolkit.fluxcd.io/name": "infrastructure", "kustomize.toolkit.fluxcd.io/namespace": flux,
			}
			pv := object{"metadata": snapshotFluxTestMetadata("", "pvc-original")}
			if trial.change != nil {
				trial.change(source, layer, claim, pv)
			}
			got, err := verifyRetainedSnapshotFlux(source, []object{layer}, claim, pv)
			if (err == nil) != trial.want || trial.want && got != revision {
				t.Fatalf("Flux disposition = %q, %v, want verified=%t", got, err, trial.want)
			}
		})
	}
}

func snapshotFluxTestMetadata(namespace, name string) object {
	return object{"namespace": namespace, "name": name, "generation": float64(3), "resourceVersion": "22",
		"uid": "fa46b42f-0d5a-45e1-bdbc-fb17651930a8"}
}

func snapshotFluxTestCondition(name string) object {
	return object{"type": name, "status": "True", "observedGeneration": float64(3)}
}
