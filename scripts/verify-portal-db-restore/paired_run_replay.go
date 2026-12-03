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
}

type pairedReplayResult struct {
	Job     pairedRestoreRevision `json:"job"`
	Receipt string                `json:"receipt"`
}

func (k client) runPairedReplay(run string, launch pairedReplayLaunch) (pairedReplayResult, error) {
	if !digits.MatchString(run) || run != launch.Binding.Run || !pairedReplayImage.MatchString(launch.Image) ||
		!pairedReplaySHA256.MatchString(launch.JournalScope) || !pairedReplaySHA256.MatchString(launch.Binding.PolicySHA256) {
		return pairedReplayResult{}, errRefused
	}
	network, err := pairedReplayNetworkPlan(run, launch.JournalAccount)
	if err != nil || !k.matchesPairedRestoreBinding(launch.Binding) {
		return pairedReplayResult{}, errRefused
	}
	namespace := pairedRestoreNamespace + run
	for _, expected := range network["items"].([]object) {
		policy, err := k.create(expected)
		if err != nil || !matchesPairedResource(policy, "cilium.io/v2", "CiliumNetworkPolicy", run, namespace, str(expected, "metadata", "name")) ||
			!reflect.DeepEqual(policy["spec"], expected["spec"]) {
			return pairedReplayResult{}, errRefused
		}
	}
	job, err := pairedReplayJobPlan(run, launch.Image)
	if err != nil || !k.matchesPairedRestoreBinding(launch.Binding) {
		return pairedReplayResult{}, errRefused
	}
	created, err := k.create(job)
	proof := pairedReplayProof{
		Binding: launch.Binding, Image: launch.Image, JournalScope: launch.JournalScope,
		Job: pairedRestoreRevision{UID: str(created, "metadata", "uid"), Generation: 1},
	}
	if err != nil || !proof.valid(run) || !pairedReplayJobMatches(created, run, namespace, proof) {
		return pairedReplayResult{}, errRefused
	}
	if err := k.waitForPairedReplay(run, namespace, proof); err != nil {
		return pairedReplayResult{}, err
	}
	receipt, err := k.verifyPairedReplay(run, proof)
	if err != nil {
		return pairedReplayResult{}, err
	}
	return pairedReplayResult{Job: proof.Job, Receipt: receipt}, nil
}

func (k client) waitForPairedReplay(run, namespace string, proof pairedReplayProof) error {
	wait, cancel := context.WithTimeout(k.ctx, 10*time.Minute)
	defer cancel()
	k.ctx = wait
	for wait.Err() == nil {
		job, err := k.get(namespace, "jobs.batch", pairedReplayJobName)
		if err != nil || !pairedReplayJobMatches(job, run, namespace, proof) || ready(job, "Failed") ||
			number(job, "status", "failed") != 0 || k.ctx.Err() != nil {
			return errRefused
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
