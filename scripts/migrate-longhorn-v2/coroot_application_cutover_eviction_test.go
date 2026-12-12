package main

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"
)

func TestCorootApplicationEvictionRequiresExactRunningOriginal(t *testing.T) {
	requested := time.Date(2026, 12, 12, 18, 10, 0, 0, time.UTC)
	t.Run("protected dry-run and eviction", func(t *testing.T) {
		pod, member := corootApplicationShutdownFixture(requested)
		process, ok := corootApplicationProcess(pod, member)
		if !ok {
			t.Fatal("the test original process is not running")
		}
		operations := 0
		source := corootApplicationCutoverPlanFixture(t).Source
		runner := client{context: "admin@prod", run: func(_ context.Context, data []byte, executable string, args ...string) ([]byte, error) {
			if executable == "git" {
				return []byte(source + "\trefs/heads/main\n"), nil
			}
			if executable != "kubectl" {
				t.Fatalf("unexpected command %s", executable)
			}
			switch {
			case slices.Contains(args, "get"):
				return json.Marshal(pod)
			case slices.Contains(args, "create"):
				operations++
				path := "--raw=/api/v1/namespaces/" + member.Pod.Namespace + "/pods/" + member.Pod.Name + "/eviction"
				var eviction object
				if !slices.Contains(args, path) || json.Unmarshal(data, &eviction) != nil ||
					text(eviction, "kind") != "Eviction" || text(eviction, "apiVersion") != "policy/v1" ||
					text(eviction, "deleteOptions", "preconditions", "uid") != member.Pod.UID ||
					text(eviction, "deleteOptions", "preconditions", "resourceVersion") != text(pod, "metadata", "resourceVersion") ||
					value(eviction, "deleteOptions", "gracePeriodSeconds") != float64(30) {
					t.Fatalf("unexpected eviction: %s %v", data, args)
				}
				dry, _ := value(eviction, "deleteOptions", "dryRun").([]any)
				if (operations == 1 && (len(dry) != 1 || dry[0] != "All")) || (operations == 2 && dry != nil) {
					t.Fatalf("unexpected dry-run directive: %v", dry)
				}
				return nil, nil
			default:
				t.Fatalf("unexpected API operation %v", args)
				return nil, nil
			}
		}}
		for _, dry := range []bool{true, false} {
			if err := requestCorootApplicationEviction(t.Context(), runner, source, member, process, dry); err != nil {
				t.Fatal(err)
			}
		}
		valueObject(pod, "metadata")["finalizers"] = []any{"different/owner"}
		if requestCorootApplicationEviction(t.Context(), runner, source, member, process, false) == nil || operations != 2 {
			t.Fatal("an unfenced Pod reached the eviction endpoint")
		}
	})
}

func TestCorootApplicationStopPersistsCleanExitBeforeReleasingOriginal(t *testing.T) {
	record := corootApplicationCutoverPlanFixture(t)
	pod, member := corootApplicationShutdownFixture(time.Now().UTC())
	member.Pod, member.Source = record.Stage.Before.Members[0].Pod, record.Stage.Before.Members[0].Source
	metadata := valueObject(pod, "metadata")
	metadata["finalizers"], metadata["uid"] = nil, member.Pod.UID
	record.Stage.Before.Members[0] = member
	digest, err := corootApplicationScope(record.Stage.Before)
	if err != nil {
		t.Fatal(err)
	}
	record.Stage.Confirmation = digest
	process, ok := corootApplicationProcess(pod, member)
	if !ok {
		t.Fatal("the test process is unavailable")
	}
	record.Process, record.Phase = process, "fences-ready"
	record.PodFence = benchmarkFenceReceipt{PolicyUID: rustFSFixtureUID(63), BindingUID: rustFSFixtureUID(64)}
	record.ClaimFence = benchmarkFenceReceipt{PolicyUID: rustFSFixtureUID(65), BindingUID: rustFSFixtureUID(66)}
	if !record.valid() {
		t.Fatal("the test cutover record is invalid")
	}
	content, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	cm := object{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{"name": record.name(), "namespace": "longhorn-system", "uid": rustFSFixtureUID(120), "resourceVersion": "8",
			"annotations": object{corootApplicationCopyOwner: record.Run + ":" + record.Source}},
		"data": object{"record": string(content)}}
	var order []string
	fake := client{context: "admin@prod", run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
		if program == "git" {
			return []byte(record.Source + "\trefs/heads/main\n"), nil
		}
		switch {
		case slices.Contains(args, "get") && slices.Contains(args, "configmap"):
			return json.Marshal(cm)
		case slices.Contains(args, "get") && slices.Contains(args, "pod"):
			if pod == nil {
				return nil, nil
			}
			return json.Marshal(pod)
		case slices.Contains(args, "patch"):
			var changes []object
			if json.Unmarshal(input, &changes) != nil || len(changes) < 3 {
				t.Fatalf("malformed patch: %s", input)
			}
			if slices.Contains(args, "configmap") {
				valueObject(cm, "data")["record"] = text(changes[len(changes)-1], "value")
				current, err := readCorootApplicationCutoverRecord(cm, 0)
				if err != nil {
					t.Fatal(err)
				}
				order = append(order, current.Phase)
			} else if text(changes[2], "op") == "add" {
				valueObject(pod, "metadata")["finalizers"] = []any{corootApplicationShutdownFinalizer}
				order = append(order, "hold-original")
			} else {
				current, err := readCorootApplicationCutoverRecord(cm, 0)
				if err != nil || current.Phase != "original-stopped" || text(changes[len(changes)-1], "op") != "remove" {
					t.Fatal("the original was released before the clean exit was recorded")
				}
				order = append(order, "release-original")
				pod = nil
			}
			return nil, nil
		case slices.Contains(args, "create"):
			var eviction object
			if json.Unmarshal(input, &eviction) != nil {
				t.Fatal("eviction request did not parse")
			}
			if value(eviction, "deleteOptions", "dryRun") != nil {
				order = append(order, "dry-run-eviction")
				return nil, nil
			}
			order = append(order, "evict-original")
			valueObject(pod, "metadata")["deletionTimestamp"] = time.Now().UTC().Add(30 * time.Second).Format(time.RFC3339)
			status := value(pod, "status", "containerStatuses").([]any)[0].(object)
			status["state"] = object{"terminated": object{
				"containerID": process.Container, "startedAt": process.StartedAt,
				"finishedAt": time.Now().UTC().Format(time.RFC3339), "exitCode": float64(0), "reason": "Completed",
			}}
			return nil, nil
		default:
			t.Fatalf("unexpected API operation %s %v", program, args)
			return nil, nil
		}
	}}
	journal := corootApplicationCutoverJournal{client: fake, identity: benchmarkIdentity(cm), record: record}
	qualified := func(context.Context) error { return nil }
	if err := journal.stopOriginal(t.Context(), qualified, qualified); err != nil {
		t.Fatalf("stop failed after %v: %v", order, err)
	}
	want := []string{"eviction-requested", "hold-original", "dry-run-eviction", "evict-original", "original-stopped", "release-original"}
	if !slices.Equal(order, want) || journal.record.Phase != "original-stopped" || pod != nil {
		t.Fatalf("unexpected clean stop sequence %v", order)
	}
}
