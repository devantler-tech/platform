package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestKubescapeReplayReceiptsBindAnExactCompletedProtectedCapturePair(t *testing.T) {
	for _, trial := range []struct {
		name        string
		change      string
		shouldAdmit bool
	}{
		{name: "both immutable records and first runs", shouldAdmit: true},
		{name: "the before record was replaced", change: "replace"},
		{name: "the after record metadata was relabelled", change: "relabel"},
		{name: "the before operation was retried", change: "retry"},
		{name: "the before operation did not succeed", change: "fail"},
		{name: "the after operation used an unrelated workflow", change: "path"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			archive, before, after := kubescapeReplayWitnessFixture()
			older := archive
			older.Source.Backup = before.Backup
			older.Starts, older.Completes = archive.Starts.Add(-24*time.Hour), archive.Starts.Add(-23*time.Hour)
			previous := kubescapeWitnessReceipt{Run: "1234", Source: strings.Repeat("a", 40),
				kubescapeWitnessObservation: kubescapeWitnessObservation{Capture: before, Archive: older}}
			priorID := benchmarkResource{Name: kubescapeWitnessReceiptPrefix + previous.Run, Namespace: kubescapeReplayJournalNamespace, UID: rustFSFixtureUID(170)}
			following := kubescapeWitnessReceipt{Run: "1235", Source: strings.Repeat("b", 40),
				kubescapeWitnessObservation: kubescapeWitnessObservation{Capture: after, Archive: archive}, Before: &priorID}

			objects := map[string]object{}
			runs := map[string]finishedMigrationRun{}
			for i, r := range []kubescapeWitnessReceipt{previous, following} {
				cm, err := r.manifest()
				if err != nil {
					t.Fatal(err)
				}
				m := valueObject(cm, "metadata")
				m["uid"], m["resourceVersion"] = rustFSFixtureUID(170+i), "42"
				objects[kubescapeWitnessReceiptPrefix+r.Run] = cm
				runs[r.Run] = finishedMigrationRun{ID: int64(1234 + i), Source: r.Source, Status: "completed", Conclusion: "success",
					Branch: "main", Event: "workflow_dispatch", Attempt: 1, Path: ".github/workflows/prepare-longhorn-v2-node.yaml"}
			}
			earlierRun := runs[previous.Run]
			laterRun := runs[following.Run]
			switch trial.change {
			case "replace":
				valueObject(objects[priorID.Name], "metadata")["uid"] = rustFSFixtureUID(179)
			case "relabel":
				valueObject(objects[kubescapeWitnessReceiptPrefix+following.Run], "metadata", "annotations")[kubescapeWitnessReceiptOwner] = "wrong"
			case "retry":
				earlierRun.Attempt = 2
			case "fail":
				earlierRun.Conclusion = "failure"
			case "path":
				laterRun.Path = ".github/workflows/another-dispatch.yaml"
			}
			runs[previous.Run], runs[following.Run] = earlierRun, laterRun
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if data != nil || !kubescapeWitnessReadAllowed("admin@prod", program, args...) {
					return nil, errors.New("receipt verification attempted an unscoped request")
				}
				if program == "kubectl" {
					return json.Marshal(objects[args[4]])
				}
				return json.Marshal(runs[strings.TrimPrefix(args[1], "repos/devantler-tech/platform/actions/runs/")])
			}}
			pair, err := c.readKubescapeWitnessPair(t.Context(), following.Run)
			if (err == nil) != trial.shouldAdmit || err == nil && (pair.Before.Run != previous.Run || pair.After.Run != following.Run) {
				t.Fatalf("receipt admission=%t want=%t err=%v", err == nil, trial.shouldAdmit, err)
			}
		})
	}
}

func TestKubescapeWitnessDispatchRequiresASeparatePriorProtectedRun(t *testing.T) {
	for _, trial := range []struct {
		confirmation string
		attempt      string
		wantBefore   string
		allowed      bool
	}{
		{recordKubescapeWitnessOperation + ":before", "1", "", true},
		{recordKubescapeWitnessOperation + ":after:1235", "1", "1235", true},
		{recordKubescapeWitnessOperation + ":after:1234", "1", "", false},
		{recordKubescapeWitnessOperation + ":after:01235", "1", "", false},
		{recordKubescapeWitnessOperation + ":after:1235", "2", "", false},
	} {
		env := nativeSeedDispatch()
		env["LONGHORN_V2_OPERATION"], env["LONGHORN_V2_CONFIRM"] = recordKubescapeWitnessOperation, trial.confirmation
		env["GITHUB_RUN_ID"], env["GITHUB_RUN_ATTEMPT"] = "1234", trial.attempt
		run, err := authorizeKubescapeWitnessCapture(func(key string) string { return env[key] })
		if (err == nil) != trial.allowed || run != trial.wantBefore {
			t.Fatalf("confirmation %q: run=%q approved=%t want=%t", trial.confirmation, run, err == nil, trial.allowed)
		}
	}
}
