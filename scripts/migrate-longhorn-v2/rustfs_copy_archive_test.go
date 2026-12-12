package main

import (
	"encoding/json"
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
