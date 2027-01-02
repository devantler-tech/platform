package main

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/iam/types"
)

const (
	candidateRegion   = "eu-central-1"
	candidateUsername = "candidate-key-fixture"
	candidatePassword = "BH1thZ04Zgbbh2r3mqx/kjRZ0XuGzCgeUlLamUqq0HG6"
)

type memoryJournal struct {
	mu             sync.Mutex
	value          relayCandidate
	version        uint64
	dropFirstWrite bool
	loseFirstReply bool
}

func (j *memoryJournal) read(ctx context.Context) (relayCandidate, uint64, error) {
	if err := ctx.Err(); err != nil {
		return relayCandidate{}, 0, err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.value, j.version, nil
}

func (j *memoryJournal) write(ctx context.Context, cas uint64, value relayCandidate) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.version != cas {
		return 0, errors.New("fixture version mismatch")
	}
	if value.Phase == stagedKey && j.dropFirstWrite {
		j.dropFirstWrite = false
		return 0, errors.New("fixture write not stored")
	}
	j.value = value
	j.version++
	if value.Phase == stagedKey && j.loseFirstReply {
		j.loseFirstReply = false
		return 0, errors.New("fixture write response lost")
	}
	return j.version, nil
}

type fixtureIssuer struct {
	t                 *testing.T
	journal           *memoryJournal
	mu                sync.Mutex
	creations         int
	loseCreateReply   bool
	failFirstReadback bool
	beforeFirstCreate func()
	afterCreate       func()
}

func (f *fixtureIssuer) ListAccessKeys(ctx context.Context, input *iam.ListAccessKeysInput, _ ...func(*iam.Options)) (*iam.ListAccessKeysOutput, error) {
	f.mu.Lock()
	created := f.creations
	unavailable := f.failFirstReadback && created > 0
	if unavailable {
		f.failFirstReadback = false
	}
	f.mu.Unlock()
	if aws.ToString(input.UserName) != fixtureUser || aws.ToInt32(input.MaxItems) != maxUserKeys {
		f.t.Error("inventory targeted an unexpected account or capacity")
	}
	if unavailable {
		return nil, errors.New("fixture inventory unavailable")
	}
	keys := []types.AccessKeyMetadata{fixtureActiveKey(fixtureKey)}
	if created > 0 {
		keys = append(keys, fixtureActiveKey(candidateUsername))
	} else if f.beforeFirstCreate != nil {
		f.beforeFirstCreate()
	}
	return &iam.ListAccessKeysOutput{AccessKeyMetadata: keys}, nil
}

func (f *fixtureIssuer) CreateAccessKey(ctx context.Context, input *iam.CreateAccessKeyInput, options ...func(*iam.Options)) (*iam.CreateAccessKeyOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creations++
	record, version, err := f.journal.read(ctx)
	var configured iam.Options
	for _, update := range options {
		update(&configured)
	}
	if err != nil || version != 1 || record.Phase != issuingKey || record.Predecessor != fixtureKey ||
		record.Username != "" || record.Password != "" || aws.ToString(input.UserName) != fixtureUser ||
		configured.Retryer == nil || configured.Retryer.MaxAttempts() != 1 {
		f.t.Error("issuance did not use an exclusive recorded intent and a single attempt")
	}
	if f.afterCreate != nil {
		f.afterCreate()
	}
	if f.loseCreateReply {
		return nil, errors.New("fixture lost one-time AWS response")
	}
	return &iam.CreateAccessKeyOutput{AccessKey: &types.AccessKey{
		UserName: aws.String(fixtureUser), AccessKeyId: aws.String(candidateUsername),
		SecretAccessKey: aws.String("fixture-iam-secret"), Status: types.StatusTypeActive,
	}}, nil
}

func fixtureActiveKey(id string) types.AccessKeyMetadata {
	return types.AccessKeyMetadata{UserName: aws.String(fixtureUser), AccessKeyId: aws.String(id), Status: types.StatusTypeActive}
}

func TestStageResumesWithoutCreatingAnotherKey(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name                               string
		dropWrite, loseWrite, failReadback bool
		loseIssuance, wantFirst, wantRetry bool
	}{
		{name: "normal staging and replay"},
		{name: "response lost after candidate write", loseWrite: true},
		{name: "candidate write not committed", dropWrite: true},
		{name: "AWS readback temporarily unavailable", failReadback: true, wantFirst: true},
		{name: "one-time AWS response lost", loseIssuance: true, wantFirst: true, wantRetry: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			journal := &memoryJournal{dropFirstWrite: test.dropWrite, loseFirstReply: test.loseWrite}
			issuer := &fixtureIssuer{t: t, journal: journal, loseCreateReply: test.loseIssuance, failFirstReadback: test.failReadback}
			first := stage(t.Context(), issuer, journal, fixtureUser, candidateRegion, fixtureKey)
			replay := stage(t.Context(), issuer, journal, fixtureUser, candidateRegion, fixtureKey)
			if (first != nil) != test.wantFirst || (replay != nil) != test.wantRetry || issuer.creations != 1 {
				t.Fatal("staging did not handle retry with exactly one issuance")
			}
			record, version, err := journal.read(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if test.loseIssuance {
				if version != 1 || record.Phase != issuingKey || record.Username != "" || record.Password != "" {
					t.Fatal("ambiguous issuance did not preserve the incomplete intent")
				}
				return
			}
			if version != 2 || record.Phase != stagedKey || record.Username != candidateUsername ||
				record.Password != candidatePassword || record.Predecessor != fixtureKey {
				t.Fatal("the complete regional candidate was not stored exactly once")
			}
		})
	}
}

func TestConcurrentStageHasOneIssuer(t *testing.T) {
	t.Parallel()

	journal := &memoryJournal{}
	var inventoryBarrier sync.WaitGroup
	inventoryBarrier.Add(2)
	issuer := &fixtureIssuer{t: t, journal: journal, beforeFirstCreate: func() {
		inventoryBarrier.Done()
		inventoryBarrier.Wait()
	}}
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- stage(t.Context(), issuer, journal, fixtureUser, candidateRegion, fixtureKey) }()
	}
	first, second := <-results, <-results
	if (first == nil) == (second == nil) || issuer.creations != 1 {
		t.Fatal("concurrent staging did not admit exactly one issuer")
	}
	if err := stage(t.Context(), issuer, journal, fixtureUser, candidateRegion, "other-current"); err == nil {
		t.Fatal("another predecessor was allowed to reuse the existing candidate")
	}
}

func TestStageSavesTheOneTimeSecretWhenTheRunIsInterrupted(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	journal := &memoryJournal{}
	issuer := &fixtureIssuer{t: t, journal: journal, afterCreate: cancel}
	// The result of the interrupted run does not matter; the saved record does.
	_ = stage(ctx, issuer, journal, fixtureUser, candidateRegion, fixtureKey)

	record, _, err := journal.read(t.Context())
	if err != nil || record.Phase != stagedKey || record.Password != candidatePassword {
		t.Fatal("an interrupted run lost the one-time secret")
	}
	if err := stage(t.Context(), issuer, journal, fixtureUser, candidateRegion, fixtureKey); err != nil || issuer.creations != 1 {
		t.Fatal("staging did not resume from the saved record")
	}
}
