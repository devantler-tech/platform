package main

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/iam/types"
)

const (
	issuingKey = "issuing"
	stagedKey  = "staged"
	probedKey  = "probed"

	candidateSaveLimit = 30 * time.Second
)

type relayCandidate struct {
	Phase       string           `json:"phase"`
	Region      string           `json:"region"`
	User        string           `json:"iamUser"`
	Predecessor string           `json:"predecessor"`
	Username    string           `json:"username,omitempty"`
	Password    string           `json:"password,omitempty"`
	SMTP        smtpProbeReceipt `json:"smtp,omitzero"`
}

func (c relayCandidate) matches(user, region, predecessor string) bool {
	validPhase := (c.Phase == stagedKey && c.SMTP == (smtpProbeReceipt{})) ||
		(c.Phase == probedKey && c.SMTP.valid(c.SMTP.Sender))
	return validPhase && c.User == user && c.Region == region &&
		c.Predecessor == predecessor && c.Username != "" && c.Username != predecessor && c.Password != ""
}

type relayCandidateJournal interface {
	read(context.Context) (relayCandidate, uint64, error)
	write(context.Context, uint64, relayCandidate) (uint64, error)
}

type relayKeyIssuer interface {
	relayKeyLister
	CreateAccessKey(context.Context, *iam.CreateAccessKeyInput, ...func(*iam.Options)) (*iam.CreateAccessKeyOutput, error)
}

func runStagedRotation(ctx context.Context, config relayConfig, client *http.Client, getenv func(string) string, mode string) (string, error) {
	predecessor, err := config.currentKeyID()
	if err != nil {
		return "", err
	}
	keys, journal, err := rotationClients(ctx, config, client, getenv)
	if err != nil {
		return "", err
	}
	if mode == "probe" {
		if err := probe(ctx, keys, journal, config, predecessor, getenv("SES_RELAY_PROBE_SENDER"), sendProbe); err != nil {
			return "", err
		}
		return "The staged credential has an SES SMTP acceptance receipt.", nil
	}
	if err := stage(ctx, keys, journal, config.iamUser, config.region, predecessor); err != nil {
		return "", err
	}
	return "The replacement is staged and both relay keys are active.", nil
}

func rotationClients(ctx context.Context, config relayConfig, client *http.Client, getenv func(string) string) (*iam.Client, *baoJournal, error) {
	baoTokenFile := getenv("BAO_K8S_TOKEN_FILE")
	if !sesRegion.MatchString(config.region) || config.iamUser == "" || config.tokenFile == "" {
		return nil, nil, errors.New("relay rotation requires a supported region, IAM user and projected AWS token")
	}
	if baoTokenFile == "" || baoTokenFile == config.tokenFile {
		return nil, nil, errors.New("relay rotation requires a separate OpenBao token projection")
	}
	journal, err := openJournal(ctx, client, getenv("BAO_ADDR"), getenv("BAO_ROLE"), baoTokenFile)
	if err != nil {
		return nil, nil, err
	}
	keys, err := verifiedIAM(ctx, config, client)
	if err != nil {
		return nil, nil, err
	}
	return keys, journal, nil
}

func stage(ctx context.Context, keys relayKeyIssuer, journal relayCandidateJournal, user, region, predecessor string) error {
	candidate, version, err := journal.read(ctx)
	if err != nil {
		return err
	}
	if version > 0 {
		if !candidate.matches(user, region, predecessor) {
			return errors.New("relay issuance is incomplete or bound to other input; reconciliation is required")
		}
		return verifyOverlap(ctx, keys, candidate)
	}

	if err := verifyFreeSlot(ctx, keys, user, predecessor); err != nil {
		return err
	}
	candidate = relayCandidate{Phase: issuingKey, Region: region, User: user, Predecessor: predecessor}
	version, err = journal.write(ctx, 0, candidate)
	if err != nil {
		return err
	}
	created, err := keys.CreateAccessKey(ctx, &iam.CreateAccessKeyInput{UserName: aws.String(user)}, func(options *iam.Options) {
		// The API has no idempotency token and returns the secret only once.
		options.Retryer = aws.NopRetryer{}
	})
	if err != nil || created.AccessKey == nil {
		return errors.New("relay issuance could not be confirmed; the rotation journal requires reconciliation")
	}
	key := created.AccessKey
	replacement := aws.ToString(key.AccessKeyId)
	secret := aws.ToString(key.SecretAccessKey)
	if aws.ToString(key.UserName) != user || replacement == "" || replacement == predecessor ||
		key.Status != types.StatusTypeActive || secret == "" {
		return errors.New("relay issuance returned unexpected key metadata; the rotation journal requires reconciliation")
	}
	intent := candidate
	candidate.Phase = stagedKey
	candidate.Username = replacement
	candidate.Password = smtpPassword(secret, region)
	// AWS returns the secret once. Save it before readback, with its own time
	// limit, so slow earlier calls or an interrupted run cannot lose it.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), candidateSaveLimit)
	defer cancel()
	if err := recordCandidate(saveCtx, journal, version, intent, candidate); err != nil {
		return err
	}
	return verifyOverlap(ctx, keys, candidate)
}

func recordCandidate(ctx context.Context, journal relayCandidateJournal, version uint64, intent, candidate relayCandidate) error {
	if _, err := journal.write(ctx, version, candidate); err == nil {
		return nil
	}
	// Resolve a lost response by reading the same record; a confirmed intent
	// also permits retrying the same CAS write while the value is still in memory.
	stored, currentVersion, err := journal.read(ctx)
	if err == nil {
		if currentVersion == version+1 && stored == candidate {
			return nil
		}
		if currentVersion == version && stored == intent {
			if _, err := journal.write(ctx, version, candidate); err == nil {
				return nil
			}
		}
	}
	return errors.New("relay staging could not confirm the candidate was saved; reconciliation is required")
}

func verifyOverlap(ctx context.Context, keys relayKeyLister, candidate relayCandidate) error {
	inventory, err := keyInventory(ctx, keys, candidate.User)
	if err != nil {
		return err
	}
	if inventory.IsTruncated || len(inventory.AccessKeyMetadata) != maxUserKeys {
		return errors.New("relay staging could not verify both keys in a complete inventory")
	}
	var prior, replacement bool
	for _, key := range inventory.AccessKeyMetadata {
		prior = prior || activeKey(key, candidate.User, candidate.Predecessor)
		replacement = replacement || activeKey(key, candidate.User, candidate.Username)
	}
	if !prior || !replacement {
		return errors.New("relay staging could not verify both expected keys are active")
	}
	return nil
}
