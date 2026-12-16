package main

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
)

func TestCorootApplicationCopyIsolationRejectsReplacedPod(t *testing.T) {
	record, _, _, _ := corootApplicationRebindFixture(t)
	ns := corootApplicationNamespace
	podID := benchmarkResource{Name: corootApplicationCopyPodPrefix + record.Run,
		Namespace: ns, UID: "a0000000-0000-0000-0000-000000000001"}
	policyID := benchmarkResource{Name: corootApplicationCopyIsolation.Prefix + record.Run,
		Namespace: ns, UID: "a0000000-0000-0000-0000-000000000002"}
	calls := 0
	c := client{context: "admin@prod", run: func(_ context.Context, payload []byte, command string, args ...string) ([]byte, error) {
		calls++
		if calls != 1 || len(payload) != 0 || command != "kubectl" ||
			!slices.Contains(args, "get") || !slices.Contains(args, "pod") || !slices.Contains(args, podID.Name) {
			t.Fatal("a replaced copy Pod must prevent subsequent isolation reads and writes")
		}
		return json.Marshal(object{"apiVersion": "v1", "kind": "Pod",
			"metadata": object{"name": podID.Name, "namespace": ns, "uid": "a0000000-0000-0000-0000-000000000003"}})
	}}
	if pod, _, err := readCorootApplicationCopyIsolation(t.Context(), c, record.Stage, record.Run, record.Source, podID, policyID); err == nil ||
		pod != nil || calls != 1 {
		t.Fatal("the replaced copy Pod was not refused at the observed UID boundary")
	}
	policyID.UID = podID.UID
	if pod, _, err := readCorootApplicationCopyIsolation(t.Context(), c, record.Stage, record.Run, record.Source, podID, policyID); err == nil ||
		pod != nil || calls != 1 {
		t.Fatal("unrelated objects sharing an identity must fail before native reads")
	}
}
