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
	const observer = "openbao-replacement-observer"
	for _, layer := range []struct {
		path string
		want int
	}{
		{"k8s/providers/hetzner/infrastructure/operations", 2},
		{"k8s/providers/hetzner/apps", 0},
	} {
		objects, _ := renderLayer(t, layer.path)
		count := 0
		for _, object := range objects {
			kind, namespace, name := identify(object)
			if (kind == "AuthBackendRole" || kind == "Policy") && namespace == "openbao" && name == observer {
				count++
			}
		}
		if count != layer.want {
			t.Errorf("%s renders %d preflight policies and roles, want %d", layer.path, count, layer.want)
		}
	}
	policy, role := readerPolicyAndRole(t, observer, observer)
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
