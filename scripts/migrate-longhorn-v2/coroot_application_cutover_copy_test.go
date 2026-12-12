package main

import "testing"

func TestCorootApplicationCopyGateRequiresExactOwnedState(t *testing.T) {
	record := corootApplicationCutoverPlanFixture(t)
	record.CopyGate = benchmarkResource{Name: corootApplicationCopyGatePrefix + record.Run,
		Namespace: corootApplicationNamespace, UID: rustFSFixtureUID(132)}
	permit := record.Run + ":" + record.Source
	for _, trial := range []struct {
		name   string
		change func(object)
		want   bool
	}{
		{name: "own gate", change: func(object) {}, want: true},
		{name: "replaced gate", change: func(gate object) { valueObject(gate, "metadata")["uid"] = rustFSFixtureUID(133) }},
		{name: "foreign approval", change: func(gate object) { valueObject(gate, "data")["state"] = permit }},
		{name: "foreign owner", change: func(gate object) {
			valueObject(gate, "metadata", "annotations")[corootApplicationCopyOwner] = "unowned"
		}},
		{name: "extra state", change: func(gate object) { valueObject(gate, "data")["unexpected"] = "value" }},
	} {
		t.Run(trial.name, func(t *testing.T) {
			gate := corootApplicationCopyGate(record.Run, record.Source)
			metadata := valueObject(gate, "metadata")
			metadata["uid"], metadata["resourceVersion"] = record.CopyGate.UID, "10"
			trial.change(gate)
			if got := corootApplicationCopyGateMatches(gate, record, "hold"); got != trial.want {
				t.Fatalf("gate accepted=%v, want %v", got, trial.want)
			}
		})
	}
}
