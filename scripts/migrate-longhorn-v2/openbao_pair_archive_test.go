package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
)

// openBaoRestartFixture is a live OpenBao whose three members were all restarted
// since the recorded attempt: every Pod and attachment is new, and openbao-1 runs
// on another node. Its claims, volumes and provider disks are unchanged.
type openBaoRestartFixture struct {
	previous openBaoPairRecord
	next     openBaoPairPlan
	objects  map[string]object
	archives int
	deletes  int
	assignee float64
	noList   bool
}

const openBaoRestartServer = 4242

func newOpenBaoRestartFixture(t *testing.T) *openBaoRestartFixture {
	t.Helper()
	plan := openBaoPairPlanFixture(t)
	pair := openBaoReboundPairFixture(t)
	f := &openBaoRestartFixture{assignee: openBaoRestartServer, objects: map[string]object{}, previous: openBaoPairRecord{
		Plan: plan, Phase: openBaoPairStaged, RolledBack: true,
		Destinations: [2]openBaoStorageRebind{pair[0].Intent, pair[1].Intent},
		StageAssets: [3]benchmarkResource{pair[0].Intent.StagingClaim, pair[1].Intent.StagingClaim,
			{Name: "lh-openbao-stage-" + plan.Run, Namespace: openBaoNamespace, UID: "fc291be3-5675-44e4-a5bf-45c3a1fa3a50"}},
	}}
	labels := object{"app.kubernetes.io/instance": "openbao", "app.kubernetes.io/name": "openbao", "component": "server"}
	st, pods, claims, pvs, attachments := openBaoProviderStorageFixture()
	valueObject(st, "spec")["selector"] = object{"matchLabels": labels}
	valueObject(st, "spec")["persistentVolumeClaimRetentionPolicy"] = object{"whenDeleted": "Retain", "whenScaled": "Retain"}
	for ordinal := range 3 {
		_, fresh, _, _, _ := openBaoProviderStorageFixture()
		pod := fresh[0]
		if ordinal != 1 {
			valueObject(pod, "metadata")["name"] = fmt.Sprintf("openbao-%d", ordinal)
			spec := valueObject(pod, "spec")
			for _, entry := range spec["volumes"].([]any) {
				claim := valueObject(entry.(object), "persistentVolumeClaim")
				claim["claimName"] = strings.Replace(claim["claimName"].(string), "openbao-1", fmt.Sprintf("openbao-%d", ordinal), 1)
			}
		} else {
			pods[0] = pod
		}
		valueObject(pod, "metadata")["uid"] = fmt.Sprintf("b286e4f7-51db-4bc1-aa4d-%012d", 310+ordinal)
		valueObject(pod, "spec")["nodeName"] = fmt.Sprintf("restarted-%d", ordinal)
		valueObject(pod, "status")["podIP"] = fmt.Sprintf("192.0.2.%d", 10+ordinal)
		for key, label := range labels {
			valueObject(pod, "metadata", "labels")[key] = label
		}
		f.add("pods", pod)
		f.add("nodes", object{"apiVersion": "v1", "kind": "Node", "metadata": object{"name": fmt.Sprintf("restarted-%d", ordinal),
			"uid": fmt.Sprintf("b286e4f7-51db-4bc1-aa4d-%012d", 320+ordinal), "resourceVersion": "9"},
			"spec":   object{"providerID": fmt.Sprintf("hcloud://%d", openBaoRestartServer)},
			"status": object{"conditions": []any{object{"type": "Ready", "status": "True"}}}})
	}
	for i, attachment := range attachments {
		valueObject(attachment, "metadata")["uid"] = fmt.Sprintf("b286e4f7-51db-4bc1-aa4d-%012d", 330+i)
		valueObject(attachment, "spec")["nodeName"] = "restarted-1"
		f.add("volumeattachments.storage.k8s.io", attachment)
	}
	f.add("statefulset", st)
	for i := range claims {
		f.add("persistentvolumeclaims", claims[i])
		f.add("persistentvolumes", pvs[i])
	}
	const serviceUID = "b286e4f7-51db-4bc1-aa4d-000000000400"
	f.add("service", object{"apiVersion": "v1", "kind": "Service",
		"metadata": object{"name": "openbao-active", "namespace": openBaoNamespace, "uid": serviceUID, "resourceVersion": "8"},
		"spec":     object{"selector": object{"openbao-active": "true"}}})
	f.add("endpointslices.discovery.k8s.io", object{"apiVersion": "discovery.k8s.io/v1", "kind": "EndpointSlice",
		"metadata": object{"name": "openbao-active-fixture", "namespace": openBaoNamespace, "uid": "b286e4f7-51db-4bc1-aa4d-000000000401", "resourceVersion": "8",
			"labels":          object{"kubernetes.io/service-name": "openbao-active", "endpointslice.kubernetes.io/managed-by": "endpointslice-controller.k8s.io"},
			"ownerReferences": []any{object{"apiVersion": "v1", "kind": "Service", "name": "openbao-active", "uid": serviceUID, "controller": true}}},
		"addressType": "IPv4", "endpoints": []any{object{"addresses": []any{"192.0.2.10"}, "nodeName": "restarted-0",
			"conditions": object{"ready": true, "serving": true, "terminating": false},
			"targetRef":  object{"kind": "Pod", "namespace": openBaoNamespace, "name": "openbao-0", "uid": "b286e4f7-51db-4bc1-aa4d-000000000310"}}}})
	f.add("poddisruptionbudget", object{"apiVersion": "policy/v1", "kind": "PodDisruptionBudget",
		"metadata": object{"name": "openbao", "namespace": openBaoNamespace, "resourceVersion": "21", "uid": "9ff20f85-0e17-421e-8e89-5be7e84be502", "generation": float64(1)},
		"spec":     object{"selector": object{"matchLabels": labels}, "maxUnavailable": float64(1)},
		"status": object{"observedGeneration": float64(1), "currentHealthy": float64(3), "desiredHealthy": float64(2),
			"expectedPods": float64(3), "disruptionsAllowed": float64(1)}})
	desired := openBaoStagingClaims(plan.Run, plan.Source)
	for i, rebound := range pair {
		intent := rebound.Intent
		claim := desired[i]
		valueObject(claim, "metadata")["uid"], valueObject(claim, "metadata")["resourceVersion"] = intent.StagingClaim.UID, "12"
		valueObject(claim, "spec")["volumeName"] = intent.DestinationPV.Name
		claim["status"] = object{"phase": "Bound", "capacity": object{"storage": text(claim, "spec", "resources", "requests", "storage")}}
		f.add("persistentvolumeclaims", claim)
		pv := rebound.Dest
		valueObject(pv, "spec")["claimRef"] = object{"namespace": openBaoNamespace, "name": intent.StagingClaim.Name, "uid": intent.StagingClaim.UID}
		f.add("persistentvolumes", pv)
		f.add("volumes.longhorn.io", rebound.Backend)
		f.add("volumeattachments.longhorn.io", object{"apiVersion": "longhorn.io/v1beta2", "kind": "VolumeAttachment",
			"metadata": object{"name": intent.DestinationVolume.Name, "namespace": "longhorn-system",
				"uid": fmt.Sprintf("b286e4f7-51db-4bc1-aa4d-%012d", 340+i), "resourceVersion": "7",
				"ownerReferences": []any{object{"apiVersion": "longhorn.io/v1beta2", "kind": "Volume",
					"name": intent.DestinationVolume.Name, "uid": intent.DestinationVolume.UID}}},
			"spec": object{"volume": intent.DestinationVolume.Name}})
	}
	f.next = f.plan(t, "987654321")
	f.journal("", f.previous)
	return f
}

func (f *openBaoRestartFixture) add(kind string, o object) {
	f.objects[kind+"/"+text(o, "metadata", "name")] = o
}

// plan reads the live storage exactly as a new run would.
func (f *openBaoRestartFixture) plan(t *testing.T, run string) openBaoPairPlan {
	t.Helper()
	st, pods := f.objects["statefulset/openbao"], f.list("pods")
	original, err := bindOpenBaoProviderStorage("openbao-1", st, pods, f.list("persistentvolumeclaims"),
		f.list("persistentvolumes"), f.list("volumeattachments.storage.k8s.io"))
	if err != nil {
		t.Fatal(err)
	}
	survivors, err := bindOpenBaoSurvivors(original, st, pods, f.list("nodes"))
	if err != nil {
		t.Fatal(err)
	}
	digest, err := openBaoProviderStorageDigest(original)
	if err != nil {
		t.Fatal(err)
	}
	return openBaoPairPlan{Run: run, Source: f.previous.Plan.Source, Input: openBaoPairInput{Member: "openbao-1", Digest: digest},
		Original: original, Survivors: survivors}
}

func (f *openBaoRestartFixture) journal(suffix string, record openBaoPairRecord) {
	payload, _ := json.Marshal(record)
	name := openBaoPairJournalName("openbao-1") + suffix
	f.add("configmap", object{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{"name": name, "namespace": openBaoPairJournalNamespace, "uid": "b286e4f7-51db-4bc1-aa4d-000000000500", "resourceVersion": "5",
			"annotations": object{openBaoCopyFenceOwner: record.Plan.Run + ":" + record.Plan.Source}},
		"data": object{"record": string(payload)}})
}

func (f *openBaoRestartFixture) list(kind string) []object {
	items := []object{}
	for key, o := range f.objects {
		if strings.HasPrefix(key, kind+"/") {
			items = append(items, o)
		}
	}
	return items
}

func (f *openBaoRestartFixture) client(t *testing.T) client {
	t.Helper()
	disks := map[string]openBaoProviderDisk{}
	for _, disk := range f.next.Original.Disks {
		disks[disk.ProviderHandle] = disk
	}
	return client{context: "admin@prod",
		readProviderVolume: func(_ context.Context, handle string) (object, error) {
			disk := disks[handle]
			id, _ := strconv.ParseInt(handle, 10, 64)
			return object{"id": float64(id), "size": float64(disk.Bytes >> 30), "status": "available",
				"linux_device": "/dev/disk/by-id/scsi-0HC_Volume_" + handle, "server": f.assignee,
				"assignee": object{"type": "server", "id": f.assignee},
				"labels": object{"managed-by": "csi-driver", "pv-name": disk.PV.Name, "pvc-name": disk.PVC.Name,
					"pvc-namespace": openBaoNamespace}}, nil
		},
		run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
			switch program {
			case "git":
				return []byte(f.previous.Plan.Source + "\trefs/heads/main\n"), nil
			case "gh":
				id, _ := strconv.ParseFloat(f.previous.Plan.Run, 64)
				return json.Marshal(object{"status": "completed", "conclusion": "failure", "head_sha": f.previous.Plan.Source,
					"head_branch": "main", "event": "workflow_dispatch", "path": ".github/workflows/prepare-longhorn-v2-node.yaml",
					"id": id, "run_attempt": float64(1), "workflow_id": float64(401122310)})
			}
			for len(args) > 0 && strings.HasPrefix(args[0], "--") {
				args = args[1:]
			}
			switch {
			case args[0] == "get" && strings.HasPrefix(args[2], "--") && args[1] == "configmaps":
				if f.noList {
					return json.Marshal(object{"items": []object{}})
				}
				return json.Marshal(object{"items": f.list("configmap")})
			case args[0] == "get" && strings.HasPrefix(args[2], "--"):
				return json.Marshal(object{"items": f.list(args[1])})
			case args[0] == "get":
				kind := map[string]string{"pod": "pods", "persistentvolumeclaim": "persistentvolumeclaims", "persistentvolume": "persistentvolumes"}[args[1]]
				if kind == "" {
					kind = args[1]
				}
				o := f.objects[kind+"/"+args[2]]
				if o == nil {
					return nil, nil
				}
				return json.Marshal(o)
			case args[0] == "create":
				f.archives++
				var created object
				if err := json.Unmarshal(input, &created); err != nil {
					return nil, err
				}
				valueObject(created, "metadata")["uid"] = "b286e4f7-51db-4bc1-aa4d-000000000501"
				valueObject(created, "metadata")["resourceVersion"] = "6"
				f.add("configmap", created)
				return json.Marshal(created)
			case args[0] == "delete":
				f.deletes++
				delete(f.objects, "configmap/"+openBaoPairJournalName("openbao-1"))
				return nil, nil
			}
			return nil, fmt.Errorf("unexpected request: %v", args)
		}}
}

// evicted records an attempt that evicted its member and then restored it.
func (f *openBaoRestartFixture) evicted() openBaoPairRecord {
	record := f.previous
	pods, claims := "lh-openbao-storage-"+record.Plan.Run, "lh-openbao-claims-"+record.Plan.Run
	record.FenceUser = "fixture-admin"
	record.FenceAssets = [4]benchmarkResource{
		{Name: pods, UID: "5e9c845a-9019-4979-b76e-74012bc03270"}, {Name: pods, UID: "06bccfda-06da-4e88-b52c-906b9911f515"},
		{Name: claims, UID: "e10901f3-f8bb-42a5-b92c-92120c0d790d"}, {Name: claims, UID: "926cc031-9c8c-4941-a9ab-40935d746f6c"}}
	record.Evicting = true
	return record
}

func TestOpenBaoReuseReadsTheRestartedMemberWhileItsStageIsUnwritten(t *testing.T) {
	for state, permitted := range map[string]bool{
		"restarted": true, "archived after the restart": true, "archived by an interrupted retry": true,
		"evicted attempt on other claims": true, "evicted attempt on the same claims": false,
		"unreadable journal": false, "incomplete inventory": false, "staged claim replaced": false,
		"staged volume attached": false, "evicted": false,
	} {
		t.Run(state, func(t *testing.T) {
			f := newOpenBaoRestartFixture(t)
			active := "configmap/" + openBaoPairJournalName("openbao-1")
			switch state {
			case "archived after the restart":
				delete(f.objects, active)
				f.previous.Plan = f.plan(t, f.previous.Plan.Run)
				for i := range f.previous.Destinations {
					f.previous.Destinations[i].Source = f.previous.Plan.Original.Disks[i]
				}
				f.journal("-attempt-"+f.previous.Plan.Run, f.previous)
			case "archived by an interrupted retry":
				delete(f.objects, active)
				f.journal("-attempt-"+f.previous.Plan.Run, f.previous)
			case "evicted attempt on the same claims", "evicted attempt on other claims":
				other := f.evicted()
				other.Plan.Run = "555"
				if state == "evicted attempt on the same claims" {
					other.Plan.StagingRun, other.Plan.StagingSource = f.previous.Plan.Run, f.previous.Plan.Source
				} else {
					for i, kind := range [2]string{"data", "audit"} {
						other.StageAssets[i].Name = "lh-openbao-staging-" + kind + "-555"
						other.Destinations[i].StagingClaim = other.StageAssets[i]
					}
				}
				other.StageAssets[2].Name = "lh-openbao-stage-555"
				for i := range other.Destinations {
					other.Destinations[i].Run, other.Destinations[i].StagingRun = "555", other.Plan.StagingRun
				}
				for i, fence := range [2]string{"lh-openbao-storage-555", "lh-openbao-claims-555"} {
					other.FenceAssets[2*i].Name, other.FenceAssets[2*i+1].Name = fence, fence
				}
				if !other.valid() {
					t.Fatal("the other attempt must be valid, so only its eviction can refuse it")
				}
				f.journal("-attempt-555", other)
			case "unreadable journal":
				f.journal("-attempt-555", openBaoPairRecord{})
			case "incomplete inventory":
				f.noList = true
			case "staged claim replaced":
				valueObject(f.objects["persistentvolumeclaims/lh-openbao-staging-data-123"], "metadata")["uid"] = "ea7ae5dd-dc8b-4207-a89b-a2e6ba5d3412"
			case "staged volume attached":
				valueObject(f.objects["volumes.longhorn.io/"+f.previous.Destinations[0].DestinationVolume.Name], "status")["state"] = "attached"
			case "evicted":
				f.journal("", f.evicted())
			}
			record, _, err := observeReusableOpenBaoStage(t.Context(), f.client(t), f.next, f.previous.Plan.Run, "token")
			if (err == nil) != permitted {
				t.Fatalf("reuse permitted=%t: %v", permitted, err)
			}
			if permitted && record.Destinations != f.previous.Destinations {
				t.Fatal("the reuse lost the journaled destinations")
			}
		})
	}
}

func TestOpenBaoRefusesAValidEvictedAttempt(t *testing.T) {
	f := newOpenBaoRestartFixture(t)
	record := f.evicted()
	if !record.valid() {
		t.Fatal("invalid evicted fixture")
	}
	if _, _, err := bindOpenBaoStageReuse(record, f.next, record.Plan.Run); err == nil {
		t.Fatal("destinations of an evicted attempt were reused")
	}
	planned := f.previous
	planned.Phase, planned.Destinations = openBaoPairPlanned, [2]openBaoStorageRebind{}
	if !planned.valid() {
		t.Fatal("invalid unstaged fixture")
	}
	if _, _, err := bindOpenBaoStageReuse(planned, f.next, planned.Plan.Run); err == nil {
		t.Fatal("an attempt that never staged its destinations was reused")
	}
}

func TestOpenBaoArchivesOnlyARolledBackAttemptOnTheSameServingStorage(t *testing.T) {
	for state, permitted := range map[string]bool{
		"restarted": true, "evicted member recreated": true, "evicted and a peer restarted": true,
		"a peer changed after the current observation": false,
		"evicted and the member moved":                 false, "foreign journal storage": false,
		"disk attached to another server": false, "a fence remains": false,
	} {
		t.Run(state, func(t *testing.T) {
			f := newOpenBaoRestartFixture(t)
			record := &f.previous
			switch state {
			case "evicted member recreated", "evicted and a peer restarted", "evicted and the member moved":
				*record = f.evicted()
				record.Plan.Original.Node, record.Plan.Survivors = f.next.Original.Node, f.next.Survivors
				if state == "evicted and a peer restarted" {
					record.Plan.Survivors[1].Pod.UID = "ea7ae5dd-dc8b-4207-a89b-a2e6ba5d3412"
				}
				if state == "evicted and the member moved" {
					record.Plan.Original.Node = "worker-1"
				}
			case "foreign journal storage":
				record.Plan.Original.Disks[0].PV.UID = "ea7ae5dd-dc8b-4207-a89b-a2e6ba5d3412"
			case "a peer changed after the current observation":
				*record = f.evicted()
				record.Plan.Original.Node, record.Plan.Survivors = f.next.Original.Node, f.next.Survivors
				valueObject(f.objects["pods/openbao-2"], "metadata")["uid"] = "ea7ae5dd-dc8b-4207-a89b-a2e6ba5d3412"
			case "disk attached to another server":
				f.assignee = 1
			case "a fence remains":
				record.FenceUser = "fixture-admin"
				name := "lh-openbao-storage-" + record.Plan.Run
				record.FenceAssets[0] = benchmarkResource{Name: name, UID: "5e9c845a-9019-4979-b76e-74012bc03270"}
				f.add(keeperPolicyKind, object{"metadata": object{"name": name, "uid": "5e9c845a-9019-4979-b76e-74012bc03270", "resourceVersion": "3"}})
			}
			for i := range record.Destinations {
				record.Destinations[i].Source = record.Plan.Original.Disks[i]
			}
			digest, err := openBaoProviderStorageDigest(record.Plan.Original)
			if err != nil {
				t.Fatal(err)
			}
			record.Plan.Input.Digest = digest
			if !record.valid() {
				t.Fatal("the recorded attempt must be valid, so only its storage or peers can refuse it")
			}
			f.journal("", *record)
			err = archiveRestoredOpenBaoAttempt(t.Context(), f.client(t), f.next, "token", "")
			if (err == nil) != permitted {
				t.Fatalf("archive permitted=%t: %v", permitted, err)
			}
			if want := map[bool]int{true: 1}[permitted]; f.archives != want || f.deletes != want {
				t.Fatalf("archives=%d deletes=%d", f.archives, f.deletes)
			}
		})
	}
}
