package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestKubescapeReplayScopeAllowsOnlyAnExactRetiredJournal(t *testing.T) {
	for _, trial := range []struct {
		name        string
		retirement  string
		wrongSource bool
		want        bool
	}{
		{name: "verified retired attempt", retirement: kubescapeReplayRetired, want: true},
		{name: "awaiting final control cleanup", retirement: kubescapeRetireFence},
		{name: "retired record with conflicting ownership", retirement: kubescapeReplayRetired, wrongSource: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			r := kubescapeReplayCompletedFixture(t)
			r.Retirement = trial.retirement
			cm, err := r.manifest()
			if err != nil {
				t.Fatal(err)
			}
			meta := valueObject(cm, "metadata")
			meta["uid"], meta["resourceVersion"] = rustFSFixtureUID(191), "23"
			if trial.wrongSource {
				valueObject(meta, "annotations")[kubescapeReplayOwner] = "different-owner"
			}
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if len(data) != 0 || program != "kubectl" || len(args) < 4 || args[2] != "get" {
					return nil, errors.New("retired-attempt inventory must only read")
				}
				items := []object{}
				if args[3] == "configmaps" && args[len(args)-1] == "--namespace="+kubescapeReplayJournalNamespace {
					items = append(items, cm)
				}
				return json.Marshal(object{"items": items})
			}}
			if err := c.verifyKubescapeReplayScopeClear(t.Context()); (err == nil) != trial.want {
				t.Fatalf("journal accepted=%t want=%t err=%v", err == nil, trial.want, err)
			}
		})
	}
}

func TestKubescapeReplayCannotRetireTheFenceBeforeControlCleanup(t *testing.T) {
	r := kubescapeReplayCompletedFixture(t)
	for _, stage := range []string{kubescapeScratchRetired, kubescapeRetireControls} {
		j := kubescapeReplayJournal{Record: r}
		j.Record.Retirement = stage
		c := client{run: func(context.Context, []byte, string, ...string) ([]byte, error) {
			t.Fatal("a premature finalization reached Kubernetes")
			return nil, nil
		}}
		if err := j.setKubescapeRetirement(t.Context(), c, kubescapeReplayRetired); err == nil {
			t.Fatalf("accepted finalization from %s", stage)
		}
	}
}

func TestKubescapeReplayChecksResidualVeleroTransferOwnership(t *testing.T) {
	r := kubescapeReplayCompletedFixture(t)
	for _, trial := range []struct {
		name     string
		relation string
		want     bool
	}{
		{name: "unrelated transfer", want: true},
		{name: "linked by UID without labels", relation: "owner"},
		{name: "linked by isolated namespace", relation: "pod"},
		{name: "the original transfer's name survived", relation: "transfer"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			s := r.scratch()
			transfer := rustFSObject("velero.io/v1", "PodVolumeRestore", "velero", "unrelated", 193, object{}, nil)
			switch trial.relation {
			case "owner":
				valueObject(transfer, "metadata")["ownerReferences"] = []any{
					object{"kind": "Restore", "name": s.Restore.Name, "uid": s.Restore.UID},
				}
			case "pod":
				valueObject(transfer, "spec")["pod"] = object{"namespace": s.Pod.Namespace}
			case "transfer":
				valueObject(transfer, "metadata")["name"] = r.Result.Name
			}
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if len(data) != 0 || program != "kubectl" || len(args) < 4 || args[2] != "get" || args[3] != "podvolumerestores.velero.io" {
					return nil, errors.New("unexpected native Velero request")
				}
				return json.Marshal(object{"items": []object{transfer}})
			}}
			if err := verifyKubescapeVeleroTransferAbsent(t.Context(), c, s, *r.Result); (err == nil) != trial.want {
				t.Fatalf("absence admitted=%t want=%t err=%v", err == nil, trial.want, err)
			}
		})
	}
}

func TestKubescapeReplayRefusesRestoreDeletionWithAnUnexpectedDependent(t *testing.T) {
	r := kubescapeReplayCompletedFixture(t)
	storage := r.scratch()
	id := storage.Restore
	desired := rustFSObject("velero.io/v1", "Restore", id.Namespace, id.Name, 190,
		object{"backupName": r.Archive.Source.Backup.Parent.Name}, nil)
	restore := cloneKubescapeReplayFixture(desired)
	meta := valueObject(restore, "metadata")
	meta["uid"] = id.UID
	meta["labels"] = object{kubescapeReplayOwner: r.Request.Run, "velero.io/exclude-from-backup": "true"}
	restore["status"] = object{"phase": "Completed", "completionTimestamp": "2026-12-15T14:00:00Z"}
	unexpected := rustFSObject("velero.io/v1", "PodVolumeRestore", "velero", "unexpected-dependent", 221, object{}, nil)
	valueObject(unexpected, "metadata")["ownerReferences"] = []any{
		object{"apiVersion": "velero.io/v1", "kind": "Restore", "name": id.Name, "uid": id.UID},
	}
	var checkedTransfers bool
	c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
		if len(data) != 0 || program != "kubectl" || len(args) < 4 || args[2] != "get" {
			t.Fatal("an unexpected dependent must stop cleanup before any write")
		}
		switch args[3] {
		case "restores.velero.io":
			return json.Marshal(restore)
		case "podvolumerestores.velero.io":
			checkedTransfers = true
			return json.Marshal(object{"items": []object{unexpected}})
		default:
			return nil, errors.New("unexpected native Velero request")
		}
	}}
	assets, err := r.replayAssets()
	if err != nil {
		t.Fatal(err)
	}
	assets.Restore.restore = desired
	j := kubescapeReplayJournal{Record: r}
	if err := j.removeKubescapeVeleroRestore(t.Context(), c, assets, storage); err == nil || !checkedTransfers {
		t.Fatalf("the unexpected dependent was not checked and refused: checked=%t, err=%v", checkedTransfers, err)
	}
}
