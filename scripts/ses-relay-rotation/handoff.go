package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"net/http"
)

const (
	promoting = "promoting"
	promoted  = "promoted"
	reverting = "reverting"
	reverted  = "reverted"
)

type relayPair struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (p relayPair) complete() bool { return p.Username != "" && p.Password != "" }

func (p relayPair) passwordDigest() string {
	digest := sha256.Sum256([]byte(p.Password))
	return hex.EncodeToString(digest[:])
}

type relayVersion struct {
	pair    relayPair
	version uint64
}

type relayHandoff struct {
	Phase            string    `json:"phase"`
	User             string    `json:"iamUser"`
	Region           string    `json:"region"`
	CandidateVersion uint64    `json:"candidateVersion"`
	PreviousVersion  uint64    `json:"previousVersion"`
	Previous         relayPair `json:"previous"`
	NextUsername     string    `json:"nextUsername"`
	NextDigest       string    `json:"nextDigest"`
}

func (h relayHandoff) boundTo(config relayConfig) bool {
	return h.User == config.iamUser && h.Region == config.region && h.CandidateVersion > 0 &&
		h.PreviousVersion > 0 && h.PreviousVersion <= math.MaxUint64-2 && h.Previous.complete() &&
		h.NextUsername != "" && h.NextUsername != h.Previous.Username
}

func (h relayHandoff) showsReplacement(active relayVersion) bool {
	return active.version == h.PreviousVersion+1 && active.pair.complete() &&
		active.pair.Username == h.NextUsername && active.pair.passwordDigest() == h.NextDigest
}

type relayHandoffJournal interface {
	read(context.Context) (relayCandidate, uint64, error)
	readActive(context.Context) (relayPair, uint64, error)
	writeActive(context.Context, uint64, relayPair) error
	readHandoff(context.Context) (relayHandoff, uint64, error)
	writeHandoff(context.Context, uint64, relayHandoff) (uint64, error)
}

func runRelayHandoff(ctx context.Context, config relayConfig, client *http.Client, getenv func(string) string, mode string) (string, error) {
	keys, journal, err := rotationClients(ctx, config, client, getenv)
	if err != nil {
		return "", err
	}
	if mode == "rollback" {
		if err := rollbackPair(ctx, keys, journal, config); err != nil {
			return "", err
		}
		return "The prior relay pair is restored in OpenBao.", nil
	}
	if err := promoteCandidate(ctx, keys, journal, config, getenv("SES_RELAY_PROBE_SENDER")); err != nil {
		return "", err
	}
	return "The verified replacement pair is active in OpenBao. Verify the serving relay before retiring the prior key.", nil
}

func promoteCandidate(ctx context.Context, keys relayKeyLister, journal relayHandoffJournal, config relayConfig, sender string) error {
	candidate, candidateVersion, err := journal.read(ctx)
	if err != nil {
		return err
	}
	if candidateVersion == 0 || !candidate.matches(config.iamUser, config.region, candidate.Predecessor) ||
		candidate.Predecessor == "" || candidate.Phase != probedKey || !candidate.SMTP.valid(sender) {
		return errors.New("no verified SES candidate matches the configured relay")
	}
	next := relayPair{Username: candidate.Username, Password: candidate.Password}
	handoff, journalVersion, err := journal.readHandoff(ctx)
	if err != nil {
		return err
	}
	activePair, activeVersion, err := journal.readActive(ctx)
	if err != nil {
		return err
	}
	active := relayVersion{activePair, activeVersion}
	if journalVersion == 0 {
		handoff = relayHandoff{
			Phase: promoting, User: config.iamUser, Region: config.region, CandidateVersion: candidateVersion,
			PreviousVersion: active.version, Previous: active.pair, NextUsername: next.Username, NextDigest: next.passwordDigest(),
		}
	}
	if !handoff.boundTo(config) || handoff.CandidateVersion != candidateVersion ||
		handoff.Previous.Username != candidate.Predecessor || handoff.NextUsername != next.Username ||
		handoff.NextDigest != next.passwordDigest() {
		return errors.New("the relay handoff is not bound to this verified candidate and active predecessor")
	}
	previous := relayVersion{handoff.Previous, handoff.PreviousVersion}
	replacement := relayVersion{next, handoff.PreviousVersion + 1}
	if handoff.Phase == promoted && active == replacement {
		return nil
	}
	if handoff.Phase != promoting || (active != previous && active != replacement) {
		return errors.New("the relay handoff cannot promote the observed active revision")
	}
	if err := verifyOverlap(ctx, keys, candidate); err != nil {
		return err
	}
	if journalVersion == 0 {
		journalVersion, err = journal.writeHandoff(ctx, 0, handoff)
		if err != nil {
			return err
		}
	}
	if err := writeOrConfirm(ctx, journal, active, replacement); err != nil {
		return err
	}
	handoff.Phase = promoted
	_, err = journal.writeHandoff(ctx, journalVersion, handoff)
	return err
}

func rollbackPair(ctx context.Context, keys relayKeyLister, journal relayHandoffJournal, config relayConfig) error {
	handoff, journalVersion, err := journal.readHandoff(ctx)
	if err != nil {
		return err
	}
	if journalVersion == 0 || !handoff.boundTo(config) {
		return errors.New("no relay handoff matches this rollback")
	}
	activePair, activeVersion, err := journal.readActive(ctx)
	if err != nil {
		return err
	}
	active := relayVersion{activePair, activeVersion}
	restored := relayVersion{handoff.Previous, handoff.PreviousVersion + 2}
	if handoff.Phase == reverted && active == restored {
		return nil
	}
	if !handoff.showsReplacement(active) && (handoff.Phase != reverting || active != restored) {
		return errors.New("the relay handoff cannot roll back the observed active revision")
	}
	if err := verifyPredecessor(ctx, keys, handoff); err != nil {
		return err
	}
	switch handoff.Phase {
	case promoting, promoted:
		// If promotion's final receipt was lost, the exact active replacement
		// above still proves that its compare-and-set write finished.
		handoff.Phase = reverting
		journalVersion, err = journal.writeHandoff(ctx, journalVersion, handoff)
		if err != nil {
			return err
		}
	case reverting:
		// Continue the already recorded rollback.
	default:
		return errors.New("the relay handoff has no rollback in progress")
	}
	if err := writeOrConfirm(ctx, journal, active, restored); err != nil {
		return err
	}
	handoff.Phase = reverted
	_, err = journal.writeHandoff(ctx, journalVersion, handoff)
	return err
}

func verifyPredecessor(ctx context.Context, keys relayKeyLister, handoff relayHandoff) error {
	inventory, err := keyInventory(ctx, keys, handoff.User)
	if err != nil {
		return err
	}
	if !inventory.IsTruncated {
		for _, key := range inventory.AccessKeyMetadata {
			if activeKey(key, handoff.User, handoff.Previous.Username) {
				return nil
			}
		}
	}
	return errors.New("the prior relay key could not be verified active for rollback")
}

func writeOrConfirm(ctx context.Context, journal relayHandoffJournal, active, desired relayVersion) error {
	if active == desired {
		return nil
	}
	if err := journal.writeActive(ctx, active.version, desired.pair); err == nil {
		return nil
	}
	pair, version, err := journal.readActive(ctx)
	if err == nil && (relayVersion{pair, version}) == desired {
		return nil
	}
	return errors.New("the active relay record changed or its compare-and-set write could not be confirmed")
}
