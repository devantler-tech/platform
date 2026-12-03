package main

import (
	"context"
	"reflect"
	"time"
)

// The protected caller supplies the verified image and independently
// registered journal scope. Credential files remain in the job's projection.
type pairedReplayLaunch struct {
	Binding        pairedRestoreBinding `json:"binding"`
	Image          string               `json:"image"`
	JournalAccount string               `json:"journalAccount"`
	JournalScope   string               `json:"journalScopeSha256"`
	Inputs         pairedReplayInputs   `json:"inputs"`
}

type pairedReplayResult struct {
	Job     pairedRestoreRevision `json:"job"`
	Receipt string                `json:"receipt"`
}

type pairedFixtureReplayLaunch struct {
	Replay         pairedReplayLaunch `json:"replay"`
	ProbePolicyUID string             `json:"probePolicyUid"`
}

func (k client) runPairedReplay(run string, launch pairedReplayLaunch) (pairedReplayResult, error) {
	return k.launchPairedReplay(run, launch, nil)
}

func (k client) runPairedFixtureReplay(run string, input pairedFixtureReplayLaunch) (pairedReplayResult, error) {
	binding := input.Replay.Binding
	if !distinctPairedResourceUIDs(binding.NamespaceUID, binding.Policy.UID, input.Replay.Inputs.UID, input.ProbePolicyUID) {
		return pairedReplayResult{}, refusal{"fixture-replay-probe-binding"}
	}
	probePolicy := pairedFixtureEntryProbePlan(run)[1]
	probePolicy["metadata"].(object)["uid"] = input.ProbePolicyUID
	return k.launchPairedReplay(run, input.Replay, probePolicy)
}

func (k client) launchPairedReplay(run string, launch pairedReplayLaunch, probePolicy object) (pairedReplayResult, error) {
	if !digits.MatchString(run) || run != launch.Binding.Run || !pairedReplayImage.MatchString(launch.Image) ||
		!pairedReplaySHA256.MatchString(launch.JournalScope) || !pairedReplaySHA256.MatchString(launch.Binding.PolicySHA256) {
		return pairedReplayResult{}, errRefused
	}
	network, err := pairedReplayNetworkPlan(run, launch.JournalAccount)
	if err != nil || !k.matchesPairedRestoreBinding(launch.Binding) || !k.matchesPairedReplayJournal(launch) {
		return pairedReplayResult{}, errRefused
	}
	fixtureHeld := func(k client, replayPolicies []object) bool {
		return probePolicy == nil || k.matchesPairedFixtureHeldNetwork(launch.Binding, append([]object{probePolicy}, replayPolicies...)...)
	}
	if !fixtureHeld(k, nil) {
		return pairedReplayResult{}, refusal{"fixture-replay-hold-before-network"}
	}
	namespace := pairedRestoreNamespace + run
	policies := network["items"].([]object)
	for _, expected := range policies {
		policy, err := k.create(expected)
		if err != nil || !matchesPairedResource(policy, "cilium.io/v2", "CiliumNetworkPolicy", run, namespace, str(expected, "metadata", "name")) ||
			!reflect.DeepEqual(policy["spec"], expected["spec"]) {
			return pairedReplayResult{}, errRefused
		}
	}
	job, err := pairedReplayJobPlan(run, launch.Image)
	if err != nil || !k.matchesPairedRestoreBinding(launch.Binding) || !k.matchesPairedReplayInputs(launch.Binding, launch.Inputs) {
		return pairedReplayResult{}, errRefused
	}
	holdDuringReplay := func(k client) bool { return fixtureHeld(k, policies) }
	if !holdDuringReplay(k) {
		return pairedReplayResult{}, refusal{"fixture-replay-hold-before-job"}
	}
	created, err := k.create(job)
	proof := pairedReplayProof{
		Binding: launch.Binding, Image: launch.Image, JournalScope: launch.JournalScope, Inputs: launch.Inputs,
		Job: pairedRestoreRevision{UID: str(created, "metadata", "uid"), Generation: 1},
	}
	if err != nil || !proof.valid(run) || !pairedReplayJobMatches(created, run, namespace, proof) {
		return pairedReplayResult{}, errRefused
	}
	if err := k.waitForPairedReplay(run, namespace, proof, holdDuringReplay); err != nil {
		return pairedReplayResult{}, err
	}
	receipt, err := k.verifyPairedReplay(run, proof)
	if err != nil {
		return pairedReplayResult{}, err
	}
	if !holdDuringReplay(k) {
		return pairedReplayResult{}, refusal{"fixture-replay-hold-after-receipt"}
	}
	return pairedReplayResult{Job: proof.Job, Receipt: receipt}, nil
}

func (k client) waitForPairedReplay(run, namespace string, proof pairedReplayProof, held func(client) bool) error {
	wait, cancel := context.WithTimeout(k.ctx, 10*time.Minute)
	defer cancel()
	k.ctx = wait
	for wait.Err() == nil {
		job, err := k.get(namespace, "jobs.batch", pairedReplayJobName)
		if err != nil || !pairedReplayJobMatches(job, run, namespace, proof) || ready(job, "Failed") ||
			number(job, "status", "failed") != 0 || k.ctx.Err() != nil || !k.matchesPairedReplayInputs(proof.Binding, proof.Inputs) {
			return errRefused
		}
		if !held(k) {
			return refusal{"fixture-replay-hold-during-job"}
		}
		if ready(job, "Complete") {
			return nil
		}
		if err := k.pause(); err != nil {
			return err
		}
	}
	return errRefused
}
