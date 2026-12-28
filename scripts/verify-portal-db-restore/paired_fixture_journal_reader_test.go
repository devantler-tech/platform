package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPairedFixtureJournalReaderRequiresPositiveReadAndExplicitDenials(t *testing.T) {
	tests := []struct {
		name              string
		read, put, list   int
		putCode, listCode string
		registration      string
		requests          int
	}{
		{"scoped reader", 200, 403, 403, "AccessDenied", "AccessDenied", "", 3},
		{"missing registration", 404, 403, 403, "AccessDenied", "AccessDenied", "", 1},
		{"wrong registration", 200, 403, 403, "AccessDenied", "AccessDenied", "wrong", 1},
		{"unsealed registration", 200, 403, 403, "AccessDenied", "AccessDenied", "plain", 1},
		{"registration of another key", 200, 403, 403, "AccessDenied", "AccessDenied", "moved", 1},
		{"writer granted", 200, 200, 403, "", "AccessDenied", "", 2},
		{"condition refused", 200, 412, 403, "PreconditionFailed", "AccessDenied", "", 2},
		{"retention refused", 200, 409, 403, "Conflict", "AccessDenied", "", 2},
		{"wrong credential", 200, 403, 403, "SignatureDoesNotMatch", "AccessDenied", "", 2},
		{"other bucket readable", 200, 403, 200, "AccessDenied", "", "", 3},
		{"other bucket absent", 200, 403, 404, "AccessDenied", "NoSuchBucket", "", 3},
		{"other bucket ambiguous", 200, 403, 403, "AccessDenied", "Forbidden", "", 3},
	}
	for _, trial := range tests {
		t.Run(trial.name, func(t *testing.T) {
			archives, runner, receipt, custody, scope := fixtureJournalProjectionInputs(t)
			if trial.name == "scoped reader" {
				useFixtureJournalSessions(&custody, receipt.Run)
			}
			if err := writePairedFixtureJournalInputs(archives, runner, receipt, custody, scope); err != nil {
				t.Fatal(err)
			}
			if err := runner.Remove(fixtureWriterJournalFile); err != nil {
				t.Fatal(err)
			}
			controlScope := pairedPolicyDigest([]byte(custody.Account + "/" + custody.ControlBucket))
			key := "account-deletion/v1/portal-recovery-5678/registration"
			index, err := hex.DecodeString(custody.IndexKey)
			if err != nil {
				t.Fatal(err)
			}
			registration := hmac.New(sha256.New, index)
			_, _ = fmt.Fprint(registration, custody.Account+"/"+custody.Bucket+"/"+key)
			record, sealedFor := registration.Sum(nil), key
			switch trial.registration {
			case "wrong":
				record = make([]byte, sha256.Size)
			case "moved":
				sealedFor = "account-deletion/v1/portal-recovery-8765/registration"
			}
			if trial.registration != "plain" {
				record = sealFixtureJournalRecord(t, custody.EnvelopeKey, sealedFor, record)
			}
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if !strings.HasPrefix(req.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential="+custody.Reader.Access+"/") ||
					strings.Contains(req.Header.Get("Authorization"), custody.Writer.Access) {
					t.Error("request did not use the prepared reader")
				}
				if req.Header.Get("X-Amz-Security-Token") != custody.Reader.SessionToken {
					t.Error("request did not use the prepared reader session")
				}
				code := ""
				switch requests.Add(1) {
				case 1:
					if req.Method != http.MethodGet || req.URL.Path != "/"+custody.Bucket+"/"+key {
						t.Error("positive read did not target the fictional registration")
					}
					w.Header().Set("ETag", `"00000000000000000000000000000000"`)
					w.WriteHeader(trial.read)
					_, _ = w.Write(record)
					return
				case 2:
					if req.Method != http.MethodPut || req.URL.Path != "/"+custody.Bucket+"/"+key ||
						req.Header.Get("If-Match") != `"11111111111111111111111111111111"` || !strings.Contains(req.Header.Get("Authorization"), "if-match") {
						t.Error("negative write was not restricted to an impossible match on the fictional registration")
					}
					w.WriteHeader(trial.put)
					code = trial.putCode
				case 3:
					if req.Method != http.MethodGet || req.URL.Path != "/"+custody.ControlBucket ||
						req.URL.Query().Get("max-keys") != "0" || req.URL.Query().Get("prefix") != key {
						t.Error("negative read did not use the bounded control-bucket request")
					}
					w.WriteHeader(trial.list)
					code = trial.listCode
				default:
					t.Error("unexpected request")
				}
				if code != "" {
					_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code></Error>", code)
				}
			}))
			defer server.Close()
			journal, control, err := readPairedFixtureJournalReader(runner, receipt.Run, scope, controlScope)
			if err != nil {
				t.Fatal(err)
			}
			client := pairedFixtureJournalReaderClient(journal, server.URL, server.Client())
			err = verifyPairedFixtureJournalReader(t.Context(), client, journal, control)
			if got := int(requests.Load()); (err == nil) != (trial.name == "scoped reader") || got != trial.requests {
				t.Fatalf("got %v after %d requests", err, got)
			}
		})
	}
}

// sealFixtureJournalRecord stores a record the way the portal's journal does.
func sealFixtureJournalRecord(t *testing.T, envelopeKey, key string, record []byte) []byte {
	t.Helper()
	raw, err := hex.DecodeString(envelopeKey)
	if err != nil {
		t.Fatal(err)
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		t.Fatal(err)
	}
	return envelope.Seal(nil, nil, record, []byte(key))
}

func TestPairedFixtureJournalReaderRefusesUnboundFiles(t *testing.T) {
	for _, name := range []string{"writer present", "wrong run", "wrong bucket scope", "wrong control scope", "control is journal"} {
		t.Run(name, func(t *testing.T) {
			archives, runner, receipt, custody, scope := fixtureJournalProjectionInputs(t)
			if err := writePairedFixtureJournalInputs(archives, runner, receipt, custody, scope); err != nil {
				t.Fatal(err)
			}
			controlScope := pairedPolicyDigest([]byte(custody.Account + "/" + custody.ControlBucket))
			if name != "writer present" {
				if err := runner.Remove(fixtureWriterJournalFile); err != nil {
					t.Fatal(err)
				}
			}
			switch name {
			case "wrong run":
				receipt.Run = "8765"
			case "wrong bucket scope":
				scope = strings.Repeat("3", 64)
			case "wrong control scope":
				controlScope = strings.Repeat("4", 64)
			case "control is journal":
				if err := runner.WriteFile(fixtureJournalControlFile, []byte(`"journal-fixture"`), 0600); err != nil {
					t.Fatal(err)
				}
				controlScope = pairedPolicyDigest([]byte(custody.Account + "/" + custody.Bucket))
			}
			if _, _, err := readPairedFixtureJournalReader(runner, receipt.Run, scope, controlScope); err == nil {
				t.Fatal("unbound journal inputs were accepted")
			}
		})
	}
}

func TestPairedFixtureJournalReaderRejectsAnExpiredProjection(t *testing.T) {
	archives, runner, receipt, custody, scope := fixtureJournalProjectionInputs(t)
	useFixtureJournalSessions(&custody, receipt.Run)
	if err := writePairedFixtureJournalInputs(archives, runner, receipt, custody, scope); err != nil {
		t.Fatal(err)
	}
	if err := runner.Remove(fixtureWriterJournalFile); err != nil {
		t.Fatal(err)
	}
	var reader fixtureReplayJournal
	readFixtureJournalProjection(t, runner, fixtureReplayJournalFile, &reader)
	reader.ExpiresAt = time.Now().Add(-time.Minute)
	raw, err := json.Marshal(reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.WriteFile(fixtureReplayJournalFile, raw, 0600); err != nil {
		t.Fatal(err)
	}
	controlScope := pairedPolicyDigest([]byte(custody.Account + "/" + custody.ControlBucket))
	if _, _, err := readPairedFixtureJournalReader(runner, receipt.Run, scope, controlScope); err == nil {
		t.Fatal("expired reader projection was accepted")
	}
}
