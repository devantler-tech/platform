package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestMattermostWriteChecksCurrentPlan(t *testing.T) {
	mm := api(func(r *http.Request) (int, any) {
		if r.Method != http.MethodGet {
			t.Fatal("an obsolete plan reached a Mattermost write")
		}
		return http.StatusOK, nil
	})
	mm.beforeWrite = func(context.Context) error { return invalid }
	if err := mm.call(t.Context(), http.MethodGet, "/teams/name/customers", nil, nil); err != nil {
		t.Fatalf("read-only request failed: %v", err)
	}
	if err := mm.call(t.Context(), http.MethodPost, "/teams", nil, nil); err != invalid {
		t.Fatalf("obsolete plan returned %v", err)
	}
}

func TestExistingAccountRequiresRecordedID(t *testing.T) {
	const name = "colleague"
	userID := strings.Repeat("u", 26)
	mm := api(func(r *http.Request) (int, any) {
		if r.Method != http.MethodGet || r.URL.Path != "/users/username/"+name {
			t.Fatal("an unverified account was changed")
		}
		return http.StatusOK, record{ID: userID, Username: name, Email: name + "\x40staff.invalid", Roles: "system_user"}
	})
	if _, err := mm.user(t.Context(), name, "", false, ""); err == nil {
		t.Fatal("a preexisting account was adopted")
	}
	if err := mm.retire(t.Context(), name, strings.Repeat("d", 26)); err == nil {
		t.Fatal("retirement accepted a replacement identity")
	}
	if got, err := mm.user(t.Context(), name, "", false, userID); err != nil || got != userID {
		t.Fatalf("recorded account was refused: %v", err)
	}
}

func TestPrivateGroupRequiresOwnershipBeforeMembershipEdits(t *testing.T) {
	groupID := strings.Repeat("g", 26)
	memberID := strings.Repeat("u", 26)
	for _, test := range []struct{ name, marker, expected string }{
		{name: "unmarked", expected: groupID},
		{name: "replaced", marker: managedGroup, expected: strings.Repeat("r", 26)},
	} {
		t.Run(test.name, func(t *testing.T) {
			mm := api(func(r *http.Request) (int, any) {
				if r.Method != http.MethodGet || r.URL.Path != "/teams/name/customers" {
					t.Fatal("membership was reached for an unverified team")
				}
				return http.StatusOK, record{ID: groupID, Name: "customers", Type: "I", Description: test.marker}
			})
			if _, err := mm.group(t.Context(), "", "customers", "Customers", test.expected, []string{memberID}); err == nil {
				t.Fatal("an unverified private team was adopted")
			}
		})
	}
}

func TestTokenRosterIsValidatedBeforeRevocation(t *testing.T) {
	bridgeID := strings.Repeat("u", 26)
	mm := api(func(r *http.Request) (int, any) {
		if r.Method != http.MethodGet || r.URL.Path != "/users/"+bridgeID+"/tokens" {
			t.Fatal("a token was changed before the full roster was verified")
		}
		return http.StatusOK, []accessToken{
			{ID: strings.Repeat("m", 26), User: bridgeID, Description: "portal-managed-1", Active: true},
			{ID: strings.Repeat("o", 26), User: bridgeID, Description: "another integration", Active: true},
		}
	})
	if _, err := mm.ensureToken(t.Context(), connection{Bridge: bridgeID, Revision: 2}, connection{}); err == nil {
		t.Fatal("unexpected active token was accepted")
	}
}
