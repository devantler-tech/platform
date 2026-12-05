package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestSPIREOrphanScopeOnlyAcceptsUnconsumedRetainedRecords(t *testing.T) {
	const oldUID = "4ee1fb7e-9981-44b7-8e11-8cb77f2ae852"
	for _, trial := range []struct {
		name   string
		change func(*spireOrphanGraph)
		valid  bool
	}{
		{name: "bound and unused", valid: true},
		{name: "retained PV after the one permitted deletion", valid: true, change: func(g *spireOrphanGraph) {
			g.claim = nil
			g.pv["status"] = object{"phase": "Released"}
		}},
		{name: "authentication is active", change: func(g *spireOrphanGraph) {
			valueObject(g.cilium, "spec", "values", "authentication")["enabled"] = true
		}},
		{name: "server present", change: func(g *spireOrphanGraph) { g.server = object{"kind": "StatefulSet"} }},
		{name: "claim referenced by a pod", change: func(g *spireOrphanGraph) {
			g.pods = []object{{"spec": object{"volumes": []any{
				object{"persistentVolumeClaim": object{"claimName": spireOrphanClaim}},
			}}}}
		}},
		{name: "provider attachment object exists", change: func(g *spireOrphanGraph) {
			g.attachments = []object{{"spec": object{"source": object{"persistentVolumeName": "pvc-spire"}}}}
		}},
		{name: "provider volume can be deleted by the CSI controller", change: func(g *spireOrphanGraph) {
			valueObject(g.pv, "spec")["persistentVolumeReclaimPolicy"] = "Delete"
		}},
		{name: "different claim UID", change: func(g *spireOrphanGraph) {
			valueObject(g.pv, "spec", "claimRef")["uid"] = "4ee1fb7e-9981-44b7-8e11-8cb77f2ae853"
		}},
		{name: "unsettled previous deletion", change: func(g *spireOrphanGraph) { g.claim = nil }},
		{name: "stale Helm reconciliation", change: func(g *spireOrphanGraph) {
			valueObject(g.cilium, "status")["observedGeneration"] = float64(1)
		}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			g := spireOrphanTestGraph(oldUID)
			if trial.change != nil {
				trial.change(&g)
			}
			binding, err := bindSPIREOrphan(g)
			if (err == nil) != trial.valid {
				t.Fatalf("unexpected orphan scope: %v", err)
			}
			if trial.valid && (binding.Claim.UID != oldUID || binding.PV.Name != "pvc-spire") {
				t.Fatal("the old claim and retained PV must keep the same identity")
			}
		})
	}
}

func spireOrphanTestGraph(uid string) spireOrphanGraph {
	meta := func(name, namespace, id string) object {
		o := object{"name": name, "uid": id, "resourceVersion": "23"}
		if namespace != "" {
			o["namespace"] = namespace
		}
		return o
	}
	claim := object{"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": meta(spireOrphanClaim, "kube-system", uid),
		"spec":     object{"storageClassName": "hcloud", "volumeName": "pvc-spire"},
		"status":   object{"phase": "Bound"}}
	pv := object{"apiVersion": "v1", "kind": "PersistentVolume", "metadata": meta("pvc-spire", "", "7ee1fb7e-9981-44b7-8e11-8cb77f2ae852"),
		"spec": object{"storageClassName": "hcloud", "persistentVolumeReclaimPolicy": "Retain",
			"claimRef": object{"namespace": "kube-system", "name": spireOrphanClaim, "uid": uid},
			"csi":      object{"driver": "csi.hetzner.cloud", "volumeHandle": "12345"}},
		"status": object{"phase": "Bound"}}
	helmMeta := meta("cilium", "kube-system", "8ee1fb7e-9981-44b7-8e11-8cb77f2ae852")
	helmMeta["generation"] = float64(2)
	cilium := object{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease", "metadata": helmMeta,
		"spec": object{"values": object{"authentication": object{"enabled": false,
			"mutual": object{"spire": object{"enabled": false}}}}},
		"status": object{"observedGeneration": float64(2), "conditions": []any{
			object{"type": "Ready", "status": "True", "observedGeneration": float64(2)},
		}}}
	return spireOrphanGraph{claim: claim, pv: pv, cilium: cilium}
}

func TestSPIREOrphanUsesOnlyOneCASDeletionAfterVerifiedProviderAbsence(t *testing.T) {
	const uid = "4ee1fb7e-9981-44b7-8e11-8cb77f2ae852"
	const source = "0123456789abcdef0123456789abcdef01234567"
	const base = "--raw=/api/v1/namespaces/kube-system/persistentvolumeclaims/" + spireOrphanClaim
	for _, trial := range []struct {
		name        string
		status      int
		body        string
		wrongDigest bool
		wantDelete  []string
	}{
		{"native absence", http.StatusNotFound, `{"error":{"code":"not_found"}}`, false, []string{"dry-run", "delete"}},
		{"provider volume exists", http.StatusOK, `{"volume":{"id":12345,"assignee":null}}`, false, nil},
		{"provider denied", http.StatusForbidden, `{"error":{"code":"not_found"}}`, false, nil},
		{"unknown not found body", http.StatusNotFound, `{"error":{"code":"forbidden"}}`, false, nil},
		{"ambiguous not found body", http.StatusNotFound, `{"error":{"code":"forbidden","code":"not_found"}}`, false, nil},
		{"different confirmed scope", http.StatusNotFound, `{"error":{"code":"not_found"}}`, true, nil},
	} {
		t.Run(trial.name, func(t *testing.T) {
			graph := spireOrphanTestGraph(uid)
			var deletes []string
			execute := func(_ context.Context, payload []byte, program string, args ...string) ([]byte, error) {
				if program == "git" {
					return []byte(source + "\trefs/heads/main\n"), nil
				}
				if program != "kubectl" || len(args) < 4 || args[0] != "--context=admin@prod" {
					t.Fatal("unexpected command or Kubernetes context")
				}
				if args[2] == "delete" {
					var options object
					if len(args) != 5 || args[3] != base || args[4] != "--filename=/dev/stdin" || json.Unmarshal(payload, &options) != nil ||
						text(options, "preconditions", "uid") != uid || text(options, "preconditions", "resourceVersion") != "23" {
						t.Fatal("claim deletion did not use the fixed endpoint and exact UID and resourceVersion preconditions")
					}
					// The API decodes DeleteOptions from the body when present.
					if dryRun, ok := options["dryRun"].([]any); ok && len(dryRun) == 1 && dryRun[0] == "All" {
						deletes = append(deletes, "dry-run")
						return []byte("{}"), nil
					}
					deletes = append(deletes, "delete")
					graph.claim = nil
					graph.pv["status"] = object{"phase": "Released"}
					return []byte("{}"), nil
				}
				if args[2] != "get" {
					t.Fatal("unexpected Kubernetes mutation")
				}
				switch args[3] {
				case "helmreleases.helm.toolkit.fluxcd.io":
					return json.Marshal(graph.cilium)
				case "persistentvolumeclaim":
					if graph.claim != nil {
						return json.Marshal(graph.claim)
					}
					return nil, nil
				case "statefulset":
					return nil, nil
				case "persistentvolumes":
					return json.Marshal(object{"items": []object{graph.pv}})
				case "pods", "volumeattachments.storage.k8s.io":
					return []byte(`{"items":[]}`), nil
				}
				return nil, errors.New("unexpected read")
			}
			transport := openBaoProviderTransport(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.String() != "https://api.hetzner.cloud/v1/volumes/12345" || req.Body != nil {
					t.Fatal("unexpected provider operation")
				}
				return &http.Response{StatusCode: trial.status, Body: io.NopCloser(strings.NewReader(trial.body))}, nil
			})
			client := client{run: execute, context: "admin@prod"}
			confirmation, retired, observeErr := runSPIREOrphan(t.Context(), client, transport, "fixture", source, observeSPIREOrphan, "")
			if retired || len(deletes) != 0 {
				t.Fatal("the read-only observation altered the old metadata")
			}
			if trial.wrongDigest {
				confirmation = strings.Repeat("a", 64)
			}
			_, retired, retireErr := runSPIREOrphan(t.Context(), client, transport, "fixture", source, retireSPIREOrphan, confirmation)
			if trial.status != http.StatusNotFound || trial.body != `{"error":{"code":"not_found"}}` {
				if observeErr == nil {
					t.Fatal("the observer accepted unproven provider absence")
				}
			}
			wantRetired := len(trial.wantDelete) != 0
			if (retireErr == nil) != wantRetired || retired != wantRetired || !slices.Equal(deletes, trial.wantDelete) {
				t.Fatalf("unexpected retirement result: error=%v retired=%t deletion count=%d", retireErr, retired, len(deletes))
			}
			if wantRetired {
				_, retired, err := runSPIREOrphan(t.Context(), client, transport, "fixture", source, retireSPIREOrphan, confirmation)
				if err != nil || !retired || !slices.Equal(deletes, trial.wantDelete) {
					t.Fatal("retry attempted an additional write against the already retired claim")
				}
			}
		})
	}
}
