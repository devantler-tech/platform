package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestStreamingRecoveryObservationRemainsOnTheProtectedReadPath(t *testing.T) {
	tests := []struct{ field, value string }{
		{},
		{field: "LONGHORN_V2_DATABASE", value: "portal-preview-db"},
		{field: "LONGHORN_V2_NODE", value: "prod-worker-1"},
		{field: "LONGHORN_V2_OPERATION", value: observeCNPGStreamOperation},
		{field: "LONGHORN_V2_CONFIRM", value: observeCNPGStreamingRecoveryOperation + ":kagent-db"},
		{field: "GITHUB_RUN_ATTEMPT", value: "2"},
		{field: "GITHUB_REF", value: "refs/heads/codex/unreviewed"},
	}
	for _, tt := range tests {
		env := dispatchFixture()
		env["LONGHORN_V2_NODE"] = ""
		env["LONGHORN_V2_DATABASE"] = "substrate-db"
		env["LONGHORN_V2_OPERATION"] = observeCNPGStreamingRecoveryOperation
		env["LONGHORN_V2_CONFIRM"] = observeCNPGStreamingRecoveryOperation + ":substrate-db"
		if tt.field != "" {
			env[tt.field] = tt.value
		}
		err := authorizeCNPGStreamingRecoveryObservation(func(key string) string { return env[key] })
		if (err == nil) != (tt.field == "") {
			t.Errorf("protected observation authorization for changed %q: %v", tt.field, err)
		}
	}
}

func TestStreamingRecoverySourceBindsOnlyACaughtUpServingStandby(t *testing.T) {
	tests := []struct {
		name   string
		member string
		change func(cnpgObservation)
		want   bool
	}{
		{name: "serving standby", member: "substrate-db-3", want: true},
		{name: "primary", member: "substrate-db-1"},
		{name: "foreign member", member: "kagent-db-3"},
		{name: "changed port", member: "substrate-db-3", change: func(o cnpgObservation) {
			valueObject(o.Cluster, "spec")["postgresql"] = object{"parameters": object{"port": "6432"}}
		}},
		{name: "archive enabled", member: "substrate-db-3", change: func(o cnpgObservation) {
			valueObject(o.Cluster, "spec")["plugins"] = []any{object{"isWALArchiver": true}}
		}},
		{name: "older replay position", member: "substrate-db-3", change: func(o cnpgObservation) {
			state := o.States["substrate-db-3"]
			state.ReplayLSN = "2/FF"
			o.States["substrate-db-3"] = state
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := cnpgStreamObservationFixture(t, 3)
			o.readOnlyStreamStage = true
			storage := valueObject(o.Cluster, "spec", "storage")
			storage["storageClass"], storage["resizeInUseVolumes"] = "longhorn-v2", false
			if tt.change != nil {
				tt.change(o)
			}
			bound, err := bindCNPGStreamingRecoverySource(o, tt.member)
			if tt.want {
				if err != nil || bound.Member.Name != tt.member || bound.Capacity != "5Gi" ||
					bound.CertificateHost != "substrate-db-ro.ate-system.svc" || !bound.State.InRecovery {
					t.Fatalf("the selected standby was not bound: %v", err)
				}
			} else if err == nil {
				t.Fatal("an unqualified standby was bound")
			}
		})
	}
}

func TestStreamingRecoveryChoosesTheOnlyV2ClaimAmongThreeServingMembers(t *testing.T) {
	for _, tt := range []struct {
		name, primaryClass, peerClass, spareClass string
		want                                      bool
	}{
		{name: "one V2 standby", primaryClass: "longhorn-wffc", peerClass: "longhorn-wffc", spareClass: "longhorn-v2", want: true},
		{name: "no V2 standby", primaryClass: "longhorn-wffc", peerClass: "longhorn-wffc", spareClass: "longhorn-wffc"},
		{name: "more than one V2 standby", primaryClass: "longhorn-wffc", peerClass: "longhorn-v2", spareClass: "longhorn-v2"},
		{name: "primary on V2", primaryClass: "longhorn-v2", peerClass: "longhorn-wffc", spareClass: "longhorn-wffc"},
		{name: "foreign peer provider", primaryClass: "longhorn-wffc", peerClass: "hcloud", spareClass: "longhorn-v2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := cnpgStreamObservationFixture(t, 3)
			o.readOnlyStreamStage = true
			storage := valueObject(o.Cluster, "spec", "storage")
			storage["storageClass"], storage["resizeInUseVolumes"] = "longhorn-v2", false
			claims := make(map[string]object)
			classes := []string{tt.primaryClass, tt.peerClass, tt.spareClass}
			for i, pod := range o.Pods {
				member := text(pod, "metadata", "name")
				valueObject(pod, "spec")["volumes"] = []any{
					object{"name": "pgdata", "persistentVolumeClaim": object{"claimName": member}},
				}
				for _, raw := range value(pod, "spec", "containers").([]any) {
					container := raw.(object)
					if text(container, "name") == "postgres" {
						container["volumeMounts"] = []any{object{"name": "pgdata", "mountPath": "/var/lib/postgresql/data"}}
					}
				}
				claims[member] = object{"apiVersion": "v1", "kind": "PersistentVolumeClaim",
					"metadata": object{"name": member, "namespace": "ate-system", "resourceVersion": "17", "uid": text(pod, "metadata", "uid")},
					"spec":     object{"storageClassName": classes[i]}, "status": object{"phase": "Bound"}}
			}
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if len(data) != 0 || program != "kubectl" || len(args) < 5 || args[2] != "get" || args[3] != "persistentvolumeclaim" {
					t.Fatal("source selection issued a command other than a claim read")
				}
				return json.Marshal(claims[args[4]])
			}}
			member, err := c.currentCNPGStreamingRecoveryMember(t.Context(), o)
			if (err == nil) != tt.want || (tt.want && member != "substrate-db-3") {
				t.Fatalf("got member %q with error %v", member, err)
			}
		})
	}
}

func TestStreamingRecoverySourceRefusesUnknownContextOrOwner(t *testing.T) {
	for _, tt := range []struct{ context, name string }{
		{context: "oidc@prod", name: "substrate-db"},
		{context: "admin@prod", name: "portal-db"},
	} {
		c := client{context: tt.context, run: func(context.Context, []byte, string, ...string) ([]byte, error) {
			t.Fatal("an out-of-scope request reached the command runner")
			return nil, nil
		}}
		if _, err := readCNPGStreamingRecoverySource(t.Context(), c, tt.name, ""); !errors.Is(err, errCNPGStreamingRecoverySource) {
			t.Fatalf("got %v, want the scope error", err)
		}
	}
}

func TestStreamingRecoveryScopeIgnoresReplayProgressButBindsTheProcessAndHistory(t *testing.T) {
	binding := cnpgStreamSource{
		Member: benchmarkResource{Name: "substrate-db-3", UID: "original"},
		State:  postgresState{SystemID: "1234", Timeline: "7", ReplayLSN: "2/100", InRecovery: true},
	}
	old, err := cnpgStreamingRecoveryScope(binding)
	if err != nil || len(old) != 64 {
		t.Fatal("the initial source confirmation did not encode")
	}
	binding.State.ReplayLSN = "2/200"
	progressed, err := cnpgStreamingRecoveryScope(binding)
	if err != nil || progressed != old {
		t.Fatal("normal WAL replay changed the source confirmation")
	}
	binding.State.Timeline = "8"
	newHistory, err := cnpgStreamingRecoveryScope(binding)
	if err != nil || newHistory == old {
		t.Fatal("a different PostgreSQL history reused the source confirmation")
	}
	binding.State.Timeline = "7"
	binding.Member.UID = "replacement"
	newPod, err := cnpgStreamingRecoveryScope(binding)
	if err != nil || newPod == old {
		t.Fatal("a replacement Pod reused the source confirmation")
	}
}
