package main

import (
	"strings"
	"testing"
)

func TestActualBudgetOffsiteAttemptRefusesOutOfOrderAndAliasedAssets(t *testing.T) {
	archived, backup := actualBudgetOffsiteFixture()
	observation := actualBudgetOffsiteObservation{Archived: archived, Backup: backup}
	digest, err := keeperTemplateSHA(observation)
	if err != nil {
		t.Fatal(err)
	}
	empty := actualBudgetOffsiteAttempt{
		Run: "12345678901", Source: strings.Repeat("a", 40), Confirmation: digest, Executor: "maintenance-executor",
		HelperDigest: strings.Repeat("b", 64), Observation: observation, Assets: []benchmarkResource{},
	}
	if _, err := empty.payload(); err != nil {
		t.Fatal(err)
	}
	invalid := empty
	invalid.Pending = "restore"
	if _, err := invalid.payload(); err == nil {
		t.Fatal("journal allowed restore creation before admission and storage controls")
	}
	planned, err := empty.expectedAssets()
	if err != nil {
		t.Fatal(err)
	}
	policy := benchmarkResource{Name: text(planned[0].desired, "metadata", "name"), UID: actualBudgetReplayFixtureUID}
	installed := empty
	installed.Assets = []benchmarkResource{policy}
	installed.Pending = "binding"
	if _, err := installed.payload(); err != nil {
		t.Fatal(err)
	}
	aliased := installed
	aliased.Pending = ""
	aliased.Assets = []benchmarkResource{policy, policy}
	if _, err := aliased.payload(); err == nil {
		t.Fatal("journal accepted an admission binding carrying the policy UID")
	}
	replaced := installed
	replaced.Observation.Archived.Pod.UID = "ffffffff-ffff-4fff-8fff-ffffffffffff"
	if _, err := replaced.payload(); err == nil {
		t.Fatal("journal accepted a changed source under the previous confirmation")
	}
}
