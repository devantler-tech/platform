package emailcredentials_test

import (
	"bytes"
	"encoding/json"
	"io"
	"os/exec"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Velero's reader for its next backup location: one role, bound to one
// ServiceAccount in the velero namespace, reads the recovery bucket credential
// and that location's repository password, through the namespace's own
// SecretStore.
const (
	veleroRecoveryPolicy   = "velero-recovery-readonly"
	veleroRecoveryRole     = "velero-recovery-reader"
	veleroRecoveryIdentity = "velero-recovery-reader"
	veleroRecoveryStore    = "recovery"
	veleroRepositoryKey    = "infrastructure/velero/repository"
)

// heredoc returns the one heredoc body pattern captures in the vault-config Job.
func heredoc(t *testing.T, data []byte, pattern string) string {
	t.Helper()
	matches := regexp.MustCompile(pattern).FindAllSubmatch(data, -1)
	if len(matches) != 1 || len(matches[0]) != 2 {
		t.Fatalf("the vault-config Job writes %d blocks matching %s, want 1", len(matches), pattern)
	}
	return string(matches[0][1])
}

func TestVeleroRecoveryReaderReadsOnlyItsTwoKeys(t *testing.T) {
	data := vaultConfigJob(t)
	policy := heredoc(t, data, `(?ms)^ +bao policy write `+veleroRecoveryPolicy+` - <<'POLICY'\n(.*?)^ +POLICY\n`)
	wantPolicy := `
		path "secret/data/` + recoveryKey + `" {
			capabilities = ["read"]
		}
		path "secret/data/` + veleroRepositoryKey + `" {
			capabilities = ["read"]
		}
		path "auth/token/lookup-self" {
			capabilities = ["read"]
		}
		path "auth/token/revoke-self" {
			capabilities = ["update"]
		}
	`
	if !reflect.DeepEqual(strings.Fields(policy), strings.Fields(wantPolicy)) {
		t.Fatal("Velero's reader must read only its two keys and access only its own session")
	}
	var role map[string]any
	roleJSON := heredoc(t, data, `(?ms)^ +bao write auth/kubernetes/role/`+veleroRecoveryRole+` - <<'VELERO_RECOVERY_ROLE'\n(.*?)^ +VELERO_RECOVERY_ROLE\n`)
	if err := json.Unmarshal([]byte(roleJSON), &role); err != nil {
		t.Fatal("Velero's reader role is not valid JSON")
	}
	wantRole := map[string]any{
		"audience":                         "vault",
		"bound_service_account_names":      []any{veleroRecoveryIdentity},
		"bound_service_account_namespaces": []any{"velero"},
		"token_policies":                   []any{veleroRecoveryPolicy},
		"token_no_default_policy":          true,
		"token_ttl":                        float64(600),
		"token_max_ttl":                    float64(600),
	}
	if !reflect.DeepEqual(role, wantRole) {
		t.Fatal("Velero's reader role must bind only its one ServiceAccount in the velero namespace and its exact policy")
	}
	// No other role or token role is given the policy.
	grants := regexp.MustCompile(`(?m)^.*(?:policies=|"token_policies":).*`+veleroRecoveryPolicy+`.*$`).FindAll(data, -1)
	if len(grants) != 1 || strings.TrimSpace(string(grants[0])) != `"token_policies": ["`+veleroRecoveryPolicy+`"],` {
		t.Fatalf("only Velero's reader role may carry %s, found %d grants", veleroRecoveryPolicy, len(grants))
	}
	// No other role binds the reader's ServiceAccount name.
	if bound := regexp.MustCompile(`(?m)^.*bound_service_account_names.*\b`+veleroRecoveryIdentity+`\b.*$`).FindAll(data, -1); len(bound) != 1 {
		t.Fatalf("only Velero's reader role may bind %s, found %d roles", veleroRecoveryIdentity, len(bound))
	}
}

// renderLayer renders one Flux layer the way the static validation does.
func renderLayer(t *testing.T, path string) []map[string]any {
	t.Helper()
	command := exec.Command("kubectl", "kustomize", path)
	command.Dir = repositoryRoot()
	raw, err := command.Output()
	if err != nil {
		t.Fatalf("cannot render %s", path)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	var objects []map[string]any
	for {
		object := map[string]any{}
		if err := decoder.Decode(&object); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("cannot decode the render of %s", path)
		}
		objects = append(objects, object)
	}
	if len(objects) == 0 {
		t.Fatalf("the render of %s is empty", path)
	}
	return objects
}

func identify(object map[string]any) (kind, namespace, name string) {
	metadata, _ := object["metadata"].(map[string]any)
	kind, _ = object["kind"].(string)
	namespace, _ = metadata["namespace"].(string)
	name, _ = metadata["name"].(string)
	return kind, namespace, name
}

// Production renders exactly one ServiceAccount of that name, in the velero
// namespace, that nothing mounts, and one store that logs in only as it.
func TestVeleroRecoveryReaderHasOnlyItsOwnStore(t *testing.T) {
	var identities, stores []map[string]any
	for _, object := range renderLayer(t, "k8s/providers/hetzner/infrastructure") {
		kind, namespace, name := identify(object)
		if kind == "ServiceAccount" && name == veleroRecoveryIdentity {
			identities = append(identities, object)
		}
		if kind == "SecretStore" && namespace == "velero" {
			stores = append(stores, object)
		}
	}
	if len(identities) != 1 {
		t.Fatalf("production renders %d ServiceAccounts named %s, want 1", len(identities), veleroRecoveryIdentity)
	}
	if _, namespace, _ := identify(identities[0]); namespace != "velero" || identities[0]["automountServiceAccountToken"] != false {
		t.Fatal("Velero's reader must be one ServiceAccount in the velero namespace that only External Secrets requests a token for")
	}
	if len(stores) != 1 {
		t.Fatalf("production renders %d SecretStores in the velero namespace, want 1", len(stores))
	}
	want := map[string]any{"provider": map[string]any{"vault": map[string]any{
		"server":  "http://openbao-active.openbao.svc.cluster.local:8200",
		"path":    "secret",
		"version": "v2",
		"auth": map[string]any{"kubernetes": map[string]any{
			"mountPath":         "kubernetes",
			"role":              veleroRecoveryRole,
			"serviceAccountRef": map[string]any{"name": veleroRecoveryIdentity, "audiences": []any{"vault"}},
		}},
	}}}
	if _, _, name := identify(stores[0]); name != veleroRecoveryStore || !reflect.DeepEqual(stores[0]["spec"], want) {
		t.Fatal("Velero's store must log in only as its own role and ServiceAccount")
	}
}

// Every PushSecret production renders that writes under infrastructure/velero/
// is create-only and leaves its value when removed, so nothing can replace a
// repository password that backups were written with. Exactly one writes the
// next location's password.
func TestNothingReplacesAStoredVeleroRepositoryPassword(t *testing.T) {
	writers := 0
	for _, layer := range []string{"k8s/providers/hetzner/infrastructure", "k8s/providers/hetzner/apps"} {
		for _, object := range renderLayer(t, layer) {
			if kind, _, _ := identify(object); kind != "PushSecret" {
				continue
			}
			spec, _ := object["spec"].(map[string]any)
			data, _ := spec["data"].([]any)
			for _, entry := range data {
				match, _ := entry.(map[string]any)["match"].(map[string]any)
				remote, _ := match["remoteRef"].(map[string]any)
				key, _ := remote["remoteKey"].(string)
				if !strings.HasPrefix(key, "infrastructure/velero/") {
					continue
				}
				_, namespace, name := identify(object)
				if spec["updatePolicy"] != "IfNotExists" || spec["deletionPolicy"] != "None" {
					t.Errorf("PushSecret %s/%s can replace or remove %s", namespace, name, key)
				}
				if key == veleroRepositoryKey {
					writers++
				}
			}
		}
	}
	if writers != 1 {
		t.Fatalf("%d PushSecrets write %s, want 1", writers, veleroRepositoryKey)
	}
}
