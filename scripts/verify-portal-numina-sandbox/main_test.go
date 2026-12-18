package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"
)

const (
	fixtureKey     = "sandbox-fixture-key-0123456789"
	fixtureCompany = "00000000-0000-4000-8000-000000000000"
)

func secretJSON(owner, apiVersion string, data map[string]string) []byte {
	var fields []string
	for k, v := range data {
		fields = append(fields, fmt.Sprintf("%q:%q", k, base64.StdEncoding.EncodeToString([]byte(v))))
	}
	return []byte(fmt.Sprintf(`{"metadata":{"ownerReferences":[{"apiVersion":%q,"kind":"ExternalSecret","name":"portal-numina-sandbox","uid":%q,"controller":true}]},"data":{%s}}`,
		apiVersion, owner, strings.Join(fields, ",")))
}

func TestDecodeKeyAcceptsOnlyTheOwnedSingleKey(t *testing.T) {
	key, company, err := decodeKey(secretJSON("uid-1", "external-secrets.io/v1", map[string]string{"api-key": fixtureKey, "company-id": fixtureCompany}), "uid-1")
	if err != nil || string(key) != fixtureKey || company != fixtureCompany {
		t.Fatalf("owned single key refused: %v", err)
	}
	for name, data := range map[string][]byte{
		"other owner": secretJSON("uid-2", "external-secrets.io/v1", map[string]string{"api-key": fixtureKey, "company-id": fixtureCompany}),
		"other api":   secretJSON("uid-1", "external-secrets.io/v1beta1", map[string]string{"api-key": fixtureKey, "company-id": fixtureCompany}),
		"extra key":   secretJSON("uid-1", "external-secrets.io/v1", map[string]string{"api-key": fixtureKey, "company-id": fixtureCompany, "other": "x"}),
		"short key":   secretJSON("uid-1", "external-secrets.io/v1", map[string]string{"api-key": "short", "company-id": fixtureCompany}),
		"whitespace":  secretJSON("uid-1", "external-secrets.io/v1", map[string]string{"api-key": fixtureKey + "\n", "company-id": fixtureCompany}),
		"wrong name":  secretJSON("uid-1", "external-secrets.io/v1", map[string]string{"token": fixtureKey, "company-id": fixtureCompany}),
		"no company":  secretJSON("uid-1", "external-secrets.io/v1", map[string]string{"api-key": fixtureKey}),
		"bad company": secretJSON("uid-1", "external-secrets.io/v1", map[string]string{"api-key": fixtureKey, "company-id": "not-a-uuid"}),
		"not json":    []byte("{"),
	} {
		if _, _, err := decodeKey(data, "uid-1"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestVerifyOutputRequiresPassAndSendOutcome(t *testing.T) {
	pass := "=== RUN   TestSandboxInvoicePath\n    sandbox_test.go:1: send: refused with 403, the documented sandbox limitation\n    sandbox_test.go:2: PASS invoice path: contact\n--- PASS: TestSandboxInvoicePath (1.00s)\nPASS\n"
	note, err := verifyOutput([]byte(pass))
	if err != nil || !strings.Contains(note, "403") {
		t.Fatalf("pass refused: %v %q", err, note)
	}
	for name, out := range map[string]string{
		"no pass line":    strings.ReplaceAll(pass, "--- PASS: TestSandboxInvoicePath", ""),
		"no summary":      strings.ReplaceAll(pass, "PASS invoice path", ""),
		"no send outcome": strings.ReplaceAll(pass, "send: refused with 403", ""),
		"a failure":       pass + "--- FAIL: TestOther\n",
		"empty":           "",
	} {
		if _, err := verifyOutput([]byte(out)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestTestFailureNeverEchoesOutput(t *testing.T) {
	out := []byte("sandbox_test.go:9: a retry with the same key created a second invoice (inv_secret_1, inv_secret_2)")
	err := testFailure(out, errors.New("exit status 1"))
	if err == nil || strings.Contains(err.Error(), "inv_secret") || !strings.Contains(err.Error(), "second sandbox invoice") {
		t.Fatalf("unexpected diagnostic: %v", err)
	}
	if err := testFailure([]byte("provider detail 123"), errors.New("exit status 1")); err == nil || strings.Contains(err.Error(), "123") {
		t.Fatalf("fallback echoed output: %v", err)
	}
}

func TestCompanyPattern(t *testing.T) {
	if !companyPattern.MatchString("00000000-0000-4000-8000-000000000000") {
		t.Fatal("a UUID was refused")
	}
	for _, bad := range []string{"", "x", "00000000-0000-4000-8000-00000000000Z", "00000000-0000-4000-8000-000000000000 extra"} {
		if companyPattern.MatchString(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}
