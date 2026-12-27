package main

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestPairedJournalHandoffAcceptsInstallationTokenFormats(t *testing.T) {
	const prefix = "ghs_"
	opaque := prefix + strings.Repeat("a", 36)
	stateless := prefix + "1234_" + strings.Repeat("a", 40) + "." + strings.Repeat("Ab-_", 110) + "." + strings.Repeat("c", 30)

	for _, test := range []struct {
		name, token, wantStage string
	}{
		{"opaque", opaque, "workspace"},
		{"stateless", stateless, "workspace"},
		{"missing", "", "broker-token"},
		{"short", prefix + "short", "broker-token"},
		{"personal access token", "ghp_" + strings.Repeat("a", 36), "broker-token"},
		{"line break", stateless + "\r\n", "broker-token"},
		{"oversized", prefix + strings.Repeat("a", 1021), "broker-token"},
	} {
		t.Run(test.name, func(t *testing.T) {
			command := exec.CommandContext(t.Context(), "bash", "../prepare-paired-portal-rehearsal-session.sh", "receive")
			// A fresh runner directory reaches the workspace guard without
			// credentials, external commands or access to the issuer.
			command.Env = []string{
				"PATH=",
				"GITHUB_EVENT_NAME=workflow_dispatch", "GITHUB_REPOSITORY=devantler-tech/platform",
				"GITHUB_REF=refs/heads/main", "GITHUB_REF_PROTECTED=true",
				"GITHUB_WORKFLOW_REF=devantler-tech/platform/.github/workflows/verify-paired-portal-restore-fixture.yaml@refs/heads/main",
				"GITHUB_RUN_ATTEMPT=1", "RUNNER_ENVIRONMENT=github-hosted",
				"GITHUB_SHA=" + strings.Repeat("a", 40), "GITHUB_RUN_ID=12345678901",
				"RUNNER_TEMP=" + t.TempDir(),
				"PORTAL_PAIRED_JOURNAL_BUCKET_SCOPE=" + strings.Repeat("b", 64),
				"PORTAL_PAIRED_JOURNAL_CONTROL_SCOPE=" + strings.Repeat("c", 64),
				"GH_TOKEN=" + test.token,
			}
			output, err := command.CombinedOutput()
			if err == nil || string(output) != "PORTAL_REHEARSAL_HANDOFF=UNVERIFIED stage="+test.wantStage+"\n" {
				t.Fatalf("want refusal stage %s, got %q (%v)", test.wantStage, output, err)
			}
		})
	}
}

func TestReadPairedFixtureIssuedJournal(t *testing.T) {
	const run = "12345678901"
	const account = "1234567890abcdef1234567890abcdef"
	const bucket = "fictional-journal"
	const controlBucket = "fictional-control"
	head := strings.Repeat("a", 40)
	journal := pairedPolicyDigest([]byte(account + "/" + bucket))
	control := pairedPolicyDigest([]byte(account + "/" + controlBucket))
	now := time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC)
	expires := now.Add(13 * time.Minute)
	payload := pairedFixtureIssuedJournalInput{
		Import:    pairedFixtureImportReceipt{Imported: true},
		IssuerRun: "12345678902", IssuerHead: strings.Repeat("b", 40),
		AuthorizationSHA256: strings.Repeat("c", 64),
	}
	payload.Sessions = pairedFixtureJournalSession{
		Schema: 1, Kind: fixtureJournalIssuerKind,
		PlatformRun: run, PlatformHead: head, IssuerRun: payload.IssuerRun, IssuerHead: payload.IssuerHead,
		AuthorizationSHA256: payload.AuthorizationSHA256, JournalScope: journal, ControlScope: control,
		Account: account, Bucket: bucket, ControlBucket: controlBucket,
		Writer: pairedFixtureJournalCredential{Access: "test-writer", Secret: "test-writer-secret", SessionToken: "test-writer-session", ExpiresAt: expires},
		Reader: pairedFixtureJournalCredential{Access: "test-reader", Secret: "test-reader-secret", SessionToken: "test-reader-session", ExpiresAt: expires},
	}
	read := func(t *testing.T, data pairedFixtureIssuedJournalInput) (pairedFixtureImportReceipt, pairedFixtureJournalCustody, error) {
		t.Helper()
		wire, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		return readPairedFixtureIssuedJournal(bytes.NewReader(wire), run, head, journal, control, now)
	}
	// Cloudflare can answer both requests with the parent access key ID.
	payload.Sessions.Reader.Access = payload.Sessions.Writer.Access
	imported, first, err := read(t, payload)
	if err != nil {
		t.Fatal(err)
	}
	if imported != payload.Import || first.Run != run || first.Account != account ||
		first.Bucket != bucket || first.ControlBucket != controlBucket ||
		first.Writer != payload.Sessions.Writer || first.Reader != payload.Sessions.Reader ||
		!first.valid(run, now) {
		t.Fatal("issued sessions were not bound to the fixture")
	}
	_, second, err := read(t, payload)
	if err != nil || second.IndexKey == first.IndexKey || second.EnvelopeKey == first.EnvelopeKey {
		t.Fatal("each rehearsal must generate independent journal keys")
	}

	for _, test := range []struct {
		name   string
		change func(*pairedFixtureIssuedJournalInput)
	}{
		{"wrong platform run", func(p *pairedFixtureIssuedJournalInput) { p.Sessions.PlatformRun = p.IssuerRun }},
		{"wrong platform source", func(p *pairedFixtureIssuedJournalInput) { p.Sessions.PlatformHead = p.IssuerHead }},
		{"wrong issuer run", func(p *pairedFixtureIssuedJournalInput) { p.Sessions.IssuerRun = run }},
		{"wrong issuer source", func(p *pairedFixtureIssuedJournalInput) { p.Sessions.IssuerHead = head }},
		{"wrong authorization", func(p *pairedFixtureIssuedJournalInput) { p.Sessions.AuthorizationSHA256 = journal }},
		{"wrong scope", func(p *pairedFixtureIssuedJournalInput) { p.Sessions.JournalScope = control }},
		{"wrong control bucket", func(p *pairedFixtureIssuedJournalInput) { p.Sessions.ControlBucket = "unapproved-control" }},
		{"same secret", func(p *pairedFixtureIssuedJournalInput) { p.Sessions.Reader.Secret = p.Sessions.Writer.Secret }},
		{"same session token", func(p *pairedFixtureIssuedJournalInput) {
			p.Sessions.Reader.SessionToken = p.Sessions.Writer.SessionToken
		}},
		{"missing session token", func(p *pairedFixtureIssuedJournalInput) { p.Sessions.Reader.SessionToken = "" }},
		{"different expirations", func(p *pairedFixtureIssuedJournalInput) { p.Sessions.Reader.ExpiresAt = expires.Add(time.Second) }},
		{"insufficient time remaining", func(p *pairedFixtureIssuedJournalInput) {
			p.Sessions.Writer.ExpiresAt = now.Add(9 * time.Minute)
			p.Sessions.Reader.ExpiresAt = p.Sessions.Writer.ExpiresAt
		}},
		{"expiration beyond the limit", func(p *pairedFixtureIssuedJournalInput) {
			p.Sessions.Writer.ExpiresAt = now.Add(16 * time.Minute)
			p.Sessions.Reader.ExpiresAt = p.Sessions.Writer.ExpiresAt
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			changed := payload
			test.change(&changed)
			if _, _, err := read(t, changed); err == nil {
				t.Fatal("accepted an invalid issued session")
			}
		})
	}

	for _, wire := range []string{
		`{"unknown":true}`,
		`{}{}`,
		`{"sessions": {"writer": {"sessionToken": "` + strings.Repeat("a", 32<<10) + `"}}}`,
	} {
		if _, _, err := readPairedFixtureIssuedJournal(strings.NewReader(wire), run, head, journal, control, now); err == nil {
			t.Fatal("accepted an invalid session document")
		}
	}
}
