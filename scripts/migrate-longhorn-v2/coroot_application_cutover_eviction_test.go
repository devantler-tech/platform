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
