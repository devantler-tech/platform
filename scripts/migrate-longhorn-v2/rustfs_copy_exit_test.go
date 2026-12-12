package main

import (
	"strings"
	"testing"
	"time"
)

func TestRustFSCopyUsesOnlyTheHeldOriginalExit(t *testing.T) {
	run, source := "12345678907", strings.Repeat("c", 40)
	requested := time.Date(2026, 12, 4, 20, 1, 0, 0, time.UTC)
	finished := requested.Add(5 * time.Second)
	for _, scenario := range []string{"clean", "terminal grace zero", "zero grace stale exit", "short grace", "wrong image", "nonzero exit", "old exit", "wrong owner"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := rustFSServingFixture()
			original, err := rustFSSourceIdentity(fixture)
			if err != nil {
				t.Fatal(err)
			}
			pod := fixture.pods[0]
			hold, err := rustFSCopyHoldChanges(pod, original, run, source)
			if err != nil || len(hold) != 2 {
				t.Fatalf("the exact running process should qualify for the readback hold: %v", err)
			}
			metadata := valueObject(pod, "metadata")
			metadata["finalizers"], metadata["annotations"] = hold[0]["value"], hold[1]["value"]
			metadata["deletionTimestamp"] = requested.Add(120 * time.Second).Format(time.RFC3339)
			metadata["deletionGracePeriodSeconds"] = float64(120)
			status := value(pod, "status", "containerStatuses").([]any)[0].(object)
			terminated := object{"containerID": original.Container, "startedAt": original.StartedAt,
				"finishedAt": finished.Format(time.RFC3339), "reason": "Completed", "exitCode": float64(0)}
			status["state"] = object{"terminated": terminated}
			switch scenario {
			case "terminal grace zero":
				metadata["deletionGracePeriodSeconds"] = float64(0)
				metadata["deletionTimestamp"] = finished.Format(time.RFC3339)
			case "zero grace stale exit":
				metadata["deletionGracePeriodSeconds"] = float64(0)
				terminated["finishedAt"] = requested.Add(-time.Second).Format(time.RFC3339)
			case "short grace":
				metadata["deletionGracePeriodSeconds"] = float64(30)
			case "wrong image":
				status["imageID"] = "different"
			case "nonzero exit":
				terminated["exitCode"] = float64(137)
			case "old exit":
				terminated["finishedAt"] = requested.Add(-time.Second).Format(time.RFC3339)
			case "wrong owner":
				valueObject(pod, "metadata", "annotations")[rustFSCopyOwner] = "another-run"
			}
			at, err := rustFSCopyExitTime(pod, original, run, source, requested, finished.Add(time.Second))
			clean := scenario == "clean" || scenario == "terminal grace zero"
			if (err == nil) != clean || err == nil && !at.Equal(finished) {
				t.Fatalf("unexpected native exit proof: %v %v", at, err)
			}
			restored, restoreErr := rustFSOriginalExitTime(pod, original, run, source, requested, finished.Add(time.Second), false)
			canRestore := clean || scenario == "nonzero exit"
			if (restoreErr == nil) != canRestore || restoreErr == nil && !restored.Equal(finished) {
				t.Fatalf("unexpected native original-restart proof: %v %v", restored, restoreErr)
			}
		})
	}
}
