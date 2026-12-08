package emailcredentials_test

import (
	"bytes"
	"encoding/json"
	"io"
	"os/exec"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Velero's reader for its `default` backup location: one role, bound to one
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
	// The last write of a policy wins, so a second write in any form would
	// replace the one checked above. Count every write in command position and
	// read every path any of them grants.
	if writes := regexp.MustCompile(`(?mi)^\s*bao policy write "?`+veleroRecoveryPolicy+`"?\s`).FindAll(data, -1); len(writes) != 1 {
		t.Fatalf("the vault-config Job writes %s %d times, want 1", veleroRecoveryPolicy, len(writes))
	}
	grants, err := policyGrants(string(data))
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]bool{}
	for found := range grants {
		if strings.EqualFold(found.policy, veleroRecoveryPolicy) {
			paths[found.path] = true
		}
	}
	wantPaths := map[string]bool{
		"secret/data/" + recoveryKey:         true,
		"secret/data/" + veleroRepositoryKey: true,
		"auth/token/lookup-self":             true,
		"auth/token/revoke-self":             true,
	}
	if !reflect.DeepEqual(paths, wantPaths) {
		t.Fatalf("%s grants on %v, want only its two keys and its own session", veleroRecoveryPolicy, paths)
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
	// No other role or token role is given the policy, and no other role binds
	// the reader's ServiceAccount: outside comments, the Job names the policy
	// only where it writes it and in the role above, and the ServiceAccount (the
	// role's name too) only in that role's path and binding.
	if found := mentions(data, veleroRecoveryPolicy); found != 2 {
		t.Fatalf("the vault-config Job names %s %d times outside comments, want 2: its write and Velero's reader role", veleroRecoveryPolicy, found)
	}
	if found := mentions(data, veleroRecoveryIdentity); found != 2 {
		t.Fatalf("the vault-config Job names %s %d times outside comments, want 2: the role's path and its binding", veleroRecoveryIdentity, found)
	}
	// Crossplane also writes sign-in roles; none of them may carry the policy,
	// bind the reader's identity or take over its role.
	_, managed := crossplaneOpenBao(t)
	if _, ok := managed[veleroRecoveryRole]; ok {
		t.Errorf("Crossplane must not manage role %s", veleroRecoveryRole)
	}
	for name, role := range managed {
		if slices.ContainsFunc(role.Policies, sameName(veleroRecoveryPolicy)) || slices.Contains(role.ServiceAccounts, veleroRecoveryIdentity) {
			t.Errorf("Crossplane role %s carries %s or binds %s", name, veleroRecoveryPolicy, veleroRecoveryIdentity)
		}
	}
}

// renderLayer renders one Flux layer the way the static validation does, and
// returns its objects and its text. A layer may render nothing (a test layer
// with no tests yet); the checks that read the render count what they need, so
// an empty scan still fails them.
func renderLayer(t *testing.T, layer string) ([]map[string]any, []byte) {
	t.Helper()
	command := exec.Command("kubectl", "kustomize", layer)
	command.Dir = repositoryRoot()
	raw, err := command.Output()
	if err != nil {
		t.Fatalf("cannot render %s", layer)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	var objects []map[string]any
	for {
		object := map[string]any{}
		if err := decoder.Decode(&object); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("cannot decode the render of %s", layer)
		}
		objects = append(objects, object)
	}
	return objects, raw
}

// productionRoot is what production's FluxInstance syncs. Its Flux
// Kustomizations name, relative to k8s/, every other path production applies.
const productionRoot = "k8s/clusters/prod"

// productionLayers reads the paths from the Flux Kustomizations the production
// root renders, so a layer added there is checked without a change here.
func productionLayers(t *testing.T, root []map[string]any) []string {
	t.Helper()
	layers := []string{productionRoot}
	for _, object := range root {
		apiVersion, _ := object["apiVersion"].(string)
		if kind, _, _ := identify(object); kind != "Kustomization" || !strings.HasPrefix(apiVersion, "kustomize.toolkit.fluxcd.io/") {
			continue
		}
		spec, _ := object["spec"].(map[string]any)
		source, _ := spec["sourceRef"].(map[string]any)
		layer, _ := spec["path"].(string)
		if source["name"] != "flux-system" || layer == "" || path.IsAbs(layer) || strings.HasPrefix(path.Clean(layer), "..") {
			t.Fatalf("a production Flux Kustomization applies %q from %v, which this check cannot render", layer, source["name"])
		}
		layers = append(layers, path.Join("k8s", layer))
	}
	// The root names the bootstrap, controller, infrastructure and apps layers
	// at least, so fewer means the paths were not read.
	if len(layers) < 5 {
		t.Fatalf("the production root names %d layers, want at least 4 besides itself", len(layers)-1)
	}
	return layers
}

// renderProduction renders the production root and every layer it applies, and
// returns their objects and their text.
func renderProduction(t *testing.T) ([]map[string]any, []byte) {
	t.Helper()
	root, text := renderLayer(t, productionRoot)
	objects := slices.Clone(root)
	text = slices.Clone(text)
	for _, layer := range productionLayers(t, root)[1:] {
		layerObjects, layerText := renderLayer(t, layer)
		objects = append(objects, layerObjects...)
		text = append(append(text, '\n'), layerText...)
	}
	return objects, text
}

func identify(object map[string]any) (kind, namespace, name string) {
	metadata, _ := object["metadata"].(map[string]any)
	kind, _ = object["kind"].(string)
	namespace, _ = metadata["namespace"].(string)
	name, _ = metadata["name"].(string)
	return kind, namespace, name
}

// Production renders exactly one ServiceAccount of that name, in the velero
// namespace, that only External Secrets requests a token for, and one store in
// that namespace, which logs in only as it. Outside comments, nothing else in
// any layer names the reader or its policy, in any letter case and any field,
// so nothing else the manifests declare can run as the reader, request its
// token or log in as it. Values a chart renders from its templates, Flux
// substitutes or SOPS encrypts are outside the text this reads.
func TestVeleroRecoveryReaderHasOnlyItsOwnStore(t *testing.T) {
	objects, text := renderProduction(t)
	if found := mentions(text, veleroRecoveryIdentity); found != 5 {
		t.Fatalf("production names %s %d times outside comments, want 5: the ServiceAccount, the store's role and ServiceAccount, and the vault-config Job's role path and binding", veleroRecoveryIdentity, found)
	}
	if found := mentions(text, veleroRecoveryPolicy); found != 2 {
		t.Fatalf("production names %s %d times outside comments, want 2: the vault-config Job's write and Velero's reader role", veleroRecoveryPolicy, found)
	}
	var identities, stores []map[string]any
	for _, object := range objects {
		kind, namespace, name := identify(object)
		if kind == "ServiceAccount" && name == veleroRecoveryIdentity {
			identities = append(identities, object)
		}
		if (kind == "SecretStore" || kind == "ClusterSecretStore") && namespace == "velero" {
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
		t.Fatalf("production renders %d stores in the velero namespace, want 1", len(stores))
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
	if kind, namespace, name := identify(stores[0]); kind != "SecretStore" || namespace != "velero" ||
		name != veleroRecoveryStore || !reflect.DeepEqual(stores[0]["spec"], want) {
		t.Fatal("Velero's store must log in only as its own role and ServiceAccount")
	}
}

// openBaoKey returns the key a PushSecret's remoteKey writes through a store
// with path "secret" and version "v2", as External Secrets v2.15.0's Vault
// buildPath resolves it: a leading "secret/" is dropped, then a leading
// "data/". Cleaning the result folds the other spellings of the same key, a
// leading or doubled slash among them, so none of them escapes the check.
func openBaoKey(remoteKey any) string {
	key, _ := remoteKey.(string)
	if rest, mounted := strings.CutPrefix(key, "secret/"); mounted {
		key = strings.TrimPrefix(rest, "data/")
	}
	return strings.TrimPrefix(path.Clean("/"+key), "/")
}

// Every PushSecret production renders that writes under infrastructure/velero/
// is create-only and leaves its value when removed, so nothing can replace a
// repository password that backups were written with. Exactly one writes the
// `default` location's password. A PushSecret that pushes with dataTo names its
// keys in a form this check does not read, so none may use it.
func TestNothingReplacesAStoredVeleroRepositoryPassword(t *testing.T) {
	writers, pushSecrets := 0, 0
	objects, _ := renderProduction(t)
	for _, object := range objects {
		kind, namespace, name := identify(object)
		if kind != "PushSecret" {
			continue
		}
		pushSecrets++
		spec, _ := object["spec"].(map[string]any)
		if _, bulk := spec["dataTo"]; bulk {
			t.Errorf("PushSecret %s/%s pushes with dataTo, which this check cannot read", namespace, name)
		}
		data, _ := spec["data"].([]any)
		for _, entry := range data {
			match, _ := entry.(map[string]any)["match"].(map[string]any)
			remote, _ := match["remoteRef"].(map[string]any)
			key := openBaoKey(remote["remoteKey"])
			if !strings.HasPrefix(key, "infrastructure/velero/") {
				continue
			}
			if spec["updatePolicy"] != "IfNotExists" || spec["deletionPolicy"] != "None" {
				t.Errorf("PushSecret %s/%s can replace or remove %s", namespace, name, key)
			}
			if key == veleroRepositoryKey {
				writers++
			}
		}
	}
	// The seed PushSecrets render in production, so an empty scan is a failure.
	if pushSecrets == 0 {
		t.Fatal("production renders no PushSecrets, so nothing was checked")
	}
	if writers != 1 {
		t.Fatalf("%d PushSecrets write %s, want 1", writers, veleroRepositoryKey)
	}
}

// The shared seed policy reaches one Velero key: the repository password the
// create-only PushSecret writes, with its metadata. It reaches no other key
// under infrastructure/velero/, such as the earlier password at
// infrastructure/velero/repo, so no seed can read or replace it.
func TestSeedPolicyReachesOnlyTheVeleroRepositoryKey(t *testing.T) {
	const seedPolicy = "vault-seed-write"
	data := vaultConfigJob(t)
	seed := heredoc(t, data, `(?ms)^ +bao policy write `+seedPolicy+` - <<'POLICY'\n(.*?)^ +POLICY\n`)
	want := []string{"secret/data/" + veleroRepositoryKey, "secret/metadata/" + veleroRepositoryKey}
	// A PushSecret creates, reads and updates both the value and its metadata.
	for _, path := range want {
		block := regexp.MustCompile(`path "` + regexp.QuoteMeta(path) + `" \{\s*capabilities = \[([^\]]*)\]`).FindStringSubmatch(seed)
		if len(block) != 2 {
			t.Fatalf("the seed policy must grant %s to the repository PushSecret", path)
		}
		for _, capability := range []string{"create", "update", "read"} {
			if !strings.Contains(block[1], `"`+capability+`"`) {
				t.Fatalf("the seed policy must keep %q on %s", capability, path)
			}
		}
	}
	grants, err := policyGrants(string(data))
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for found := range grants {
		if !strings.EqualFold(found.policy, seedPolicy) {
			continue
		}
		seen++
		for _, prefix := range []string{"secret/data/infrastructure/velero/", "secret/metadata/infrastructure/velero/"} {
			if reachesUnder(found.path, prefix) && !slices.Contains(want, found.path) {
				t.Errorf("the seed policy reaches Velero keys through %q", found.path)
			}
		}
	}
	if seen == 0 {
		t.Fatal("the scan did not see the seed policy")
	}
}
