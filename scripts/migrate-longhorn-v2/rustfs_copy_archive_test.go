package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestRustFSCopyArchiveAcceptsOnlyAnImmutableProvedRollback(t *testing.T) {
	tests := []struct {
		name        string
		change      func(*rustFSCopyRecord, object)
		wantArchive bool
	}{
		{name: "owned terminal record", wantArchive: true},
		{name: "an active migration", change: func(r *rustFSCopyRecord, _ object) { r.Phase = "qualified" }},
		{name: "a mutable record", change: func(_ *rustFSCopyRecord, cm object) { cm["immutable"] = false }},
		{name: "a different stage UID", change: func(_ *rustFSCopyRecord, cm object) {
			valueObject(cm, "metadata", "labels")[rustFSArchiveStage] = rustFSFixtureUID(30)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, r := rustFSActivationFixture(t)
			r.Phase, r.EarlyRestore = "original-serving", true
			r.StopRequested, r.Exited, r.Copy, r.Digest = 0, 0, benchmarkResource{}, ""
			cm := rustFSObject("v1", "ConfigMap", "longhorn-system", rustFSArchiveName(r), 27, nil, nil)
			cm["immutable"] = true
			meta := valueObject(cm, "metadata")
			meta["annotations"] = object{rustFSCopyOwner: r.Run + ":" + r.Source}
			meta["labels"] = object{rustFSArchiveStage: r.StageID.UID}
			if tt.change != nil {
				tt.change(&r, cm)
			}
			raw, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			cm["data"] = object{"record": string(raw)}
			got, err := readRustFSArchivedCopy(cm)
			if tt.wantArchive {
				if err != nil || got != r {
					t.Fatalf("the exact rollback must remain readable: %v", err)
				}
			} else if err == nil {
				t.Fatal("an unsafe archive was accepted")
			}
		})
	}
}

func TestRustFSStageCanBeRequalifiedWithoutChangingItsStorage(t *testing.T) {
	_, archived := rustFSActivationFixture(t)
	archived.Phase, archived.EarlyRestore = "original-serving", true
	archived.StopRequested, archived.Exited, archived.Copy, archived.Digest = 0, 0, benchmarkResource{}, ""
	raw, err := json.Marshal(archived)
	if err != nil {
		t.Fatal(err)
	}
	cm := rustFSObject("v1", "ConfigMap", "longhorn-system", rustFSArchiveName(archived), 27, nil, nil)
	cm["immutable"] = true
	meta := valueObject(cm, "metadata")
	meta["annotations"] = object{rustFSCopyOwner: archived.Run + ":" + archived.Source}
	meta["labels"] = object{rustFSArchiveStage: archived.StageID.UID}
	cm["data"] = object{"record": string(raw)}
	c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
		want := "--context=admin@prod --request-timeout=20s get configmaps --namespace=longhorn-system --output=json --selector=" +
			rustFSArchiveStage + "=" + archived.StageID.UID
		if data != nil || program != "kubectl" || strings.Join(args, " ") != want {
			t.Fatalf("unexpected request: %s %v", program, args)
		}
		return json.Marshal(object{"kind": "List", "items": []object{cm}})
	}}
	fresh := archived.Stage
	fresh.AttemptRun, fresh.AttemptSource, fresh.Confirmation = "12345678909", strings.Repeat("b", 40), strings.Repeat("c", 64)
	prep := rustFSCopyPreflight{StageID: archived.StageID, Stage: fresh}
	incomplete, err := c.rustFSStageMayContainIncompleteCopy(t.Context(), prep)
	if err != nil || incomplete {
		t.Fatalf("the same empty backend must remain usable after a new observation: %v", err)
	}
	prep.Stage.Volume.UID = rustFSFixtureUID(30)
	if _, err := c.rustFSStageMayContainIncompleteCopy(t.Context(), prep); err == nil {
		t.Fatal("a different backend must not reuse the original stage identity")
	}
}
