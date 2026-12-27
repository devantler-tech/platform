package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
)

func TestClickHouseV2PeerRequiresCompletedCutoverAndLiveReplicas(t *testing.T) {
	trials := []string{"qualified", "resumed cutover", "wrong workflow source", "nonterminal journal", "failed workflow", "foreign claim", "missing replica", "other controller", "other persistent volume", "other volume"}
	for _, trial := range trials {
		t.Run(trial, func(t *testing.T) {
			r := completedClickHouseCutoverFixture(t)
			f := newRecoveredStorageFixture(t)
			node := text(f.volume, "status", "currentNodeID")
			const size = "35Gi"
			const extent = "37580963840"
			applyIdentity := func(obj object, id benchmarkResource) {
				m := valueObject(obj, "metadata")
				m["name"], m["uid"] = id.Name, id.UID
				if id.Namespace != "" {
					m["namespace"] = id.Namespace
				}
			}
			applyIdentity(f.claim, r.Replacement)
			applyIdentity(f.pv, r.Rebind.DestinationPV)
			applyIdentity(f.volume, r.Rebind.Destination)
			name := r.Rebind.Destination.Name
			valueObject(f.claim, "spec")["volumeName"] = name
			valueObject(f.claim, "status", "capacity")["storage"] = size
			valueObject(f.pv, "spec")["claimRef"] = object{"name": r.Replacement.Name, "namespace": r.Replacement.Namespace, "uid": r.Replacement.UID}
			valueObject(f.pv, "spec", "capacity")["storage"] = size
			valueObject(f.pv, "spec", "csi")["volumeHandle"] = name
			valueObject(f.volume, "spec")["size"] = extent
			valueObject(f.volume, "status")["kubernetesStatus"] = object{"pvName": name, "pvcName": r.Replacement.Name, "namespace": r.Replacement.Namespace}
			for _, child := range append([]object{f.engine}, f.replicas...) {
				valueObject(child, "spec")["volumeName"] = name
				valueObject(child, "metadata")["ownerReferences"] = []any{object{
					"apiVersion": "longhorn.io/v1beta2", "kind": "Volume", "name": name, "uid": r.Rebind.Destination.UID,
				}}
			}
			for _, replica := range f.replicas {
				valueObject(replica, "spec")["volumeSize"] = extent
			}
			controller := r.Stage.Before.Controller
			conclusion := "success"
			workflowSource := r.AttemptSource
			workflowPath := ".github/workflows/prepare-longhorn-v2-node.yaml"
			switch trial {
			case "resumed cutover", "wrong workflow source":
				r.AttemptRun = "12345678903"
				r.AttemptDispatchSource = strings.Repeat("c", 40)
				workflowPath += "@refs/heads/main"
				if trial == "resumed cutover" {
					workflowSource = r.AttemptDispatchSource
				}
			case "nonterminal journal":
				r.Phase = "replacement-verified"
			case "failed workflow":
				conclusion = "failure"
			case "foreign claim":
				const foreign = "33dddd22-b735-4006-9e03-b4d1775b0d79"
				valueObject(f.claim, "metadata")["uid"] = foreign
				valueObject(f.pv, "spec", "claimRef")["uid"] = foreign
			case "other controller":
				controller.UID = "33dddd22-b735-4006-9e03-b4d1775b0d79"
			case "other persistent volume":
				valueObject(f.pv, "metadata")["uid"] = "33dddd22-b735-4006-9e03-b4d1775b0d79"
			case "other volume":
				const foreign = "33dddd22-b735-4006-9e03-b4d1775b0d79"
				valueObject(f.volume, "metadata")["uid"] = foreign
				for _, child := range append([]object{f.engine}, f.replicas...) {
					valueObject(child, "metadata")["ownerReferences"].([]any)[0].(object)["uid"] = foreign
				}
			case "missing replica":
				f.replicas = f.replicas[:2]
			}
			record, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			cutover := object{
				"apiVersion": "v1", "kind": "ConfigMap",
				"metadata": object{"name": r.journalName(), "namespace": "longhorn-system", "resourceVersion": "10",
					"uid": "cc22ec52-03d2-48a4-a9b2-7f6d52f6cc0b", "annotations": object{corootClickHouseCopyOwner: r.Run + ":" + r.Source}},
				"data": object{"record": string(record)},
			}
			runID, _ := strconv.ParseInt(r.AttemptRun, 10, 64)
			githubReads := 0
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if data != nil {
					t.Fatal("reading a serving peer must never write")
				}
				if program == "gh" && strings.Join(args, " ") == "api repos/devantler-tech/platform/actions/runs/"+r.AttemptRun+"/attempts/1" {
					githubReads++
					return json.Marshal(object{"id": runID, "status": "completed", "conclusion": conclusion, "head_sha": workflowSource,
						"head_branch": "main", "event": "workflow_dispatch", "run_attempt": 1, "path": workflowPath})
				}
				if program == "kubectl" && len(args) >= 5 && args[2] == "get" {
					switch args[3] {
					case "configmap":
						return json.Marshal(cutover)
					case "persistentvolume":
						return json.Marshal(f.pv)
					case "volumes.longhorn.io":
						return json.Marshal(f.volume)
					case "engines.longhorn.io":
						return json.Marshal(object{"items": []object{f.engine}})
					case "replicas.longhorn.io":
						return json.Marshal(object{"items": f.replicas})
					}
				}
				return nil, fmt.Errorf("unexpected peer read %q %q", program, args)
			}}
			got, err := readExistingClickHouseV2Member(t.Context(), c, controller, f.claim, node, 0, f.p.record.Storage.Disks)
			if githubReads != 0 {
				t.Fatal("the read repeated while the other member is stopped must not depend on GitHub")
			}
			sources := r.Stage.Before
			sources.Members[0].V2 = got
			if trial == "failed workflow" || trial == "wrong workflow source" {
				proven, proofErr := provenCorootClickHouseSources(t.Context(), c, sources)
				if err != nil || proofErr == nil || proven != (corootClickHouseSourceSet{}) {
					t.Fatalf("a receipt without a successful reviewed run was relied on: %v", err)
				}
				return
			}
			if trial == "qualified" || trial == "resumed cutover" {
				if proven, err := provenCorootClickHouseSources(t.Context(), c, sources); err != nil || proven != sources {
					t.Fatalf("the completed cutover was not proven: %v", err)
				}
				swapped := r.Stage.Before
				swapped.Members[1].V2 = got
				if _, err := provenCorootClickHouseSources(t.Context(), c, swapped); err == nil {
					t.Fatal("one member's receipt must not prove the other member")
				}
				other := got
				other.Cutover.UID = "33dddd22-b735-4006-9e03-b4d1775b0d79"
				if proveClickHouseV2Cutover(t.Context(), c, other, 0) == nil {
					t.Fatal("another receipt must not prove this member")
				}
				want := corootClickHouseV2Binding{Claim: r.Replacement, PV: r.Rebind.DestinationPV, Volume: r.Rebind.Destination, Cutover: benchmarkIdentity(cutover)}
				if err != nil || got != want {
					t.Fatalf("the exact serving V2 member was not qualified: %v", err)
				}
			} else if err == nil || got != (corootClickHouseV2Binding{}) {
				t.Fatal("the unverified V2 member was admitted")
			}
		})
	}
}

func completedClickHouseCutoverFixture(t *testing.T) corootClickHouseCutoverRecord {
	t.Helper()
	r := clickHouseCutoverFixture(t)
	r.Phase = "complete"
	r.StopRequestedAt = "2026-12-03T11:00:00Z"
	uid := func(n int) string { return fmt.Sprintf("%08d-2222-4222-8222-222222222222", n) }
	r.PodFence = benchmarkFenceReceipt{PolicyUID: uid(1), BindingUID: uid(2)}
	r.ClaimFence = benchmarkFenceReceipt{PolicyUID: uid(3), BindingUID: uid(4)}
	r.CopyIsolation = benchmarkResource{Name: corootClickHouseCopyIsolation.Prefix + r.Run, Namespace: corootClickHouseNamespace, UID: uid(5)}
	r.CopyGate = benchmarkResource{Name: corootClickHouseCopyPrefix + "gate-" + r.Run, Namespace: corootClickHouseNamespace, UID: uid(6)}
	r.CopyPod = benchmarkResource{Name: corootClickHouseCopyPrefix + r.Run, Namespace: corootClickHouseNamespace, UID: uid(7)}
	r.Isolation = corootClickHouseIsolationReceipt{Datapath: strings.Repeat("a", 64), PolicyRevision: 1, EndpointRevision: 1}
	r.Replacement = r.Rebind.OriginalClaim
	r.Replacement.UID = uid(8)
	r.Serving = r.Stage.Before.Members[r.Stage.Ordinal].Pod
	r.Serving.UID = uid(9)
	if !r.validate() {
		t.Fatal("the completed cutover fixture is invalid")
	}
	return r
}
