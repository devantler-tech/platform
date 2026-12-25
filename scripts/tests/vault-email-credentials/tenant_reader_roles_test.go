package emailcredentials_test

import (
	"reflect"
	"strings"
	"testing"
)

// The unifi and aws tenants each read only their own credentials, through a
// Kubernetes sign-in role that binds only their own service account. Both
// roles and their policies are Crossplane resources (monorepo#5328), so a
// change to any of them reaches OpenBao on the next deploy.
func TestTenantReaderRolesReadOnlyTheirOwnCredentials(t *testing.T) {
	for _, tenant := range []string{"unifi", "aws"} {
		t.Run(tenant, func(t *testing.T) {
			policyName := "infra-" + tenant + "-readonly"
			policy, role := readerPolicyAndRole(t, policyName, tenant)
			wantPolicy := `
				path "secret/data/infrastructure/` + tenant + `/*" {
					capabilities = ["read"]
				}
			`
			if !reflect.DeepEqual(strings.Fields(policy), strings.Fields(wantPolicy)) {
				t.Fatalf("%s must read only the tenant's own credentials", policyName)
			}
			wantRole := map[string]any{
				"backend": "kubernetes", "roleName": tenant,
				"boundServiceAccountNames":      []any{tenant},
				"boundServiceAccountNamespaces": []any{tenant},
				"tokenPolicies":                 []any{policyName},
				"tokenTtl":                      3600,
			}
			if !reflect.DeepEqual(role, wantRole) {
				t.Fatalf("the %s role must bind only the tenant's own identity and policy", tenant)
			}
		})
	}
}
