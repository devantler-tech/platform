package main

import (
	"crypto/rand"
	"encoding/hex"
	"io"
	"time"
)

const (
	fixtureJournalIssuerKind        = "portal-rehearsal-journal-sessions"
	fixtureJournalIssuerMaximumTTL  = 15 * time.Minute
	fixtureJournalIssuerMinimumTime = 10 * time.Minute
)

type pairedFixtureIssuedJournalInput struct {
	Import              pairedFixtureImportReceipt  `json:"import"`
	IssuerRun           string                      `json:"issuerRun"`
	IssuerHead          string                      `json:"issuerHead"`
	AuthorizationSHA256 string                      `json:"authorizationSha256"`
	Sessions            pairedFixtureJournalSession `json:"sessions"`
}

type pairedFixtureJournalSession struct {
	Schema              int                            `json:"schemaVersion"`
	Kind                string                         `json:"kind"`
	PlatformRun         string                         `json:"platformRun"`
	PlatformHead        string                         `json:"platformHead"`
	IssuerRun           string                         `json:"issuerRun"`
	IssuerHead          string                         `json:"issuerHead"`
	AuthorizationSHA256 string                         `json:"authorizationSha256"`
	JournalScope        string                         `json:"journalScopeSha256"`
	ControlScope        string                         `json:"controlScopeSha256"`
	Account             string                         `json:"account"`
	Bucket              string                         `json:"bucket"`
	ControlBucket       string                         `json:"controlBucket"`
	Writer              pairedFixtureJournalCredential `json:"writer"`
	Reader              pairedFixtureJournalCredential `json:"reader"`
}

func readPairedFixtureIssuedJournal(input io.Reader, run, head, journal, control string, now time.Time) (
	pairedFixtureImportReceipt, pairedFixtureJournalCustody, error,
) {
	var request pairedFixtureIssuedJournalInput
	if !readBoundedPairedRestoreInput(input, &request, 32<<10) {
		return pairedFixtureImportReceipt{}, pairedFixtureJournalCustody{}, refusal{"fixture-issued-journal-input"}
	}
	s := request.Sessions
	if s.Schema != 1 || s.Kind != fixtureJournalIssuerKind ||
		!digits.MatchString(run) || s.PlatformRun != run || !commit.MatchString(head) || s.PlatformHead != head ||
		!digits.MatchString(request.IssuerRun) || s.IssuerRun != request.IssuerRun ||
		!commit.MatchString(request.IssuerHead) || s.IssuerHead != request.IssuerHead ||
		!pairedReplaySHA256.MatchString(request.AuthorizationSHA256) || s.AuthorizationSHA256 != request.AuthorizationSHA256 {
		return pairedFixtureImportReceipt{}, pairedFixtureJournalCustody{}, refusal{"fixture-issued-journal-binding"}
	}
	if !pairedReplaySHA256.MatchString(journal) || !pairedReplaySHA256.MatchString(control) || journal == control ||
		s.JournalScope != journal || s.ControlScope != control ||
		pairedPolicyDigest([]byte(s.Account+"/"+s.Bucket)) != journal ||
		pairedPolicyDigest([]byte(s.Account+"/"+s.ControlBucket)) != control {
		return pairedFixtureImportReceipt{}, pairedFixtureJournalCustody{}, refusal{"fixture-issued-journal-scope"}
	}
	// Reserve time for the writer and the protected reader before either starts.
	// The separate projections continue to check expiration at use time.
	expiry := s.Writer.ExpiresAt
	remaining := expiry.Sub(now)
	if !expiry.Equal(s.Reader.ExpiresAt) || remaining < fixtureJournalIssuerMinimumTime ||
		remaining > fixtureJournalIssuerMaximumTTL {
		return pairedFixtureImportReceipt{}, pairedFixtureJournalCustody{}, refusal{"fixture-issued-journal-expiration"}
	}
	// These keys protect this run's fictional journal entries. They are never
	// used for a live customer journal or retained in a shared Secret.
	keys := make([]byte, 64)
	if _, err := rand.Read(keys); err != nil {
		return pairedFixtureImportReceipt{}, pairedFixtureJournalCustody{}, refusal{"fixture-issued-journal-keys"}
	}
	custody := pairedFixtureJournalCustody{
		Run: run, Account: s.Account, Bucket: s.Bucket, ControlBucket: s.ControlBucket,
		Writer: s.Writer, Reader: s.Reader,
		IndexKey: hex.EncodeToString(keys[:32]), EnvelopeKey: hex.EncodeToString(keys[32:]),
	}
	if !custody.valid(run, now) {
		return pairedFixtureImportReceipt{}, pairedFixtureJournalCustody{}, refusal{"fixture-issued-journal-credentials"}
	}
	return request.Import, custody, nil
}
