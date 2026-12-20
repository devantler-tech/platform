package main

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
)

func TestKubescapeReplayPendingObservationRejectsObjectsOutsideItsCreateIntent(t *testing.T) {
	r, assets := kubescapeReplayJournalFixture(t)
	r.Pending, r.PendingAt = "policy", "2026-12-15T13:02:00Z"
	asset := kubescapeReplayAssetList(assets, "")[0]
	created := cloneKubescapeReplayFixture(asset.manifest)
	meta := valueObject(created, "metadata")
	meta["uid"], meta["resourceVersion"], meta["creationTimestamp"] = rustFSFixtureUID(199), "27", "2026-12-15T13:02:00Z"
	journal := kubescapeReplayJournal{Record: r, ID: benchmarkResource{
		Name: kubescapeReplayJournalPrefix + r.Request.Run, Namespace: kubescapeReplayJournalNamespace, UID: rustFSFixtureUID(198),
	}}
	for _, trial := range []struct {
		name        string
		change      func(object) object
		wantPresent bool
		wantError   bool
	}{
		{name: "the scoped create took effect", wantPresent: true},
		{name: "the scoped create did not take effect", change: func(object) object { return nil }},
		{name: "a matching policy predates this create intent", wantError: true, change: func(o object) object {
			valueObject(o, "metadata")["creationTimestamp"] = "2026-12-15T13:01:59Z"
			return o
		}},
		{name: "a policy was replaced with different admission rules", wantError: true, change: func(o object) object {
			o["spec"] = object{"failurePolicy": "Ignore"}
			return o
		}},
		{name: "a policy has another owner", wantError: true, change: func(o object) object {
			valueObject(o, "metadata", "labels")[kubescapeReplayOwner] = "unexpected"
			return o
		}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			actual := cloneKubescapeReplayFixture(created)
			if trial.change != nil {
				actual = trial.change(actual)
			}
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if len(data) != 0 || program != "kubectl" || len(args) != 7 || args[2] != "get" || args[3] != keeperPolicyKind ||
					args[4] != text(asset.manifest, "metadata", "name") || args[6] != "--ignore-not-found" {
					return nil, errors.New("the write intent attempted a different resource")
				}
				if actual == nil {
					return nil, nil
				}
				return json.Marshal(actual)
			}}
			got, err := journal.readPendingKubescapeAsset(t.Context(), c, asset)
			if (err != nil) != trial.wantError || err == nil && (got.Role != "policy" || (got.ID != (benchmarkResource{})) != trial.wantPresent) {
				t.Fatalf("pending asset=%+v err=%v", got, err)
			}
		})
	}
}

func TestKubescapeSetupResumeBindsThePendingResourceBeforeItCanBeAdopted(t *testing.T) {
	r, assets := kubescapeReplayJournalFixture(t)
	r.Pending, r.PendingAt = "policy", "2026-12-15T13:02:00Z"
	asset := kubescapeReplayAssetList(assets, "")[0]
	created := cloneKubescapeReplayFixture(asset.manifest)
	meta := valueObject(created, "metadata")
	meta["uid"], meta["resourceVersion"], meta["creationTimestamp"] = rustFSFixtureUID(199), "27", "2026-12-15T13:02:00Z"
	journal := kubescapeReplayJournal{Record: r, ID: benchmarkResource{
		Name: kubescapeReplayJournalPrefix + r.Request.Run, Namespace: kubescapeReplayJournalNamespace, UID: rustFSFixtureUID(198),
	}}
	source, digest := strings.Repeat("b", 40), "sha256:"+strings.Repeat("d", 64)
	proof, err := journal.resumeConfirmation(source, digest, kubescapePendingAsset{Role: "policy"})
	if err != nil {
		t.Fatal(err)
	}
	observed := kubescapePendingAsset{Role: "policy", ID: benchmarkIdentity(created)}
	rebound, err := journal.resumeConfirmation(source, digest, observed)
	if err != nil || proof == rebound {
		t.Fatal("presence of the pending write did not affect the resume confirmation")
	}
	observed.ID.UID = rustFSFixtureUID(197)
	c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
		if len(data) != 0 || program != "kubectl" || len(args) < 4 || args[2] != "get" {
			t.Fatal("the pending object identity changed and must never be patched")
		}
		return json.Marshal(created)
	}}
	if err := journal.finishPendingKubescapeAsset(t.Context(), c, kubescapeReplayPlan{}, observed); !errors.Is(err, errKubescapeReplayJournal) {
		t.Fatalf("a pending replacement passed the resume guard: %v", err)
	}
}

func TestKubescapeResumeQualifiesTheBoundScratchClaim(t *testing.T) {
	r := kubescapeReplayCompletedFixture(t)
	r.Assets = r.Assets[:len(r.Assets)-1]
	r.Attachment, r.Result = nil, nil
	r.Pending, r.PendingAt = "restore", "2026-12-15T13:02:00Z"
	assets, err := r.replayAssets()
	if err != nil {
		t.Fatal(err)
	}
	claimID := r.asset("claim")
	pvName := "pvc-" + claimID.UID
	size := text(assets.Restore.claim, "spec", "resources", "requests", "storage")
	live := map[[2]string]object{}
	for i, asset := range kubescapeReplayAssetList(assets, r.asset("policy").UID) {
		if i >= len(r.Assets) {
			break
		}
		id := r.Assets[i]
		obj := cloneKubescapeReplayFixture(asset.manifest)
		meta := valueObject(obj, "metadata")
		meta["uid"], meta["resourceVersion"] = id.UID, "259"
		if text(obj, "kind") == "Namespace" {
			obj["status"] = object{"phase": "Active"}
		}
		live[[2]string{asset.resource, id.Name}] = obj
	}
	claim := live[[2]string{"persistentvolumeclaim", claimID.Name}]
	valueObject(claim, "spec")["volumeName"] = pvName
	claim["status"] = object{"phase": "Bound", "capacity": object{"storage": size}}
	pv := rustFSObject("v1", "PersistentVolume", "", pvName, 261, object{
		"capacity": object{"storage": size}, "volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"},
		"persistentVolumeReclaimPolicy": "Retain", "storageClassName": "longhorn-v2",
		"csi":      object{"driver": "driver.longhorn.io", "volumeHandle": pvName},
		"claimRef": object{"name": claimID.Name, "namespace": claimID.Namespace, "uid": claimID.UID},
	}, object{"phase": "Bound"})
	volume := rustFSObject("longhorn.io/v1beta2", "Volume", "longhorn-system", pvName, 262,
		object{"dataEngine": "v2", "size": strconv.FormatUint(providerVolumeBytes(size), 10)},
		object{"kubernetesStatus": object{"pvName": pvName, "pvcName": claimID.Name, "namespace": claimID.Namespace}})
	live[[2]string{"persistentvolume", pvName}] = pv
	live[[2]string{"volumes.longhorn.io", pvName}] = volume
	c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
		if data != nil || program != "kubectl" || len(args) < 6 || args[2] != "get" {
			t.Fatalf("resume qualification attempted an unexpected operation: %v", args)
		}
		obj := live[[2]string{args[3], args[4]}]
		if obj == nil {
			t.Fatalf("resume qualification read an unexpected object: %v", args)
		}
		return json.Marshal(obj)
	}}
	journal := kubescapeReplayJournal{Record: r}
	liveClaim, livePV, liveVolume := claim, pv, volume
	for _, trial := range []struct {
		name     string
		adopting bool
		want     bool
		change   func()
	}{
		{name: "unbound claim can precede a restore", want: true, change: func() {
			delete(valueObject(claim, "spec"), "volumeName")
			claim["status"] = object{"phase": "Pending"}
		}},
		{name: "exact V2 allocation can resume an existing restore", adopting: true, want: true},
		{name: "bound storage cannot start a restore"},
		{name: "incomplete binding remains held", adopting: true, change: func() {
			claim["status"] = object{"phase": "Pending"}
		}},
		{name: "foreign PV name", adopting: true, change: func() {
			valueObject(claim, "spec")["volumeName"] = "foreign-pv"
		}},
		{name: "other claim UID", adopting: true, change: func() {
			valueObject(claim, "metadata")["uid"] = rustFSFixtureUID(280)
		}},
		{name: "claim gained a selector", adopting: true, change: func() {
			valueObject(claim, "spec")["selector"] = object{"matchLabels": object{"source": "other"}}
		}},
		{name: "PV points at another claim", adopting: true, change: func() {
			valueObject(pv, "spec", "claimRef")["uid"] = rustFSFixtureUID(281)
		}},
		{name: "PV will be automatically deleted", adopting: true, change: func() {
			valueObject(pv, "spec")["persistentVolumeReclaimPolicy"] = "Delete"
		}},
		{name: "backend is V1", adopting: true, change: func() {
			valueObject(volume, "spec")["dataEngine"] = "v1"
		}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			claim, pv, volume = cloneKubescapeReplayFixture(liveClaim), cloneKubescapeReplayFixture(livePV), cloneKubescapeReplayFixture(liveVolume)
			live[[2]string{"persistentvolumeclaim", claimID.Name}] = claim
			live[[2]string{"persistentvolume", pvName}] = pv
			live[[2]string{"volumes.longhorn.io", pvName}] = volume
			if trial.change != nil {
				trial.change()
			}
			if err := journal.verifyInstalledKubescapeAssets(t.Context(), c, assets, trial.adopting); (err == nil) != trial.want {
				t.Fatalf("unexpected resume storage qualification: %v", err)
			}
		})
	}
}
