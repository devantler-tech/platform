package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestBookkeeperFixtureRefusesInvalidWindowBeforeContactingMail(t *testing.T) {
	t.Parallel()
	var called atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called.Store(true)
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)

	now := time.Now().UTC().Truncate(time.Second)
	m := management{client: server.Client(), url: server.URL}
	for _, until := range []string{
		"",
		"tomorrow",
		now.Format(time.RFC3339),
		now.Add(2*time.Hour + time.Second).Format(time.RFC3339),
		now.Add(time.Minute).In(time.FixedZone("operator", 3600)).Format(time.RFC3339),
	} {
		if m.seedBookkeeperFixture(t.Context(), "a", until, now) == nil {
			t.Errorf("accepted an invalid fixture window %q", until)
		}
	}
	if called.Load() {
		t.Fatal("an invalid fixture window contacted the mail server")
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
