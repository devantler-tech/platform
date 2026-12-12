package main

// cspell:words Dgqd formnovalidate loginname

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

const signInFixtureProvider = "https://accounts-restore.portal-recovery-123.svc.cluster.local"

func TestRestoredSignInSubmitsOnlyTheExpectedProviderForm(t *testing.T) {
	tests := []struct {
		name, path, method, fields string
		stage                      restoredSignInStage
	}{
		{"login name", "/ui/login/loginname", "POST", `<input type="text" name="loginName">`, restoredSignInName},
		{"password", "/ui/login/password", "POST", `<input type="text" name="loginName" value="fictional-control@example.test"><input type="password" name="password">`, restoredSignInPassword},
		{"optional enrollment", "/ui/login/mfa/prompt", "POST", `<button name="skip" value="true" formnovalidate>Skip</button>`, restoredSignInSkipEnrollment},
		{"authorization return", "/oauth/v2/authorize/callback", "GET", `<input type="hidden" name="id" value="request-id"><button id="redirect-button">Continue</button>`, restoredSignInContinue},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			document := `<form action="` + tt.path + `" method="` + tt.method + `">` +
				`<input type="hidden" name="authRequestID" value="request-id"><input type="hidden" name="gorilla.csrf.Token" value="form-token">` +
				`<input type="hidden" name="unrelated" value="never-submit">` + tt.fields + `</form>`
			form, err := restoredSignInTestPage(t, "/ui/login", document).form(signInFixtureProvider, tt.stage)
			if err != nil || form.action.String() != signInFixtureProvider+tt.path || form.method != tt.method {
				t.Fatalf("bound form not available: %v", err)
			}
			if form.values.Has("unrelated") || form.values.Has("password") {
				t.Fatal("returned an unexpected provider field")
			}
			if tt.stage == restoredSignInContinue {
				if len(form.values) != 1 || form.values.Get("id") != "request-id" {
					t.Fatal("the return form did not preserve the request ID")
				}
			} else if form.values.Get("authRequestID") != "request-id" || form.values.Get("gorilla.csrf.Token") != "form-token" {
				t.Fatal("the form did not preserve the request binding")
			}
		})
	}
}

func TestRestoredSignInRefusesUnboundPasswordForms(t *testing.T) {
	const form = `<form method="post" action="/ui/login/password">
		<input type="hidden" name="authRequestID" value="request-id">
		<input type="hidden" name="gorilla.csrf.Token" value="form-token">
		<input type="password" name="password">
		</form>`
	for name, document := range map[string]string{
		"different origin": strings.Replace(form, "/ui/login/password", "https://outside.example.test/ui/login/password", 1),
		"different path":   strings.Replace(form, "/password", "/password/reset", 1),
		"action query":     strings.Replace(form, "/password", "/password?redirect=wrong", 1),
		"wrong method":     strings.Replace(form, "post", "get", 1),
		"wrong input type": strings.Replace(form, `type="password"`, `type="hidden"`, 1),
		"missing token":    strings.Replace(form, "gorilla.csrf.Token", "other.csrf", 1),
		"duplicate token":  strings.Replace(form, "</form>", `<input type="hidden" name="gorilla.csrf.Token" value="duplicate"></form>`, 1),
		"ambiguous form":   form + form,
	} {
		t.Run(name, func(t *testing.T) {
			page := restoredSignInTestPage(t, "/ui/login/loginname", document)
			if _, err := page.form(signInFixtureProvider, restoredSignInPassword); err == nil {
				t.Fatal("unbound password form was accepted")
			}
		})
	}
}

func TestRestoredSignInRequiresAnExplicitBoundAccountRejection(t *testing.T) {
	const returnedForm = `<form action="/ui/login/loginname" method="post">
		<input type="hidden" name="authRequestID" value="request-id">
		<input type="hidden" name="gorilla.csrf.Token" value="form-token">
		<input name="loginName">
		<div class="lgn-error dialog_content" title="QUERY-Dgqd2"><p class="lgn-error-message">User could not be found</p></div>
		</form>`
	if !restoredSignInTestPage(t, "/ui/login/loginname", returnedForm).accountMissing(signInFixtureProvider, "request-id") {
		t.Fatal("the provider's bound unknown-user response was refused")
	}
	for name, document := range map[string]string{
		"other request":      strings.Replace(returnedForm, "request-id", "other-id", 1),
		"generic failure":    strings.Replace(returnedForm, "QUERY-Dgqd2", "EVENT-SDe2f", 1),
		"unexpected message": strings.Replace(returnedForm, "User could not be found", "Internal error", 1),
		"outside form": strings.ReplaceAll(returnedForm, `<p class="lgn-error-message">User could not be found</p>`, "") +
			`<p class="lgn-error-message">User could not be found</p>`,
	} {
		t.Run(name, func(t *testing.T) {
			if restoredSignInTestPage(t, "/ui/login/loginname", document).accountMissing(signInFixtureProvider, "request-id") {
				t.Fatal("unrelated response counted as account rejection")
			}
		})
	}
	badStatus := restoredSignInTestPage(t, "/ui/login/loginname", returnedForm)
	badStatus.status = http.StatusServiceUnavailable
	if badStatus.accountMissing(signInFixtureProvider, "request-id") ||
		restoredSignInTestPage(t, "/ui/login/password", returnedForm).accountMissing(signInFixtureProvider, "request-id") {
		t.Fatal("an outage or wrong route counted as the account rejection")
	}
}

func restoredSignInTestPage(t *testing.T, path, document string) restoredSignInPage {
	t.Helper()
	href, err := url.Parse(signInFixtureProvider + path)
	if err != nil {
		t.Fatal(err)
	}
	return restoredSignInPage{href: href, status: http.StatusOK, body: []byte(document)}
}
