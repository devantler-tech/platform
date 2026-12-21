package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestJournalUsesProjectedTokenAndExactCandidatePath(t *testing.T) {
	t.Parallel()

	const testRole = "rotation-fixture"
	const testSession = "leased-journal-fixture"
	tokenFile := filepath.Join(t.TempDir(), "bao-token")
	if err := os.WriteFile(tokenFile, []byte(fixtureToken), 0o600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch {
		case request.URL.Path == baoLoginEndpoint && request.Method == http.MethodPost:
			var credentials map[string]string
			if json.NewDecoder(request.Body).Decode(&credentials) != nil ||
				credentials["jwt"] != fixtureToken || credentials["role"] != testRole ||
				request.Header.Get("X-Vault-Token") != "" {
				t.Error("OpenBao login did not use only the projected credential")
			}
			if _, err := fmt.Fprint(writer, `{"auth":{"client_token":"`+testSession+`"}}`); err != nil {
				t.Error("could not write the fixture login response")
			}
		case request.URL.Path == candidateEndpoint && request.Header.Get("X-Vault-Token") == testSession:
			switch request.Method {
			case http.MethodGet:
				writer.WriteHeader(http.StatusNotFound)
			case http.MethodPost:
				var update struct {
					Options map[string]uint64 `json:"options"`
					Data    relayCandidate    `json:"data"`
				}
				err := json.NewDecoder(request.Body).Decode(&update)
				cas, present := update.Options["cas"]
				if err != nil || !present || cas != 0 || update.Data.Phase != issuingKey ||
					update.Data.Predecessor != fixtureKey || update.Data.Password != "" {
					t.Error("OpenBao did not receive an exact empty-record CAS intent")
				}
				if _, err := fmt.Fprint(writer, `{"data":{"version":1}}`); err != nil {
					t.Error("could not write the fixture CAS response")
				}
			default:
				t.Error("unexpected journal method")
				writer.WriteHeader(http.StatusMethodNotAllowed)
			}
		default:
			t.Error("unexpected OpenBao endpoint or token")
			writer.WriteHeader(http.StatusForbidden)
		}
	}))
	defer server.Close()

	journal, err := openJournal(t.Context(), server.Client(), server.URL, testRole, tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, version, err := journal.read(t.Context()); err != nil || version != 0 {
		t.Fatal("journal did not detect a missing candidate")
	}
	intent := relayCandidate{Phase: issuingKey, Predecessor: fixtureKey, Region: candidateRegion, User: fixtureUser}
	if version, err := journal.write(t.Context(), 0, intent); err != nil || version != 1 {
		t.Fatal("journal did not confirm the compare-and-set write")
	}
	if _, err := openJournal(t.Context(), server.Client(), "http://example.test", testRole, tokenFile); err == nil {
		t.Fatal("journal accepted an unencrypted endpoint")
	}
}
