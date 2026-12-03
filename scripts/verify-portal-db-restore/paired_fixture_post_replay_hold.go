package main

import (
	"os"
	"strings"
)

type pairedFixturePostReplayEntryInput struct {
	Entry          pairedFixtureHeldEntryInput `json:"entry"`
	ProbePolicyUID string                      `json:"probePolicyUid"`
	Removal        pairedFixtureRemovalInput   `json:"removal"`
}

func (k client) pairedFixturePostReplayPolicies(run string, input pairedFixturePostReplayEntryInput) ([]object, error) {
	proof := input.Removal.Replay
	binding := proof.Binding
	if !input.Entry.bound(run) || !proof.valid(run) || !pairedReplaySHA256.MatchString(input.Removal.Receipt) || input.Entry.Import != input.Removal.Import ||
		input.Entry.Import.Binding != binding || input.Entry.Import.Source.Image != proof.Image ||
		!distinctPairedResourceUIDs(binding.NamespaceUID, binding.Policy.UID, proof.Inputs.UID, proof.Job.UID, input.ProbePolicyUID) {
		return nil, refusal{"fixture-post-replay-hold-binding"}
	}
	secret := k.pairedReplayInputSecret(binding, proof.Inputs)
	var journal fixtureReplayJournal
	if secret == nil || !readPairedRestoreInput(strings.NewReader(decodedFixtureSecret(secret, "journal.json")), &journal) ||
		!journal.matchesScope(run, proof.JournalScope) {
		return nil, refusal{"fixture-post-replay-hold-journal"}
	}
	replay, err := pairedReplayNetworkPlan(run, journal.Account)
	if err != nil {
		return nil, err
	}
	original := pairedFixtureEntryProbePlan(run)
	return append([]object{original[1]}, replay["items"].([]object)...), nil
}

func (k client) verifyPairedFixturePostReplayHold(run string, input pairedFixturePostReplayEntryInput, archives *os.Root) error {
	policies, err := k.pairedFixturePostReplayPolicies(run, input)
	if err != nil {
		return err
	}
	if err := k.verifyPairedFixtureRemoval(run, input.Removal, archives); err != nil {
		return err
	}
	targets, err := k.fixtureEntryTargets(input.Entry)
	if err != nil {
		return err
	}
	plan := pairedFixtureEntryProbePlan(run)[0]
	plan["metadata"].(object)["name"] = "fixture-post-replay-entry-probe"
	if err := k.probePairedFixtureEntryListeners(input.Entry, targets, plan, input.ProbePolicyUID, policies); err != nil {
		return err
	}
	receipt, err := k.verifyPairedReplay(run, input.Removal.Replay)
	if err != nil || receipt != input.Removal.Receipt {
		return refusal{"fixture-post-replay-hold-receipt"}
	}
	return nil
}
