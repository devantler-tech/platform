package main

import "testing"

func TestClickHouseCopyIsolationReceiptsSurviveLaterPolicyRevisions(t *testing.T) {
	first := recoveryCiliumDatapath{
		Agent: recoveryCiliumAgent{PodUID: "original-agent"},
		Endpoint: recoveryCiliumEndpoint{
			PodUID: "copy-pod", CEPUID: "copy-endpoint", PolicyRevision: 10,
		},
		PolicyUID: "copy-policy", PolicyGeneration: 1, PolicyRevision: 12,
	}
	receipt, err := sealCorootClickHouseIsolation(first)
	if err != nil || !receipt.matches(first) {
		t.Fatalf("the initial datapath must be readable from its receipt: %v", err)
	}
	current := first
	current.PolicyRevision++
	current.Endpoint.PolicyRevision++
	if !receipt.matches(current) {
		t.Fatal("later policy revisions may describe the same realized isolation")
	}
	for _, trial := range []struct {
		name string
		edit func(*recoveryCiliumDatapath)
	}{
		{"agent restart", func(p *recoveryCiliumDatapath) { p.Agent.Restarts++ }},
		{"new endpoint", func(p *recoveryCiliumDatapath) { p.Endpoint.CEPUID = "other" }},
		{"new policy generation", func(p *recoveryCiliumDatapath) { p.PolicyGeneration++ }},
		{"older policy", func(p *recoveryCiliumDatapath) { p.PolicyRevision = first.PolicyRevision - 1 }},
		{"older endpoint revision", func(p *recoveryCiliumDatapath) { p.Endpoint.PolicyRevision = first.Endpoint.PolicyRevision - 1 }},
	} {
		t.Run(trial.name, func(t *testing.T) {
			changed := current
			trial.edit(&changed)
			if receipt.matches(changed) {
				t.Fatal("a changed or older datapath must require a new verified copy")
			}
		})
	}
}
