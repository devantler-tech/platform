package emailcredentials_test

import (
	"reflect"
	"strings"
	"testing"
)

// The OpenBao replacement preflight (#5836) reads only the Raft membership
// and revokes its own token. Its short-lived role binds only its own
// ServiceAccount and adds no default policy. Both are Crossplane resources
// (monorepo#5328).
func TestReplacementObserverReadsOnlyTheRaftMembership(t *testing.T) {
	policy, role := readerPolicyAndRole(t, "openbao-replacement-observer", "openbao-replacement-observer")
	wantPolicy := `
		path "sys/storage/raft/configuration" {
			capabilities = ["read"]
		}
		path "auth/token/revoke-self" {
			capabilities = ["update"]
		}
	`
	if !reflect.DeepEqual(strings.Fields(policy), strings.Fields(wantPolicy)) {
		t.Fatal("the replacement observer must read only the Raft membership and revoke its own token")
	}
	wantRole := map[string]any{
		"backend": "kubernetes", "roleName": "openbao-replacement-observer",
		"boundServiceAccountNames":      []any{"openbao-replacement-observer"},
		"boundServiceAccountNamespaces": []any{"openbao"},
		"tokenPolicies":                 []any{"openbao-replacement-observer"},
		"tokenNoDefaultPolicy":          true,
		"tokenTtl":                      300,
		"tokenMaxTtl":                   300,
	}
	if !reflect.DeepEqual(role, wantRole) {
		t.Fatal("the replacement observer's role must bind only its own identity, for five minutes, without the default policy")
	}
}
