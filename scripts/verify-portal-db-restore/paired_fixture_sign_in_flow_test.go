package main

// cspell:words Dgqd loginname

import (
	"crypto/rand"
	"io"
	"net/http"
	"strings"
	"testing"
)

type restoredSignInRoundTrip func(*http.Request) (*http.Response, error)

func (roundTrip restoredSignInRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) {
	return roundTrip(req)
}

func TestRestoredSignInRequiresDeletedUserRejectionAndWorkingControl(t *testing.T) {
	flow, err := restoredSignInOrigins("123")
	if err != nil {
		t.Fatal(err)
	}
	password := rand.Text()
	const (
		shared        = `<form method="post" action="/workspaces/open?lang=en"><input type="hidden" name="workspace" value="fictional-shared"></form>`
		unknownUser   = `<div class="lgn-error" title="QUERY-Dgqd2"><p class="lgn-error-message">User could not be found</p></div>`
		providerToken = `<input type="hidden" name="authRequestID" value="request-id"><input type="hidden" name="gorilla.csrf.Token" value="form-token">`
		nameForm      = `<form action="/ui/login/loginname" method="post">` + providerToken + `<input name="loginName">`
		passwordForm  = `<form action="/ui/login/password" method="post">` + providerToken + `<input type="password" name="password"></form>`
	)
	for _, scenario := range []struct {
		name, removed, workspaces string
		operatorStatus            int
		want                      bool
	}{
		{"both expected results", nameForm + unknownUser + "</form>", shared, 403, true},
		{"removed account still reaches password", passwordForm, shared, 403, false},
		{"control sees private workspace", nameForm + unknownUser + "</form>", shared + strings.Replace(shared, "fictional-shared", "fictional-private", 1), 403, false},
		{"control reaches an operator page", nameForm + unknownUser + "</form>", shared, 200, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			transport := restoredSignInRoundTrip(func(req *http.Request) (*http.Response, error) {
				resp := &http.Response{StatusCode: 200, Header: make(http.Header), Request: req}
				var document string
				switch req.URL.Host + req.URL.Path {
				case strings.TrimPrefix(flow.portal, "https://") + "/sign-in":
					if _, err := req.Cookie("portal-session"); err == nil {
						t.Error("sign-ins reused a logged-in portal session")
					}
					resp.StatusCode = 303
					resp.Header.Set("Location", flow.broker+"/auth")
				case strings.TrimPrefix(flow.broker, "https://") + "/auth":
					resp.StatusCode = 303
					resp.Header.Set("Location", flow.provider+"/ui/login")
				case strings.TrimPrefix(flow.provider, "https://") + "/ui/login":
					if _, err := req.Cookie("provider-session"); err == nil {
						t.Error("sign-ins reused an identity-provider session")
					}
					resp.Header.Set("Set-Cookie", "provider-session=fixture; Path=/; Secure; HttpOnly")
					document = nameForm + "</form>"
				case strings.TrimPrefix(flow.provider, "https://") + "/ui/login/loginname":
					if req.Method != http.MethodPost || req.Header.Get("Origin") != flow.provider || req.FormValue("gorilla.csrf.Token") != "form-token" {
						t.Error("login name did not arrive in the bound provider form")
					}
					if req.FormValue("loginName") == "fictional-delete@example.test" {
						document = scenario.removed
					} else if req.FormValue("loginName") == "fictional-control@example.test" {
						document = passwordForm
					}
				case strings.TrimPrefix(flow.provider, "https://") + "/ui/login/password":
					if req.Method != http.MethodPost || req.GetBody != nil || req.FormValue("password") != password {
						t.Error("the provider received an incorrect password or a body that could be resent")
					}
					resp.StatusCode = 303
					resp.Header.Set("Location", flow.broker+"/callback")
				case strings.TrimPrefix(flow.broker, "https://") + "/callback":
					resp.StatusCode = 303
					resp.Header.Set("Location", flow.portal+"/callback")
				case strings.TrimPrefix(flow.portal, "https://") + "/callback":
					resp.StatusCode = 303
					resp.Header.Set("Set-Cookie", "portal-session=fixture; Path=/; Secure; HttpOnly")
					resp.Header.Set("Location", flow.portal+"/")
				case strings.TrimPrefix(flow.portal, "https://") + "/":
					document = "<h1>Your client portal</h1>"
				case strings.TrimPrefix(flow.portal, "https://") + "/workspaces":
					if _, err := req.Cookie("portal-session"); err != nil {
						t.Error("workspace check had no authenticated portal session")
					}
					document = scenario.workspaces
				case strings.TrimPrefix(flow.portal, "https://") + "/operator/customers":
					resp.StatusCode = scenario.operatorStatus
				default:
					t.Errorf("unexpected request path %q", req.URL.Path)
					resp.StatusCode = 404
				}
				resp.Body = io.NopCloser(strings.NewReader(document))
				return resp, nil
			})
			if err := flow.verify(t.Context(), transport, password); (err == nil) != scenario.want {
				t.Fatalf("verification success = %v, want %v", err == nil, scenario.want)
			}
		})
	}
}
