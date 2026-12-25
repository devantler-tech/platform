package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

func readPairedFixtureJournalReader(runner *os.Root, run, scope, controlScope string) (fixtureReplayJournal, string, error) {
	if _, err := runner.Lstat(fixtureWriterJournalFile); !errors.Is(err, os.ErrNotExist) {
		return fixtureReplayJournal{}, "", refusal{"fixture-journal-writer-still-present"}
	}
	journal, err := readFixtureReplayJournal(runner, run, scope)
	if err != nil {
		return fixtureReplayJournal{}, "", err
	}
	raw, err := pairedFixtureSeedBytes(runner, fixtureJournalControlFile)
	var control string
	if err != nil || !readPairedRestoreInput(bytes.NewReader(raw), &control) ||
		!fixtureJournalBucket.MatchString(control) || control == journal.Bucket ||
		pairedPolicyDigest([]byte(journal.Account+"/"+control)) != controlScope {
		return fixtureReplayJournal{}, "", refusal{"fixture-journal-control-scope"}
	}
	return journal, control, nil
}

func pairedFixtureJournalReaderClient(journal fixtureReplayJournal, endpoint string, httpClient *http.Client) *s3.Client {
	return s3.New(s3.Options{
		Region: "auto", BaseEndpoint: aws.String(endpoint), UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			if !journal.valid(time.Now()) {
				return aws.Credentials{}, refusal{"fixture-journal-reader-credential"}
			}
			return aws.Credentials{
				AccessKeyID: journal.Access, SecretAccessKey: journal.Secret, SessionToken: journal.SessionToken,
				CanExpire: journal.temporary(), Expires: journal.ExpiresAt, Source: "fixture-reader",
			}, nil
		}),
		HTTPClient: httpClient, Retryer: aws.NopRetryer{},
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
}

func probePairedFixtureJournalReader(ctx context.Context, journal fixtureReplayJournal, control string) error {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	defer transport.CloseIdleConnections()
	httpClient := &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	store := pairedFixtureJournalReaderClient(journal, "https://"+journal.Account+".eu.r2.cloudflarestorage.com", httpClient)
	return verifyPairedFixtureJournalReader(ctx, store, journal, control)
}

func verifyPairedFixtureJournalReader(ctx context.Context, store *s3.Client, journal fixtureReplayJournal, control string) error {
	key := "account-deletion/v1/" + journal.Namespace + "/registration"
	index, err := hex.DecodeString(journal.IndexKey)
	if err != nil {
		return refusal{"fixture-journal-reader-registration"}
	}
	mac := hmac.New(sha256.New, index)
	_, _ = io.WriteString(mac, journal.Account+"/"+journal.Bucket+"/"+key)
	object, err := store.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(journal.Bucket), Key: aws.String(key)})
	if err != nil || object.Body == nil {
		return refusal{"fixture-journal-reader-registration"}
	}
	body, readErr := io.ReadAll(io.LimitReader(object.Body, sha256.Size+1))
	if closeErr := object.Body.Close(); readErr != nil || closeErr != nil || !hmac.Equal(body, mac.Sum(nil)) || aws.ToString(object.ETag) == "" {
		return refusal{"fixture-journal-reader-registration"}
	}

	// A mismatched If-Match prevents a permissive credential from changing
	// the registration. An absent key also cannot satisfy the condition.
	mismatch := `"00000000000000000000000000000000"`
	if strings.Trim(aws.ToString(object.ETag), `"`) == strings.Trim(mismatch, `"`) {
		mismatch = `"11111111111111111111111111111111"`
	}
	_, err = store.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(journal.Bucket), Key: aws.String(key),
		IfMatch: aws.String(mismatch), Body: bytes.NewReader(nil),
	})
	if !fixtureJournalAccessDenied(err) {
		return refusal{"fixture-journal-reader-write-denial"}
	}
	_, err = store.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: aws.String(control), Prefix: aws.String(key), MaxKeys: aws.Int32(0),
	})
	if !fixtureJournalAccessDenied(err) {
		return refusal{"fixture-journal-reader-control-denial"}
	}
	return nil
}

func fixtureJournalAccessDenied(err error) bool {
	var response *smithyhttp.ResponseError
	var api smithy.APIError
	return errors.As(err, &response) && response.HTTPStatusCode() == http.StatusForbidden &&
		errors.As(err, &api) && api.ErrorCode() == "AccessDenied"
}
