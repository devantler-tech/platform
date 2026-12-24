package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/iam/types"
)

type handoffFixture struct {
	candidate        relayCandidate
	candidateVersion uint64
	handoff          relayHandoff
	handoffVersion   uint64
	active           relayVersion
	activeWrites     int
	loseActiveReply  bool
	failPhaseWrite   string
	mu               sync.Mutex
}

func newHandoffFixture() *handoffFixture {
	candidate := fixtureCandidate()
	candidate.Phase = probedKey
	candidate.SMTP = smtpProbeReceipt{Sender: fixtureProbeSender, MessageID: fixtureMessageID, AcceptedAt: time.Now().UTC()}
	return &handoffFixture{
		candidate:        candidate,
		candidateVersion: 3,
		active:           relayVersion{relayPair{Username: fixtureKey, Password: "prior-smtp-password-fixture"}, 5},
	}
}

func (f *handoffFixture) read(context.Context) (relayCandidate, uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.candidate, f.candidateVersion, nil
}

func (f *handoffFixture) readHandoff(context.Context) (relayHandoff, uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.handoff, f.handoffVersion, nil
}

func (f *handoffFixture) writeHandoff(_ context.Context, cas uint64, record relayHandoff) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cas != f.handoffVersion {
		return 0, errors.New("fixture handoff CAS rejected")
	}
	if record.Phase == f.failPhaseWrite {
		f.failPhaseWrite = ""
		return 0, errors.New("fixture could not write the final handoff phase")
	}
	f.handoffVersion++
	f.handoff = record
	return f.handoffVersion, nil
}

func (f *handoffFixture) readActive(context.Context) (relayPair, uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.active.pair, f.active.version, nil
}

func (f *handoffFixture) writeActive(_ context.Context, cas uint64, pair relayPair) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cas == 0 || f.active.version != cas {
		return errors.New("fixture active CAS rejected")
	}
	f.activeWrites++
	f.active = relayVersion{pair, cas + 1}
	if f.loseActiveReply {
		f.loseActiveReply = false
		return errors.New("fixture committed the pair but lost the response")
	}
	return nil
}

type handoffKeys struct{ inventory []types.AccessKeyMetadata }

func (h handoffKeys) ListAccessKeys(context.Context, *iam.ListAccessKeysInput, ...func(*iam.Options)) (*iam.ListAccessKeysOutput, error) {
	return &iam.ListAccessKeysOutput{AccessKeyMetadata: h.inventory}, nil
}

func bothHandoffKeys() handoffKeys {
	return handoffKeys{[]types.AccessKeyMetadata{fixtureActiveKey(fixtureKey), fixtureActiveKey(candidateUsername)}}
}

func handoffConfig() relayConfig {
	return relayConfig{iamUser: fixtureUser, region: candidateRegion}
}

func TestHandoffResumesAndRestoresTheWholePair(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name        string
		failedPhase string
		lostReply   bool
	}{
		{name: "lost active write reply", lostReply: true},
		{name: "lost final promotion receipt", failedPhase: promoted},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			journal := newHandoffFixture()
			prior := journal.active
			journal.loseActiveReply = test.lostReply
			journal.failPhaseWrite = test.failedPhase
			keys, config := bothHandoffKeys(), handoffConfig()
			if err := promoteCandidate(t.Context(), keys, journal, config, fixtureProbeSender); (err != nil) != (test.failedPhase != "") {
				t.Fatal("unexpected initial promotion result")
			}
			if err := promoteCandidate(t.Context(), keys, journal, config, fixtureProbeSender); err != nil {
				t.Fatal(err)
			}
			if journal.handoff.Phase != promoted || journal.handoff.Previous != prior.pair ||
				journal.active != (relayVersion{relayPair{candidateUsername, candidatePassword}, prior.version + 1}) || journal.activeWrites != 1 {
				t.Fatal("promotion did not keep the prior pair and install the exact candidate once")
			}
			// A lost candidate record and inactive replacement must not prevent
			// restoring the known active predecessor from the handoff receipt.
			journal.candidate = relayCandidate{}
			journal.failPhaseWrite = reverted
			journal.loseActiveReply = true
			priorOnly := handoffKeys{[]types.AccessKeyMetadata{fixtureActiveKey(fixtureKey)}}
			if err := rollbackPair(t.Context(), priorOnly, journal, config); err == nil {
				t.Fatal("the injected final rollback write was not observed")
			}
			if err := rollbackPair(t.Context(), priorOnly, journal, config); err != nil {
				t.Fatal(err)
			}
			if journal.handoff.Phase != reverted || journal.active != (relayVersion{prior.pair, prior.version + 2}) || journal.activeWrites != 2 {
				t.Fatal("rollback did not restore the preserved pair exactly once")
			}
		})
	}
}

func TestPromotionRefusesUnverifiedOrUnrelatedRecords(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		change func(*handoffFixture)
		sender string
	}{
		{"unverified candidate", func(f *handoffFixture) { f.candidate.Phase = stagedKey }, fixtureProbeSender},
		{"different sender", func(*handoffFixture) {}, "different@example.test"},
		{"missing active record", func(f *handoffFixture) { f.active = relayVersion{} }, fixtureProbeSender},
		{"unrelated predecessor", func(f *handoffFixture) { f.active.pair.Username = "unrelated-fixture" }, fixtureProbeSender},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			journal := newHandoffFixture()
			test.change(journal)
			if err := promoteCandidate(t.Context(), bothHandoffKeys(), journal, handoffConfig(), test.sender); err == nil ||
				journal.activeWrites != 0 || journal.handoffVersion != 0 {
				t.Fatal("unverified promotion changed credential state")
			}
		})
	}
}

func TestRollbackRefusesStaleActiveVersionAndRevokedPredecessor(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		drift       bool
		different   bool
		revokePrior bool
	}{
		{name: "intervening active write", drift: true},
		{name: "same version and ID with a different password", different: true},
		{name: "revoked prior key", revokePrior: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			journal := newHandoffFixture()
			keys, config := bothHandoffKeys(), handoffConfig()
			if err := promoteCandidate(t.Context(), keys, journal, config, fixtureProbeSender); err != nil {
				t.Fatal(err)
			}
			if test.drift {
				journal.active.version++
			}
			if test.different {
				journal.active.pair.Password = "different-smtp-password-fixture"
			}
			if test.revokePrior {
				keys.inventory[0].Status = types.StatusTypeInactive
			}
			if err := rollbackPair(t.Context(), keys, journal, config); err == nil ||
				journal.activeWrites != 1 || journal.handoff.Phase != promoted {
				t.Fatal("rollback overwrote an unrelated revision or accepted an inactive predecessor")
			}
		})
	}
}

func TestConcurrentPromotionWritesOneActiveVersion(t *testing.T) {
	t.Parallel()
	journal := newHandoffFixture()
	keys, config := bothHandoffKeys(), handoffConfig()
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- promoteCandidate(t.Context(), keys, journal, config, fixtureProbeSender) }()
	}
	first, second := <-results, <-results
	if (first != nil && second != nil) || journal.activeWrites != 1 ||
		journal.active.version != 6 || journal.handoff.Phase != promoted {
		t.Fatal("concurrent promotion did not converge on one active version")
	}
}

func TestRollbackCanUseCommittedPromotionWithAnUnwrittenReceipt(t *testing.T) {
	t.Parallel()
	journal := newHandoffFixture()
	journal.failPhaseWrite = promoted
	keys, config := bothHandoffKeys(), handoffConfig()
	if err := promoteCandidate(t.Context(), keys, journal, config, fixtureProbeSender); err == nil {
		t.Fatal("the injected phase-write failure was not observed")
	}
	if err := rollbackPair(t.Context(), keys, journal, config); err != nil {
		t.Fatal(err)
	}
	if journal.handoff.Phase != reverted || journal.active.pair.Username != fixtureKey || journal.activeWrites != 2 {
		t.Fatal("the committed pair could not be rolled back after loss of its final receipt")
	}
}
