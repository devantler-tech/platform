package main

import "os"

type pairedFixtureReplaySequenceInput struct {
	Entry          pairedFixtureHeldEntryInput `json:"entry"`
	Guard          pairedFixtureGuardStart     `json:"guard"`
	ProbePolicyUID string                      `json:"probePolicyUid"`
	JournalScope   string                      `json:"journalScopeSha256"`
}

// Rehearse on the restored pair and pass its verified receipt directly to the
// sign-in probe. An operator never supplies a replacement post-replay result.
func (k client) rehearsePairedFixtureRemoval(run, source, arch string, input pairedFixtureReplaySequenceInput,
	archives, runner *os.Root, program []byte,
) (pairedFixtureSignInVerification, error) {
	verified, err := k.replayPairedFixtureRemoval(run, input, archives, runner)
	if err != nil {
		return pairedFixtureSignInVerification{}, err
	}
	return k.verifyRestoredFixtureSignIn(run, source, arch, verified, archives, program)
}

func (k client) replayPairedFixtureRemoval(run string, input pairedFixtureReplaySequenceInput, archives, runner *os.Root) (pairedFixturePostReplayEntryInput, error) {
	imported := input.Entry.Import
	binding := imported.Binding
	if !input.Entry.bound(run) || input.Guard.Binding != binding || input.Guard.Route != imported.Guard ||
		!pairedReplaySHA256.MatchString(input.JournalScope) ||
		!distinctPairedResourceUIDs(binding.NamespaceUID, binding.Policy.UID, input.ProbePolicyUID) {
		return pairedFixturePostReplayEntryInput{}, refusal{"fixture-replay-sequence-binding"}
	}
	probePolicy := pairedFixtureEntryProbePlan(run)[1]
	probePolicy["metadata"].(object)["uid"] = input.ProbePolicyUID
	if !k.matchesPairedFixtureHeldNetwork(binding, probePolicy) {
		return pairedFixturePostReplayEntryInput{}, refusal{"fixture-replay-sequence-hold"}
	}

	launch, err := k.preparePairedFixtureReplay(run, pairedFixtureReplayPrepareInput{
		Import: imported, Identity: input.Entry.Identity, Guard: input.Guard, JournalScope: input.JournalScope,
	}, archives, runner)
	if err != nil {
		return pairedFixturePostReplayEntryInput{}, err
	}
	result, err := k.runPairedFixtureReplay(run, pairedFixtureReplayLaunch{Replay: launch, ProbePolicyUID: input.ProbePolicyUID})
	if err != nil {
		return pairedFixturePostReplayEntryInput{}, err
	}
	verified := pairedFixturePostReplayEntryInput{
		Entry: input.Entry, ProbePolicyUID: input.ProbePolicyUID,
		Removal: pairedFixtureRemovalInput{
			Import: imported, Receipt: result.Receipt,
			Replay: pairedReplayProof{
				Binding: launch.Binding, Job: result.Job, Image: launch.Image,
				JournalScope: launch.JournalScope, Inputs: launch.Inputs,
			},
		},
	}
	if err := k.verifyPairedFixturePostReplayHold(run, verified, archives); err != nil {
		return pairedFixturePostReplayEntryInput{}, err
	}
	return verified, nil
}
