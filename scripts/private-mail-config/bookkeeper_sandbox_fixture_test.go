package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestBookkeeperFixtureRefusesReceiptForAnotherAccountBeforeContactingMail(t *testing.T) {
	t.Parallel()
	var called atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called.Store(true)
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)

	dir := t.TempDir()
	record := bookkeeperFixtureReceipt{
		AccountID: "b", MessageID: bookkeeperFixtureMessageID, AttachmentSHA256: bookkeeperFixturePDFDigest,
	}
	if err := writePrivateEnrollment(filepath.Join(dir, bookkeeperFixtureReceiptFile), record, false, 0600); err != nil {
		t.Fatal(err)
	}
	m := management{client: server.Client(), url: server.URL}
	if m.seedBookkeeperFixture(t.Context(), dir, "a") == nil || called.Load() {
		t.Fatal("a receipt for another account must stop before contacting mail")
	}
}

func TestBookkeeperFixtureDoesNotReplaceADeletedReceipt(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Methods [][]json.RawMessage `json:"methodCalls"`
		}
		var method string
		if r.URL.Path != "/jmap" || json.NewDecoder(r.Body).Decode(&request) != nil ||
			len(request.Methods) != 1 || len(request.Methods[0]) != 3 ||
			json.Unmarshal(request.Methods[0][0], &method) != nil {
			t.Error("attempted to recreate the deleted fixture")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var result string
		switch method {
		case "Mailbox/get":
			result = `{"accountId":"a","list":[{"id":"a","role":"inbox"}]}`
		case "Email/get":
			result = `{"accountId":"a","state":"current","list":[]}`
		case "Email/query":
			result = `{"accountId":"a","total":0,"ids":[]}`
		default:
			t.Errorf("unexpected method %q", method)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		calls.Add(1)
		_, _ = fmt.Fprintf(w, `{"methodResponses":[[%q,%s,"verify"]]}`, method, result)
	}))
	t.Cleanup(server.Close)

	dir := t.TempDir()
	record := bookkeeperFixtureReceipt{
		AccountID: "a", MessageID: bookkeeperFixtureMessageID, AttachmentSHA256: bookkeeperFixturePDFDigest,
	}
	if err := writePrivateEnrollment(filepath.Join(dir, bookkeeperFixtureReceiptFile), record, false, 0600); err != nil {
		t.Fatal(err)
	}
	m := management{client: server.Client(), url: server.URL}
	if m.seedBookkeeperFixture(t.Context(), dir, "a") == nil || calls.Load() != 4 {
		t.Fatal("the missing fixture must be reported after a read-only check")
	}
}

func TestBookkeeperFixtureRefusesConflictingPDF(t *testing.T) {
	t.Parallel()
	var downloaded atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/jmap/download/a/blob/"+bookkeeperFixtureFilename {
			t.Error("fixture check requested an unexpected resource")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		downloaded.Store(true)
		_, _ = fmt.Fprint(w, "%PDF-1.6 fictional but different PDF")
	}))
	t.Cleanup(server.Close)

	m := management{client: server.Client(), url: server.URL}
	message := map[string]any{
		"mailboxIds": map[string]any{"inbox": true},
		"attachments": []any{map[string]any{
			"type": "application/pdf", "name": bookkeeperFixtureFilename, "blobId": "blob",
		}},
	}
	if m.verifyBookkeeperFixture(t.Context(), "a", "inbox", message) == nil || !downloaded.Load() {
		t.Fatal("fixture check did not refuse a conflicting PDF after downloading it")
	}
}
