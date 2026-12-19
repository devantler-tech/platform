package main

import (
	"context"
	"encoding/json"
	"errors"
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
