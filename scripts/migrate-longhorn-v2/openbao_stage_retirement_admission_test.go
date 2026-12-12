package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestOpenBaoStageRetirementNeverAdoptsUnrecordedFences(t *testing.T) {
	record := openBaoStageRetirementFixture(t, "101", 100, false)
	target := record.Destinations[1]
	policies, err := openBaoStageRetirementFences(target)
	if err != nil {
		t.Fatal(err)
	}
	const (
		journalUID = "9aff9321-c8c1-4569-af12-359540e31d51"
		policyUID  = "17843420-46ae-470d-88b6-6f1385ceec2b"
		bindingUID = "3a78a771-6c8c-4c16-be28-3f2a4d18927f"
	)
	for _, tt := range []struct {
		name        string
		policyKnown bool
	}{
		{name: "unknown policy with matching owner"},
		{name: "unknown binding for recorded policy", policyKnown: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			receipt := openBaoStageRetirementReceipt{
				Run: "303", Source: record.Plan.Source,
				Progress: openBaoStageRetirementProgress{ArchiveRun: "101", ServingRun: "202", Target: target},
			}
			if tt.policyKnown {
				receipt.Admission[0].PolicyUID = policyUID
			}
			owner := receipt.Run + ":" + receipt.Source
			metadata := func(id string) object {
				return object{"uid": id, "resourceVersion": "91", "annotations": object{openBaoCopyFenceOwner: owner}}
			}
			policy := policies[0]
			name := text(policy, "metadata", "name")
			policyMetadata := metadata(policyUID)
			policyMetadata["name"] = name
			observedPolicy := object{"apiVersion": benchmarkAdmissionAPI, "kind": "ValidatingAdmissionPolicy",
				"metadata": policyMetadata, "spec": valueObject(policy, "spec")}
			binding := benchmarkDenyBinding(name, policyUID)
			for key, field := range metadata(bindingUID) {
				valueObject(binding, "metadata")[key] = field
			}
			journal := openBaoStageRetirementJournal{
				name: "stage-retirement", id: benchmarkResource{Name: "stage-retirement", Namespace: openBaoPairJournalNamespace, UID: journalUID},
				receipt: receipt, source: receipt.Source,
			}
			encoded, err := json.Marshal(receipt)
			if err != nil {
				t.Fatal(err)
			}
			journalMetadata := metadata(journalUID)
			journalMetadata["name"], journalMetadata["namespace"] = journal.name, openBaoPairJournalNamespace
			observedJournal := object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": journalMetadata, "data": object{"record": string(encoded)}}
			journal.client = client{context: "admin@prod", run: func(_ context.Context, _ []byte, program string, args ...string) ([]byte, error) {
				if program == "git" {
					return []byte(receipt.Source + "\trefs/heads/main\n"), nil
				}
				if program != "kubectl" || len(args) < 4 || args[2] != "get" {
					t.Errorf("unexpected mutation: %s %v", program, args)
					return nil, fmt.Errorf("unexpected command")
				}
				switch strings.SplitN(args[3], ".", 2)[0] {
				case "configmap":
					return json.Marshal(observedJournal)
				case "validatingadmissionpolicies":
					return json.Marshal(observedPolicy)
				case "validatingadmissionpolicybindings":
					return json.Marshal(binding)
				}
				return nil, fmt.Errorf("unexpected resource")
			}}
			if err := journal.bindFences(t.Context(), policies[:1]); err == nil {
				t.Fatal("an unrecorded admission resource was accepted")
			}
		})
	}
}
