package main

import (
	"encoding/json"
	"os"
	"strings"
	"syscall"
	"time"
)

const (
	fixtureWriterJournalFile    = "paired-fixture-journal-writer.json"
	fixtureJournalControlFile   = "paired-fixture-journal-control.json"
	fixtureJournalCustodySecret = "portal-removal-fixture-journal-custody"
	fixtureIssuedJournalFile    = "paired-fixture-issued-journal.json"
)

type pairedFixtureJournalCredential struct {
	Access       string    `json:"accessKeyId"`
	Secret       string    `json:"secretAccessKey"`
	SessionToken string    `json:"sessionToken,omitempty"`
	ExpiresAt    time.Time `json:"expiresAt,omitzero"`
}

func (credential pairedFixtureJournalCredential) temporary() bool {
	return credential.SessionToken != "" || !credential.ExpiresAt.IsZero()
}

func (credential pairedFixtureJournalCredential) valid(now time.Time) bool {
	if !validFixtureJournalCredential(credential.Access) || !validFixtureJournalCredential(credential.Secret) {
		return false
	}
	if !credential.temporary() {
		return true
	}
	return len(credential.SessionToken) <= 8192 && validFixtureJournalCredential(credential.SessionToken) &&
		credential.ExpiresAt.After(now) && !credential.ExpiresAt.After(now.Add(time.Hour))
}

type pairedFixtureJournalCustody struct {
	Run           string                         `json:"run,omitempty"`
	Account       string                         `json:"account"`
	Bucket        string                         `json:"bucket"`
	ControlBucket string                         `json:"controlBucket"`
	IndexKey      string                         `json:"indexKey"`
	EnvelopeKey   string                         `json:"envelopeKey"`
	Writer        pairedFixtureJournalCredential `json:"writer"`
	Reader        pairedFixtureJournalCredential `json:"reader"`
}

type pairedFixtureJournalWriteInput struct {
	Run            string               `json:"run"`
	Journal        fixtureReplayJournal `json:"journal"`
	JournalScope   string               `json:"journalScopeSha256"`
	Organization   string               `json:"organization"`
	RemovedUserID  string               `json:"removedUserId"`
	ControlUserID  string               `json:"controlUserId"`
	RemovedCreated time.Time            `json:"removedCreatedAt"`
}

func (k client) readPairedFixtureJournalCustody(run, bucketScope, controlScope string) (pairedFixtureJournalCustody, error) {
	if !pairedReplaySHA256.MatchString(bucketScope) || !pairedReplaySHA256.MatchString(controlScope) || bucketScope == controlScope {
		return pairedFixtureJournalCustody{}, refusal{"fixture-journal-bucket-scope"}
	}
	secret, err := k.get(sourceNamespace, "secrets", fixtureJournalCustodySecret)
	data, _ := secret["data"].(map[string]any)
	if err != nil || str(secret, "apiVersion") != "v1" || str(secret, "kind") != "Secret" ||
		str(secret, "type") != "Opaque" || str(secret, "metadata", "name") != fixtureJournalCustodySecret ||
		str(secret, "metadata", "namespace") != sourceNamespace || !uuid.MatchString(str(secret, "metadata", "uid")) ||
		value(secret, "metadata", "deletionTimestamp") != nil || len(data) != 1 {
		return pairedFixtureJournalCustody{}, refusal{"fixture-journal-custody"}
	}
	var custody pairedFixtureJournalCustody
	if !readPairedRestoreInput(strings.NewReader(decodedFixtureSecret(secret, "custody.json")), &custody) ||
		!custody.matchesRegistration(run, bucketScope, controlScope) {
		return pairedFixtureJournalCustody{}, refusal{"fixture-journal-custody"}
	}
	return custody, nil
}

func readPairedFixtureIssuedJournal(runner *os.Root, run, bucketScope, controlScope string) (pairedFixtureJournalCustody, error) {
	before, err := runner.Lstat(fixtureIssuedJournalFile)
	if err != nil || !before.Mode().IsRegular() {
		return pairedFixtureJournalCustody{}, refusal{"fixture-issued-journal-file"}
	}
	file, err := runner.OpenFile(fixtureIssuedJournalFile, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return pairedFixtureJournalCustody{}, refusal{"fixture-issued-journal-file"}
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !os.SameFile(info, before) || info.Mode().Perm() != 0600 || info.Size() > 16<<10 {
		return pairedFixtureJournalCustody{}, refusal{"fixture-issued-journal-file"}
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 {
		return pairedFixtureJournalCustody{}, refusal{"fixture-issued-journal-file"}
	}
	var custody pairedFixtureJournalCustody
	if !readPairedRestoreInput(file, &custody) || !custody.Writer.temporary() ||
		!custody.matchesRegistration(run, bucketScope, controlScope) {
		return pairedFixtureJournalCustody{}, refusal{"fixture-issued-journal-custody"}
	}
	return custody, nil
}

func (custody pairedFixtureJournalCustody) matchesRegistration(run, bucketScope, controlScope string) bool {
	return custody.valid(run, time.Now()) &&
		pairedPolicyDigest([]byte(custody.Account+"/"+custody.Bucket)) == bucketScope &&
		pairedPolicyDigest([]byte(custody.Account+"/"+custody.ControlBucket)) == controlScope
}

func (custody pairedFixtureJournalCustody) valid(run string, now time.Time) bool {
	if !pairedJournalAccount.MatchString(custody.Account) || !fixtureJournalBucket.MatchString(custody.Bucket) ||
		!fixtureJournalBucket.MatchString(custody.ControlBucket) || custody.ControlBucket == custody.Bucket ||
		!custody.Writer.valid(now) || !custody.Reader.valid(now) ||
		custody.Writer.Access == custody.Reader.Access || custody.Writer.Secret == custody.Reader.Secret ||
		!validFixtureJournalKey(custody.IndexKey) || !validFixtureJournalKey(custody.EnvelopeKey) ||
		strings.EqualFold(custody.IndexKey, custody.EnvelopeKey) {
		return false
	}
	if !custody.Writer.temporary() && !custody.Reader.temporary() {
		return custody.Run == ""
	}
	return digits.MatchString(run) && custody.Run == run && custody.Writer.temporary() && custody.Reader.temporary() &&
		custody.Writer.SessionToken != custody.Reader.SessionToken
}

func writePairedFixtureJournalInputs(archives, runner *os.Root, receipt pairedFixtureSourceReceipt,
	custody pairedFixtureJournalCustody, scope string,
) error {
	users, err := readPairedFixtureArchiveUsers(archives, receipt)
	if err != nil {
		return err
	}
	if !custody.valid(receipt.Run, time.Now()) {
		return refusal{"fixture-replay-journal-credentials"}
	}
	reader := fixtureReplayJournal{
		Account: custody.Account, Bucket: custody.Bucket, Namespace: pairedRestoreNamespace + receipt.Run,
		pairedFixtureJournalCredential: custody.Reader,
		IndexKey:                       custody.IndexKey, EnvelopeKey: custody.EnvelopeKey,
	}
	if !reader.matchesScope(receipt.Run, scope) {
		return refusal{"fixture-replay-journal-scope"}
	}
	writer := reader
	writer.pairedFixtureJournalCredential = custody.Writer
	projection := pairedFixtureJournalWriteInput{
		Run: receipt.Run, Journal: writer, JournalScope: scope, Organization: users.Organization,
		RemovedUserID: users.Users[0].ID, ControlUserID: users.Users[1].ID, RemovedCreated: users.Users[0].Created,
	}
	if err := writePrivateFixtureJournal(runner, fixtureWriterJournalFile, projection); err != nil {
		return err
	}
	if err := writePrivateFixtureJournal(runner, fixtureReplayJournalFile, reader); err != nil {
		_ = runner.Remove(fixtureWriterJournalFile)
		return err
	}
	if err := writePrivateFixtureJournal(runner, fixtureJournalControlFile, custody.ControlBucket); err != nil {
		_ = runner.Remove(fixtureReplayJournalFile)
		_ = runner.Remove(fixtureWriterJournalFile)
		return err
	}
	return nil
}

func writePrivateFixtureJournal(root *os.Root, name string, value any) error {
	file, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return refusal{"fixture-journal-projection"}
	}
	encodeErr := json.NewEncoder(file).Encode(value)
	closeErr := file.Close()
	if encodeErr != nil || closeErr != nil {
		_ = root.Remove(name)
		return refusal{"fixture-journal-projection"}
	}
	return nil
}
