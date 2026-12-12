package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestPairedFixtureUsersAreCreatedAndAuthenticatedInExactOrganization(t *testing.T) {
	// Native readiness can turn green before the local gRPC gateway reconnects.
	provider, activity := fixtureUsersAPI(t, "starting gateway")
	seed, err := provider.seed(t.Context(), "5678")
	if err != nil || seed.Organization != "1234" || len(seed.Users) != 2 ||
		activity.creates != 2 || activity.sessions != 2 || activity.closed != 2 {
		t.Fatalf("unexpected native account fixture: %+v, %v, %+v", seed, err, *activity)
	}
	raw, err := base64.RawURLEncoding.DecodeString(seed.Users[0].Subject)
	if err != nil || string(raw) != "\x0a\x044567\x12\x10customer-zitadel" ||
		seed.Users[0].ID != "4567" || seed.Users[1].ID != "4568" {
		t.Fatalf("fixture users did not bind to the customer connector: %v", err)
	}
}

func TestPairedFixtureUsersRefuseForeignAuthorityAndCloseInvalidSessions(t *testing.T) {
	for _, trial := range []struct {
		fault string
		want  fixtureUsersActivity
	}{
		{fault: "foreign issuer"},
		{fault: "foreign organization"},
		{fault: "foreign account after creation", want: fixtureUsersActivity{creates: 1}},
		{fault: "unverified password session", want: fixtureUsersActivity{creates: 1, sessions: 1, closed: 1}},
	} {
		t.Run(trial.fault, func(t *testing.T) {
			provider, activity := fixtureUsersAPI(t, trial.fault)
			seed, err := provider.seed(t.Context(), "5678")
			if err == nil || !reflect.DeepEqual(seed, pairedFixtureUsers{}) || *activity != trial.want {
				t.Fatalf("unexpected fixture result: %+v, %v, %+v", seed, err, *activity)
			}
		})
	}
}

type fixtureUsersActivity struct{ creates, sessions, closed int }

func fixtureUsersAPI(t *testing.T, fault string) (pairedFixtureProvider, *fixtureUsersActivity) {
	t.Helper()
	const issuer = "https://accounts-restore.portal-recovery-5678.svc.cluster.local"
	const token = "fictional-bootstrap-access"
	const password = "Fictional#customer-Native0629"
	activity := new(fixtureUsersActivity)
	var organizationReads int
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		respond := func(value object) {
			if err := json.NewEncoder(w).Encode(value); err != nil {
				t.Error(err)
			}
		}
		if req.Host != strings.TrimPrefix(issuer, "https://") {
			t.Error("provider request did not use the exact fixture issuer host")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.URL.Path == "/.well-known/openid-configuration" {
			if req.Header.Get("Authorization") != "" {
				t.Error("discovery used the provisioning credential")
			}
			domain := issuer
			if fault == "foreign issuer" {
				domain = "https://unrelated.example.test"
			}
			respond(object{"issuer": domain})
			return
		}
		if req.Header.Get("Authorization") != "Bearer "+token {
			t.Error("provider operation did not use the fixture credential")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if req.URL.Path != "/admin/v1/orgs/default" && req.Header.Get("x-zitadel-orgid") != "1234" {
			t.Error("provider operations left the verified fixture organization")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		id := func() string {
			if activity.creates == 2 {
				return "4568"
			}
			return "4567"
		}
		switch req.Method + " " + req.URL.Path {
		case "GET /admin/v1/orgs/default":
			organizationReads++
			if fault == "starting gateway" && organizationReads == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			name := "Paired restore fixture 5678"
			if fault == "foreign organization" {
				name = "Unrelated organization"
			}
			respond(object{"org": object{"id": "1234", "name": name}})
		case "POST /v2/users/human":
			activity.creates++
			name := "fictional-delete"
			if activity.creates == 2 {
				name = "fictional-control"
			}
			var body object
			if json.NewDecoder(req.Body).Decode(&body) != nil || str(body, "username") != name ||
				str(body, "organization", "orgId") != "1234" || str(body, "email", "email") != name+"@example.test" ||
				str(body, "password", "password") != password {
				t.Error("fixture user provisioning did not have the expected scope")
			}
			respond(object{"userId": id()})
		case "GET /v2/users/4567", "GET /v2/users/4568":
			org := "1234"
			if fault == "foreign account after creation" {
				org = "9999"
			}
			respond(object{"user": object{"details": object{"resourceOwner": org, "creationDate": "2026-12-01T10:00:00Z"}}})
		case "POST /v2/sessions":
			activity.sessions++
			var body object
			if json.NewDecoder(req.Body).Decode(&body) != nil || str(body, "checks", "user", "userId") != id() ||
				str(body, "checks", "password", "password") != password {
				t.Error("a different user or credential entered the session check")
			}
			respond(object{"sessionId": "9876", "sessionToken": "discard"})
		case "GET /v2/sessions/9876":
			verified := "2026-12-01T10:01:00Z"
			if fault == "unverified password session" {
				verified = ""
			}
			respond(object{"session": object{"factors": object{"user": object{"id": id()}, "password": object{"verifiedAt": verified}}}})
		case "DELETE /v2/sessions/9876":
			activity.closed++
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected provider route %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return pairedFixtureProvider{client: server.Client(), endpoint: server.URL, issuer: issuer, token: token, password: password}, activity
}
