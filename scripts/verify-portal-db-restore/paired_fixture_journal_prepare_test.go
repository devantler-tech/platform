package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPairedFixtureJournalProjectionsBindArchivedCustomerAndSeparateCredentials(t *testing.T) {
	archives, runner, receipt, custody, scope := fixtureJournalProjectionInputs(t)
	if err := writePairedFixtureJournalInputs(archives, runner, receipt, custody, scope); err != nil {
		t.Fatal(err)
	}
	var writer pairedFixtureJournalWriteInput
	var reader fixtureReplayJournal
	readFixtureJournalProjection(t, runner, fixtureWriterJournalFile, &writer)
	readFixtureJournalProjection(t, runner, fixtureReplayJournalFile, &reader)
	if writer.Run != receipt.Run || writer.JournalScope != scope || writer.Organization != "342342342" ||
		writer.RemovedUserID != "1122334455" || writer.ControlUserID != "9988776655" ||
		writer.RemovedCreated.Format("2006-01-02T15:04:05Z07:00") != "2026-12-02T16:50:00Z" {
		t.Fatal("writer omitted or changed the archived customer evidence")
	}
	if !writer.Journal.matchesScope(receipt.Run, scope) || writer.Journal.Access != custody.Writer.Access ||
		writer.Journal.Secret != custody.Writer.Secret {
		t.Fatal("writer projection did not bind the write credential to the registered run")
	}
	if !reader.matchesScope(receipt.Run, scope) || reader.Access != custody.Reader.Access ||
		reader.Secret != custody.Reader.Secret || reader.IndexKey != writer.Journal.IndexKey ||
		reader.EnvelopeKey != writer.Journal.EnvelopeKey {
		t.Fatal("replay did not get a separate read credential for the same encrypted journal")
	}
}

func TestPairedFixtureJournalRefusesUnboundInputsWithoutWritingFiles(t *testing.T) {
	for _, trial := range []struct {
		name   string
		change func(*pairedFixtureSourceReceipt, *pairedFixtureJournalCustody, *string)
	}{
		{"wrong archive digest", func(r *pairedFixtureSourceReceipt, _ *pairedFixtureJournalCustody, _ *string) {
			r.UsersSHA256 = strings.Repeat("3", 64)
		}},
		{"wrong restore run", func(r *pairedFixtureSourceReceipt, _ *pairedFixtureJournalCustody, _ *string) {
			r.Run = "5679"
		}},
		{"wrong journal scope", func(_ *pairedFixtureSourceReceipt, _ *pairedFixtureJournalCustody, scope *string) {
			*scope = strings.Repeat("4", 64)
		}},
		{"shared access id", func(_ *pairedFixtureSourceReceipt, c *pairedFixtureJournalCustody, _ *string) {
			c.Reader.Access = c.Writer.Access
		}},
		{"shared secret", func(_ *pairedFixtureSourceReceipt, c *pairedFixtureJournalCustody, _ *string) {
			c.Reader.Secret = c.Writer.Secret
		}},
		{"unsafe credential", func(_ *pairedFixtureSourceReceipt, c *pairedFixtureJournalCustody, _ *string) {
			c.Writer.Secret = "line\nbreak"
		}},
		{"shared journal keys", func(_ *pairedFixtureSourceReceipt, c *pairedFixtureJournalCustody, _ *string) {
			c.EnvelopeKey = c.IndexKey
		}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			archives, runner, receipt, custody, scope := fixtureJournalProjectionInputs(t)
			trial.change(&receipt, &custody, &scope)
			if err := writePairedFixtureJournalInputs(archives, runner, receipt, custody, scope); err == nil {
				t.Fatal("unbound journal inputs were accepted")
			}
			for _, name := range []string{fixtureWriterJournalFile, fixtureReplayJournalFile, fixtureJournalControlFile} {
				if _, err := runner.Stat(name); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("unbound inputs changed the runner projection files")
				}
			}
		})
	}
}

func TestPairedFixtureJournalProjectsTheMatchingRunSessions(t *testing.T) {
	archives, runner, receipt, custody, scope := fixtureJournalProjectionInputs(t)
	useFixtureJournalSessions(&custody, receipt.Run)
	if err := writePairedFixtureJournalInputs(archives, runner, receipt, custody, scope); err != nil {
		t.Fatal(err)
	}
	var writer pairedFixtureJournalWriteInput
	var reader fixtureReplayJournal
	readFixtureJournalProjection(t, runner, fixtureWriterJournalFile, &writer)
	readFixtureJournalProjection(t, runner, fixtureReplayJournalFile, &reader)
	if writer.Journal.SessionToken != custody.Writer.SessionToken || !writer.Journal.ExpiresAt.Equal(custody.Writer.ExpiresAt) ||
		reader.SessionToken != custody.Reader.SessionToken || !reader.ExpiresAt.Equal(custody.Reader.ExpiresAt) {
		t.Fatal("the session was omitted or passed to the wrong projection")
	}
}

func TestPairedFixtureJournalRejectsIncompleteExpiredAndForeignSessions(t *testing.T) {
	for _, trial := range []struct {
		name   string
		change func(*pairedFixtureJournalCustody)
	}{
		{"missing run", func(c *pairedFixtureJournalCustody) { c.Run = "" }},
		{"foreign run", func(c *pairedFixtureJournalCustody) { c.Run = "7633" }},
		{"missing expiry", func(c *pairedFixtureJournalCustody) { c.Writer.ExpiresAt = time.Time{} }},
		{"missing token", func(c *pairedFixtureJournalCustody) { c.Reader.SessionToken = "" }},
		{"mixed credentials", func(c *pairedFixtureJournalCustody) {
			c.Writer.SessionToken = ""
			c.Writer.ExpiresAt = time.Time{}
		}},
		{"expired", func(c *pairedFixtureJournalCustody) { c.Reader.ExpiresAt = time.Now().Add(-time.Minute) }},
		{"unbounded lifetime", func(c *pairedFixtureJournalCustody) { c.Writer.ExpiresAt = time.Now().Add(2 * time.Hour) }},
		{"shared session", func(c *pairedFixtureJournalCustody) { c.Reader.SessionToken = c.Writer.SessionToken }},
		{"unsafe session", func(c *pairedFixtureJournalCustody) { c.Reader.SessionToken = "line\nbreak" }},
	} {
		t.Run(trial.name, func(t *testing.T) {
			archives, runner, receipt, custody, scope := fixtureJournalProjectionInputs(t)
			useFixtureJournalSessions(&custody, receipt.Run)
			trial.change(&custody)
			if err := writePairedFixtureJournalInputs(archives, runner, receipt, custody, scope); err == nil {
				t.Fatal("an invalid session was accepted")
			}
			for _, name := range []string{fixtureWriterJournalFile, fixtureReplayJournalFile, fixtureJournalControlFile} {
				if _, err := runner.Stat(name); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("an invalid session changed the runner projection files")
				}
			}
		})
	}
}

func useFixtureJournalSessions(custody *pairedFixtureJournalCustody, run string) {
	custody.Run = run
	expiry := time.Now().UTC().Add(20 * time.Minute)
	custody.Writer.SessionToken, custody.Writer.ExpiresAt = "fictional-writer-session", expiry
	custody.Reader.SessionToken, custody.Reader.ExpiresAt = "fictional-reader-session", expiry
}

func TestPairedFixtureJournalDoesNotReplaceAnExistingReaderProjection(t *testing.T) {
	archives, runner, receipt, custody, scope := fixtureJournalProjectionInputs(t)
	if err := runner.WriteFile(fixtureReplayJournalFile, []byte(`"existing"`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writePairedFixtureJournalInputs(archives, runner, receipt, custody, scope); err == nil {
		t.Fatal("existing replay projection was accepted")
	}
	previous, err := runner.ReadFile(fixtureReplayJournalFile)
	if err != nil || string(previous) != `"existing"` {
		t.Fatal("failed preparation replaced the existing reader")
	}
	if _, err := runner.Stat(fixtureWriterJournalFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed preparation left its newly created writer behind")
	}
}

func TestPairedFixtureJournalCustodyRequiresTheApprovedBucketAndNamedSecret(t *testing.T) {
	_, _, _, custody, _ := fixtureJournalProjectionInputs(t)
	wantScope := pairedPolicyDigest([]byte(custody.Account + "/" + custody.Bucket))
	controlScope := pairedPolicyDigest([]byte(custody.Account + "/" + custody.ControlBucket))
	for _, trial := range []struct {
		name, namespace, scope, control string
		want                            bool
	}{
		{"registered journal", sourceNamespace, wantScope, controlScope, true},
		{"foreign namespace", "customer-fixture", wantScope, controlScope, false},
		{"foreign bucket", sourceNamespace, strings.Repeat("3", 64), controlScope, false},
		{"wrong control", sourceNamespace, wantScope, strings.Repeat("4", 64), false},
		{"missing registered scope", sourceNamespace, "", controlScope, false},
		{"missing control scope", sourceNamespace, wantScope, "", false},
		{"duplicate scope", sourceNamespace, wantScope, wantScope, false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			config, err := json.Marshal(custody)
			if err != nil {
				t.Fatal(err)
			}
			secret := object{
				"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
				"metadata": object{"name": fixtureJournalCustodySecret, "namespace": trial.namespace, "uid": "a1b2c3d4-1234-1234-1234-0123456789ab"},
				"data":     object{"custody.json": base64.StdEncoding.EncodeToString(config)},
			}
			returnedSecret, err := json.Marshal(secret)
			if err != nil {
				t.Fatal(err)
			}
			k := client{ctx: t.Context(), command: func(_ context.Context, args []string, _ []byte) ([]byte, error) {
				if trial.scope == "" || trial.control == "" || trial.scope == trial.control || !slices.Contains(args, sourceNamespace) ||
					!slices.Contains(args, "secrets") || !slices.Contains(args, fixtureJournalCustodySecret) {
					t.Fatal("looked up a credential outside the bound journal scope")
				}
				return returnedSecret, nil
			}}
			got, err := k.readPairedFixtureJournalCustody("5678", trial.scope, trial.control)
			if (err == nil) != trial.want || (trial.want && got != custody) {
				t.Fatal("the credential was not confined to the registered journal")
			}
		})
	}
}

func fixtureJournalProjectionInputs(t *testing.T) (*os.Root, *os.Root, pairedFixtureSourceReceipt, pairedFixtureJournalCustody, string) {
	t.Helper()
	archives, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = archives.Close() })
	runner, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.Close() })
	if err := archives.WriteFile("users.json", []byte(pairedPortalFixtureUsers), 0600); err != nil {
		t.Fatal(err)
	}
	receipt := pairedFixtureSourceReceipt{Run: "5678", UsersSHA256: pairedPolicyDigest([]byte(pairedPortalFixtureUsers))}
	custody := pairedFixtureJournalCustody{
		Account: "0123456789abcdef0123456789abcdef", Bucket: "journal-fixture", ControlBucket: "control-fixture",
		IndexKey: strings.Repeat("1", 64), EnvelopeKey: strings.Repeat("2", 64),
		Writer: pairedFixtureJournalCredential{Access: "write-fixture", Secret: "write-secret"},
		Reader: pairedFixtureJournalCredential{Access: "read-fixture", Secret: "read-secret"},
	}
	scope := pairedPolicyDigest([]byte("0123456789abcdef0123456789abcdef/journal-fixture/portal-recovery-5678"))
	return archives, runner, receipt, custody, scope
}

func readFixtureJournalProjection(t *testing.T, root *os.Root, name string, into any) {
	t.Helper()
	file, err := root.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || info.Mode().Perm() != 0600 || !readPairedRestoreInput(file, into) {
		t.Fatal("fixture credentials must be a strict private projection")
	}
}
