package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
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

func TestJournalKeepsItsThreeRecordsApart(t *testing.T) {
	t.Parallel()

	type stored struct {
		version uint64
		data    json.RawMessage
	}
	// Literal paths, so a swapped or renamed endpoint fails here.
	const root = "/v1/secret/data/infrastructure/email/"
	active := root + "ses-smtp"
	records := map[string]stored{active: {version: 4, data: json.RawMessage(`{"username":"prior","password":"prior-fixture"}`)}}
	var mu sync.Mutex
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		record := records[request.URL.Path]
		if request.Method == http.MethodGet {
			if record.version == 0 {
				writer.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = fmt.Fprintf(writer, `{"data":{"data":%s,"metadata":{"version":%d}}}`, record.data, record.version)
			return
		}
		var update struct {
			Options map[string]uint64 `json:"options"`
			Data    json.RawMessage   `json:"data"`
		}
		if json.NewDecoder(request.Body).Decode(&update) != nil || update.Options["cas"] != record.version {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		records[request.URL.Path] = stored{version: record.version + 1, data: update.Data}
		_, _ = fmt.Fprintf(writer, `{"data":{"version":%d}}`, record.version+1)
	}))
	defer server.Close()
	base, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	journal := &baoJournal{client: server.Client(), base: base, token: "fixture"}

	candidate := relayCandidate{Phase: stagedKey, Region: candidateRegion, User: fixtureUser, Username: "next", Password: "next-fixture"}
	if version, err := journal.write(t.Context(), 0, candidate); err != nil || version != 1 {
		t.Fatal("the candidate was not written")
	}
	prior, version, err := journal.readActive(t.Context())
	if err != nil || version != 4 || prior != (relayPair{Username: "prior", Password: "prior-fixture"}) {
		t.Fatal("the active record was not read with its version")
	}
	handoff := relayHandoff{Phase: "fixture", User: fixtureUser, CandidateVersion: 1, PreviousVersion: version, Previous: prior}
	if version, err := journal.writeHandoff(t.Context(), 0, handoff); err != nil || version != 1 {
		t.Fatal("the handoff was not written")
	}
	next := relayPair{Username: candidate.Username, Password: candidate.Password}
	if journal.writeActive(t.Context(), 3, next) == nil {
		t.Fatal("a stale version replaced the active record")
	}
	if err := journal.writeActive(t.Context(), 4, next); err != nil {
		t.Fatal("the active record was not replaced")
	}

	gotCandidate, candidateVersion, candidateErr := journal.read(t.Context())
	gotActive, activeVersion, activeErr := journal.readActive(t.Context())
	gotHandoff, handoffVersion, handoffErr := journal.readHandoff(t.Context())
	if candidateErr != nil || activeErr != nil || handoffErr != nil ||
		candidateVersion != 1 || activeVersion != 5 || handoffVersion != 1 ||
		gotCandidate != candidate || gotActive != next || gotHandoff != handoff {
		t.Fatal("the records did not round trip independently")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(records) != 3 || records[active].version != 5 || records[root+"ses-smtp-candidate"].version != 1 ||
		records[root+"ses-smtp-handoff"].version != 1 {
		t.Fatal("the journal used an unexpected path")
	}
}
