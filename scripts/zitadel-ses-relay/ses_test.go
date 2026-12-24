package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/emersion/go-smtp"
)

type relayHTTPFixture func(*http.Request) (*http.Response, error)

func (f relayHTTPFixture) Do(r *http.Request) (*http.Response, error) { return f(r) }

func TestSESUsesRenewedProjectedIdentity(t *testing.T) {
	synctest.Test(t, testProjectedIdentityRenewal)
}

func testProjectedIdentityRenewal(t *testing.T) {
	const role = "arn:aws:iam::123456789012:role/fixture-relay"
	path := filepath.Join(t.TempDir(), "projected-token")
	token := "fixture-first-projection"
	session := "fixture-first-session"
	exchanges, uploads := 0, 0
	status, body := http.StatusOK, `{"MessageId":"test-acceptance"}`
	installToken := func() {
		t.Helper()
		next := path + ".next"
		if err := os.WriteFile(next, []byte(token), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, path); err != nil {
			t.Fatal(err)
		}
	}
	installToken()
	client := relayHTTPFixture(func(r *http.Request) (*http.Response, error) {
		defer func() { _ = r.Body.Close() }()
		if r.URL.Host == "sts.eu-central-1.amazonaws.com" {
			exchanges++
			if err := r.ParseForm(); err != nil || r.Form.Get("Action") != "AssumeRoleWithWebIdentity" ||
				r.Form.Get("RoleArn") != role || r.Form.Get("WebIdentityToken") != token || r.Header.Get("Authorization") != "" {
				t.Error("STS request did not use the exact projected workload identity")
			}
			xml := fmt.Sprintf(`<AssumeRoleWithWebIdentityResponse><AssumeRoleWithWebIdentityResult><Credentials><AccessKeyId>fixture-access-key</AccessKeyId><SecretAccessKey>fixture-signing-value</SecretAccessKey><SessionToken>%s</SessionToken><Expiration>%s</Expiration></Credentials></AssumeRoleWithWebIdentityResult></AssumeRoleWithWebIdentityResponse>`,
				session, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
			return relayResponse(http.StatusOK, "text/xml", xml), nil
		}
		uploads++
		if r.URL.Host != "email.eu-central-1.amazonaws.com" || r.URL.Path != "/v2/email/outbound-emails" ||
			r.Method != http.MethodPost || r.Header.Get("X-Amz-Security-Token") != session ||
			!strings.Contains(r.Header.Get("Authorization"), "Credential=fixture-access-key/") {
			t.Error("SES request was not signed with the exchanged credentials")
		}
		var request struct {
			FromEmailAddress string
			Destination      struct{ ToAddresses []string }
			Content          struct{ Raw struct{ Data []byte } }
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil ||
			request.FromEmailAddress != senderAddress || len(request.Destination.ToAddresses) != 1 ||
			request.Destination.ToAddresses[0] != fixtureRecipient || string(request.Content.Raw.Data) != fixtureMessage {
			t.Error("SES request did not preserve the notification or its envelope")
		}
		return relayResponse(status, "application/json", body), nil
	})
	relay := newSESDelivery(relayConfig{region: "eu-central-1", roleARN: role, tokenFile: path}, client)
	for range 2 {
		if err := relay.send(t.Context(), []string{fixtureRecipient}, []byte(fixtureMessage)); err != nil {
			t.Fatal(err)
		}
	}
	if exchanges != 1 || uploads != 2 {
		t.Fatalf("credential caching differs: %d exchanges, %d sends", exchanges, uploads)
	}

	token = "fixture-renewed-projection"
	session = "fixture-renewed-session"
	installToken()
	time.Sleep(59 * time.Minute)
	status, body = http.StatusServiceUnavailable, `{"message":"private response detail"}`
	err := relay.send(t.Context(), []string{fixtureRecipient}, []byte(fixtureMessage))
	var reply *smtp.SMTPError
	if !errors.As(err, &reply) || reply.Code != 451 || reply.Message != "provider acceptance unavailable" {
		t.Fatal("uncertain acceptance must return a sanitized temporary response")
	}
	if exchanges != 2 || uploads != 3 {
		t.Fatalf("token renewal or single submission failed: %d exchanges, %d sends", exchanges, uploads)
	}
}

func relayResponse(code int, mediaType, body string) *http.Response {
	return &http.Response{
		StatusCode: code,
		Header:     http.Header{"Content-Type": {mediaType}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}
