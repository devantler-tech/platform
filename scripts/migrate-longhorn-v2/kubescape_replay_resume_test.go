package main

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
)

func TestKubescapeResumeRequiresTheOriginalAndPreviousExecutorsToBeStopped(t *testing.T) {
	for _, trial := range []struct {
		name        string
		original    string
		previous    string
		attempt     uint64
		shouldAdmit bool
	}{
		{name: "both protected attempts stopped", original: "failure", previous: "cancelled", attempt: 1, shouldAdmit: true},
		{name: "first attempt is still running", original: "", previous: "cancelled", attempt: 1},
		{name: "recovery still owns scratch", original: "failure", previous: "", attempt: 1},
		{name: "first attempt already verified", original: "success", previous: "cancelled", attempt: 1},
		{name: "a workflow rerun replaced an original attempt", original: "failure", previous: "cancelled", attempt: 2},
	} {
		t.Run(trial.name, func(t *testing.T) {
			r := kubescapeReplayCompletedFixture(t)
			id := benchmarkResource{Name: kubescapeReplayJournalPrefix + r.Request.Run, Namespace: kubescapeReplayJournalNamespace, UID: rustFSFixtureUID(182)}
			r.Recovery = &kubescapeReplayExecution{
				Run: "86801", Source: strings.Repeat("c", 40), PlatformDigest: "sha256:" + strings.Repeat("e", 64), JournalUID: id.UID,
			}
			cm, err := r.manifest()
			if err != nil {
				t.Fatal(err)
			}
			m := valueObject(cm, "metadata")
			m["uid"], m["resourceVersion"] = id.UID, "71"
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if len(data) != 0 || !kubescapeReplayReadAllowed(program, args...) {
					t.Fatal("interruption observation attempted a write or an unscoped read")
				}
				if program == "kubectl" {
					return json.Marshal(cm)
				}
				run := strings.TrimPrefix(args[1], "repos/devantler-tech/platform/actions/runs/")
				number, _ := strconv.ParseInt(run, 10, 64)
				outcome, source := trial.original, r.Request.Source
				if run == r.Recovery.Run {
					outcome, source = trial.previous, r.Recovery.Source
				}
				status := "completed"
				if outcome == "" {
					status = "in_progress"
				}
				return json.Marshal(finishedMigrationRun{
					ID: number, Status: status, Conclusion: outcome, Source: source, Branch: "main",
					Event: "workflow_dispatch", Attempt: trial.attempt, Path: ".github/workflows/prepare-longhorn-v2-node.yaml",
				})
			}}
			j, err := readInterruptedKubescapeReplay(t.Context(), c, r.Request.Run)
			if (err == nil) != trial.shouldAdmit || err == nil && j.ID != id {
				t.Fatalf("interrupted journal admitted=%t want=%t err=%v", err == nil, trial.shouldAdmit, err)
			}
			if trial.shouldAdmit {
				if _, err := j.execution(); !errors.Is(err, errKubescapeReplayJournal) {
					t.Fatal("the read-only observer was treated as the recorded executor")
				}
				j.recoverer = *r.Recovery
				exec, err := j.execution()
				if err != nil || exec.Source != r.Recovery.Source || exec.Source == r.Request.Source {
					t.Fatal("execution lost the original provenance or current executor")
				}
			}
		})
	}
}

func TestKubescapeResumeConfirmationBindsTheExactRecordAndAcceptedRelease(t *testing.T) {
	r := kubescapeReplayCompletedFixture(t)
	id := benchmarkResource{Name: kubescapeReplayJournalPrefix + r.Request.Run, Namespace: kubescapeReplayJournalNamespace, UID: rustFSFixtureUID(183)}
	j := kubescapeReplayJournal{ID: id, Record: r}
	source, artifact := strings.Repeat("f", 40), "sha256:"+strings.Repeat("a", 64)
	want, err := j.resumeConfirmation(source, artifact, kubescapePendingAsset{})
	if err != nil || !retentionDigest.MatchString(want) {
		t.Fatalf("valid stopped replay journal was refused: %v", err)
	}
	for _, trial := range []struct {
		source, artifact string
		journal          kubescapeReplayJournal
	}{
		{source, "sha256:" + strings.Repeat("9", 64), j},
		{strings.Repeat("e", 40), artifact, j},
		{source, artifact, kubescapeReplayJournal{ID: benchmarkResource{Name: id.Name, Namespace: id.Namespace, UID: rustFSFixtureUID(184)}, Record: r}},
	} {
		actual, err := trial.journal.resumeConfirmation(trial.source, trial.artifact, kubescapePendingAsset{})
		if err != nil || actual == want {
			t.Fatal("changing the active release or stopped journal did not change the required confirmation")
		}
	}
}

func TestKubescapeResumeClaimsTheSameJournalWithoutChangingRestoreProvenance(t *testing.T) {
	record := kubescapeReplayCompletedFixture(t)
	record.Retirement = kubescapeReleaseScratch
	cm, err := record.manifest()
	if err != nil {
		t.Fatal(err)
	}
	meta := valueObject(cm, "metadata")
	meta["uid"], meta["resourceVersion"] = rustFSFixtureUID(186), "45"
	j := kubescapeReplayJournal{ID: benchmarkIdentity(cm), Record: record}
	resume := kubescapeReplayExecution{
		Run: "86801", Source: strings.Repeat("c", 40), PlatformDigest: "sha256:" + strings.Repeat("e", 64), JournalUID: j.ID.UID,
	}
	stopped, patched := false, false
	c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
		switch program {
		case "gh":
			stopped = true
			run, _ := strconv.ParseInt(record.Request.Run, 10, 64)
			return json.Marshal(finishedMigrationRun{
				ID: run, Source: record.Request.Source, Status: "completed", Conclusion: "cancelled",
				Branch: "main", Event: "workflow_dispatch", Attempt: 1, Path: ".github/workflows/prepare-longhorn-v2-node.yaml",
			})
		case "git":
			return []byte(resume.Source + "\trefs/heads/main\n"), nil
		case "kubectl":
			if len(args) >= 5 && args[3] == "configmap" && args[4] == j.ID.Name {
				if args[2] == "get" {
					return json.Marshal(cm)
				}
				var patch []object
				if !stopped || args[2] != "patch" || json.Unmarshal(data, &patch) != nil ||
					len(patch) != 4 || text(patch[0], "value") != j.ID.UID || text(patch[1], "value") != "45" ||
					text(patch[2], "path") != "/data/record" || text(patch[2], "value") != text(cm, "data", "record") ||
					text(patch[3], "path") != "/data/record" {
					t.Fatal("resume claim did not compare the original journal identity and contents")
				}
				patched = true
				valueObject(cm, "data")["record"] = text(patch[3], "value")
				return nil, nil
			}
		}
		t.Fatal("resume claim reached an unexpected command")
		return nil, errKubescapeReplayJournal
	}}
	if err := j.claimKubescapeReplayResume(t.Context(), c, resume); err != nil || !patched {
		t.Fatalf("the exact original journal was not claimed: %v", err)
	}
	got, err := j.execution()
	if err != nil || got != resume || !recoveryJSONEqual(j.Record.Request, record.Request) ||
		j.Record.Archive != record.Archive || j.Record.Retirement != record.Retirement {
		t.Fatal("claim changed original restore provenance or retirement progress")
	}
}
