package bookkeeper_test

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestSandboxReceiptProjectionUsesTheStagedMailbox(t *testing.T) {
	objects := render(t)
	const namespace = "business-site-dev"
	collector := object(t, objects, "CronJob", namespace, "bookkeeper")
	if field(t, collector, "spec", "suspend") != true {
		t.Fatal("the sandbox receipt collector must stay suspended during credential adoption")
	}

	projection := object(t, objects, "ExternalSecret", namespace, "bookkeeper")
	if field(t, projection, "spec", "secretStoreRef", "name") != "bookkeeper" ||
		field(t, projection, "spec", "secretStoreRef", "kind") != "SecretStore" ||
		field(t, projection, "spec", "target", "name") != "bookkeeper" {
		t.Fatal("the receipt projection must use the sandbox's store and mounted Secret")
	}
	data, _ := field(t, projection, "spec", "data").([]any)
	records := map[string]string{
		"mail-user":      "apps/bookkeeper/dev-mailbox",
		"mail-password":  "apps/bookkeeper/dev-mailbox",
		"numina-api-key": "apps/bookkeeper/dev",
		"since":          "apps/bookkeeper/dev-mailbox",
	}
	for _, entry := range data {
		item, _ := entry.(map[string]any)
		key, _ := field(t, item, "secretKey").(string)
		if records[key] == "" || field(t, item, "remoteRef", "key") != records[key] ||
			field(t, item, "remoteRef", "property") != key {
			t.Fatalf("unexpected sandbox receipt input %q", key)
		}
		delete(records, key)
	}
	if len(records) != 0 {
		t.Fatalf("sandbox receipt inputs are missing: %v", records)
	}
}

// Crossplane writes the collectors' OpenBao policies and sign-in roles
// (monorepo#5328); vault-email-credentials checks that the Job no longer does.
func TestReconciledSecretRolesCannotCrossEnvironments(t *testing.T) {
	objects := render(t, "k8s/providers/hetzner/apps/openbao")
	for environment, namespace := range map[string]string{"prod": "business-site", "dev": "business-site-dev"} {
		policyName := "app-bookkeeper-" + environment + "-readonly"
		policyObject := object(t, objects, "Policy", "openbao", policyName)
		annotations, _ := field(t, policyObject, "metadata", "annotations").(map[string]any)
		if annotations["crossplane.io/external-name"] != policyName || field(t, policyObject, "spec", "forProvider", "name") != policyName {
			t.Fatalf("%s policy must adopt the policy named %s", environment, policyName)
		}
		text, _ := field(t, policyObject, "spec", "forProvider", "policy").(string)
		var policy struct {
			Paths map[string]struct {
				Capabilities []string `json:"capabilities"`
			} `json:"path"`
		}
		if err := json.Unmarshal([]byte(text), &policy); err != nil {
			t.Fatalf("%s policy: %v", environment, err)
		}
		records := []string{"secret/data/apps/bookkeeper/" + environment}
		if environment == "dev" {
			records = append(records, "secret/data/apps/bookkeeper/dev-mailbox")
		}
		for _, record := range records {
			if !reflect.DeepEqual(policy.Paths[record].Capabilities, []string{"read"}) {
				t.Fatalf("%s collector needs read-only access to its declared record", environment)
			}
		}
		if len(policy.Paths) != len(records)+2 ||
			!reflect.DeepEqual(policy.Paths["auth/token/lookup-self"].Capabilities, []string{"read"}) ||
			!reflect.DeepEqual(policy.Paths["auth/token/revoke-self"].Capabilities, []string{"update"}) {
			t.Fatalf("%s policy needs only its exact environment records and own-token lifecycle: %+v", environment, policy)
		}

		roleName := "bookkeeper-" + environment
		roleObject := object(t, objects, "AuthBackendRole", "openbao", roleName)
		annotations, _ = field(t, roleObject, "metadata", "annotations").(map[string]any)
		if annotations["crossplane.io/external-name"] != "auth/kubernetes/role/"+roleName {
			t.Fatalf("%s role must adopt the role named %s", environment, roleName)
		}
		role := field(t, roleObject, "spec", "forProvider")
		want := map[string]any{
			"backend":                       "kubernetes",
			"roleName":                      roleName,
			"boundServiceAccountNames":      []any{"bookkeeper-secret-reader"},
			"boundServiceAccountNamespaces": []any{namespace},
			"tokenPolicies":                 []any{policyName},
			"tokenNoDefaultPolicy":          true,
			"tokenTtl":                      3600,
			"tokenMaxTtl":                   3600,
		}
		if !reflect.DeepEqual(role, want) {
			t.Fatalf("%s role grants an unexpected identity, policy or token lifetime: %+v", environment, role)
		}
	}
}
