package emailcredentials_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// The recovery bucket credential has its own key. Its own role reads it,
// through the openbao namespace's own SecretStore, and so does Velero's
// prepared reader (velero_recovery_reader_test.go); the vault-config Job fills
// it once from the path the r2_recovery_credential setting names.
const (
	recoveryKey      = "recovery/r2-credential"
	recoveryPolicy   = "recovery-credential-readonly"
	recoveryRole     = "recovery-credential-reader"
	recoveryIdentity = "recovery-credential-reader"
	recoveryStore    = "recovery-credential"
)

func vaultConfigJob(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repositoryRoot(), "k8s/bases/infrastructure/openbao/config/job.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// mentions counts the places outside a comment line where the vault-config Job
// names a policy, role or ServiceAccount, in any form: a JSON array on one line
// or several, a key=value argument, a variable assignment. A check that wants a
// name in exactly the places it inspects compares this count, so a grant it does
// not parse still adds a mention and fails. OpenBao lowercases policy names,
// so a name counts in any letter case.
func mentions(data []byte, name string) int {
	outsideName := func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-'
	}
	count := 0
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		for _, field := range strings.FieldsFunc(line, outsideName) {
			if strings.EqualFold(field, name) {
				count++
			}
		}
	}
	return count
}

// sameName matches a policy name the way OpenBao does: in any letter case.
func sameName(name string) func(string) bool {
	return func(other string) bool { return strings.EqualFold(other, name) }
}

// reachesUnder reports whether an OpenBao policy path can match any path below
// prefix, which ends in "/", or list the keys there. As in OpenBao, a leading
// "/" is dropped, a "+" segment matches any one segment and a trailing "*"
// matches any remainder. policyGrants writes each shell variable as "+", so any
// segment holding one is read as matching any segment. The path reaches the
// subtree when each of its segments agrees with prefix's as far as both go and
// it goes past the prefix, ends in "*" there, or names the folder itself: a LIST
// below it is checked against the path without its trailing "/".
func reachesUnder(path, prefix string) bool {
	body, glob := strings.CutSuffix(strings.TrimPrefix(path, "/"), "*")
	want := strings.Split(strings.TrimSuffix(prefix, "/"), "/")
	segments := strings.Split(body, "/")
	wild := func(segment string) bool { return strings.Contains(segment, "+") }
	for i, segment := range segments {
		if i >= len(want) {
			return true
		}
		if i == len(segments)-1 && glob {
			return wild(segment) || strings.HasPrefix(want[i], segment)
		}
		if !wild(segment) && segment != want[i] {
			return false
		}
	}
	return len(segments) == len(want)
}

func TestReachesUnderFollowsOpenBaoPolicyPaths(t *testing.T) {
	const prefix = "secret/data/recovery/"
	for path, want := range map[string]bool{
		"*":                                   true,
		"secret/*":                            true,
		"secret/data/*":                       true,
		"secret/data/rec*":                    true,
		"secret/data/+*":                      true,
		"secret/data/recovery/":               true,
		"secret/data/recovery/*":              true,
		"secret/data/recovery/any-key":        true,
		"secret/data/+/private":               true,
		"secret/+/recovery/r2-credential":     true,
		"+/+/+/+":                             true,
		"secr*":                               true,
		"/secret/data/recovery/*":             true,
		"/secret/+/recovery/r2-credential":    true,
		"secret/data/rec+/*":                  true,
		"secret/data/+-x/any-key":             true,
		"secret/data/recovery":                true,
		"secret/data/+":                       true,
		"secret/data":                         false,
		"secret/data/recovery*x":              false,
		"/secret/data/infrastructure/*":       false,
		"secret/data/infrastructure/backup/*": false,
		"secret/metadata/recovery/*":          false,
		"secret/data/reco/*":                  false,
		"auth/token/lookup-self":              false,
		"sys/storage/raft/snapshot":           false,
	} {
		if reachesUnder(path, prefix) != want {
			t.Errorf("reachesUnder(%q, %q) must be %v", path, prefix, want)
		}
	}
}

func TestRecoveryCredentialReaderReadsOnlyItsKey(t *testing.T) {
	data := vaultConfigJob(t)
	extract := func(pattern string) string {
		t.Helper()
		match := regexp.MustCompile(pattern).FindSubmatch(data)
		if len(match) != 2 {
			t.Fatal("the recovery credential's policy or role is missing")
		}
		return string(match[1])
	}
	policy := extract(`(?ms)^ +bao policy write ` + recoveryPolicy + ` - <<'POLICY'\n(.*?)^ +POLICY\n`)
	wantPolicy := `
		path "secret/data/recovery/r2-credential" {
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
		t.Fatal("the recovery credential reader must access only its key and its own session")
	}
	var role map[string]any
	roleJSON := extract(`(?ms)^ +bao write auth/kubernetes/role/` + recoveryRole + ` - <<'RECOVERY_CREDENTIAL_ROLE'\n(.*?)^ +RECOVERY_CREDENTIAL_ROLE\n`)
	if err := json.Unmarshal([]byte(roleJSON), &role); err != nil {
		t.Fatal("the recovery credential role is not valid JSON")
	}
	wantRole := map[string]any{
		"audience":                         "vault",
		"bound_service_account_names":      []any{recoveryIdentity},
		"bound_service_account_namespaces": []any{"openbao"},
		"token_policies":                   []any{recoveryPolicy},
		"token_no_default_policy":          true,
		"token_ttl":                        float64(600),
		"token_max_ttl":                    float64(600),
	}
	if !reflect.DeepEqual(role, wantRole) {
		t.Fatal("the recovery credential role must bind only its namespaced identity and exact policy")
	}
	// No other role or token role is given the policy, and no other role binds
	// the reader's identity: outside comments, the Job names the policy only
	// where it writes it and in the role above, and the identity only in that
	// role's path and binding.
	if found := mentions(data, recoveryPolicy); found != 2 {
		t.Fatalf("the vault-config Job names %s %d times outside comments, want 2: its write and the recovery credential role", recoveryPolicy, found)
	}
	if found := mentions(data, recoveryIdentity); found != 2 {
		t.Fatalf("the vault-config Job names %s %d times outside comments, want 2: the role's path and its binding", recoveryIdentity, found)
	}
	// Crossplane also writes sign-in roles; none of them may carry the policy,
	// bind the reader's identity or take over its role.
	_, managed := crossplaneOpenBao(t)
	if _, ok := managed[recoveryRole]; ok {
		t.Errorf("Crossplane must not manage role %s", recoveryRole)
	}
	for name, role := range managed {
		if slices.ContainsFunc(role.Policies, sameName(recoveryPolicy)) || slices.Contains(role.ServiceAccounts, recoveryIdentity) {
			t.Errorf("Crossplane role %s carries %s or binds %s", name, recoveryPolicy, recoveryIdentity)
		}
	}
}

// Every policy the Job or Crossplane writes is scanned. Only the maintainer's
// administrative policy, the reader's own and Velero's prepared reader may
// reach the key, and nothing else reaches any key under recovery/, under any
// of the KV v2 API paths that read, list, delete, destroy or restore one.
func TestNoOtherPolicyReachesTheRecoveryCredential(t *testing.T) {
	grants, err := policyGrants(string(vaultConfigJob(t)))
	if err != nil {
		t.Fatal(err)
	}
	policies, _ := crossplaneOpenBao(t)
	for name, text := range policies {
		paths, err := policyPaths(name, text)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range paths {
			grants[grant{name, path}] = true
		}
	}
	admin := grant{"vault-admin", "*"}
	own := grant{recoveryPolicy, "secret/data/" + recoveryKey}
	velero := grant{veleroRecoveryPolicy, "secret/data/" + recoveryKey}
	for _, known := range []grant{admin, own, velero, {"infra-backup-readonly", "secret/data/infrastructure/backup/*"}, {"app-wedding-app", "secret/metadata/apps/wedding-app/*"}} {
		if !grants[known] {
			t.Fatalf("the policy scan did not see %v", known)
		}
	}
	for found := range grants {
		if found == admin || strings.EqualFold(found.policy, recoveryPolicy) || found == velero {
			continue
		}
		for _, api := range []string{"data", "metadata", "delete", "destroy", "undelete"} {
			if prefix := "secret/" + api + "/recovery/"; reachesUnder(found.path, prefix) {
				t.Errorf("policy %s reaches keys under %s through %s", found.policy, prefix, found.path)
			}
		}
	}
	for found := range grants {
		if strings.EqualFold(found.policy, recoveryPolicy) && found != own && !strings.HasPrefix(found.path, "auth/token/") {
			t.Errorf("the recovery credential reader also reaches %s", found.path)
		}
	}
}

// vault-snapshot-r2 reads the key through the namespaced store, which logs in
// as the one identity the role binds; nothing in the namespace mounts its token.
func TestRecoveryCredentialUsesItsOwnStore(t *testing.T) {
	dir := filepath.Join(repositoryRoot(), "k8s/bases/infrastructure/openbao/backup")
	read := func(file string, into any) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(raw, into); err != nil {
			t.Fatal(err)
		}
	}
	var kustomization struct {
		Resources []string `yaml:"resources"`
	}
	read("kustomization.yaml", &kustomization)
	listed := map[string]bool{}
	for _, resource := range kustomization.Resources {
		listed[resource] = true
	}
	files := map[string]string{
		"ServiceAccount": "service-account-recovery-credential.yaml",
		"SecretStore":    "secret-store.yaml",
		"ExternalSecret": "external-secret.yaml",
	}
	objects := map[string]map[string]any{}
	for kind, file := range files {
		if !listed[file] {
			t.Fatalf("the backup layer does not apply %s", file)
		}
		object := map[string]any{}
		read(file, &object)
		metadata, _ := object["metadata"].(map[string]any)
		if object["kind"] != kind || metadata["namespace"] != "openbao" {
			t.Fatalf("%s must hold the %s in the openbao namespace", file, kind)
		}
		objects[kind] = object
	}
	identity := objects["ServiceAccount"]
	if identity["metadata"].(map[string]any)["name"] != recoveryIdentity || identity["automountServiceAccountToken"] != false {
		t.Fatal("only External Secrets should request a token for the recovery credential reader")
	}
	store := objects["SecretStore"]
	want := map[string]any{"provider": map[string]any{"vault": map[string]any{
		"server":  "http://openbao-active.openbao.svc.cluster.local:8200",
		"path":    "secret",
		"version": "v2",
		"auth": map[string]any{"kubernetes": map[string]any{
			"mountPath":         "kubernetes",
			"role":              recoveryRole,
			"serviceAccountRef": map[string]any{"name": recoveryIdentity, "audiences": []any{"vault"}},
		}},
	}}}
	if store["metadata"].(map[string]any)["name"] != recoveryStore || !reflect.DeepEqual(store["spec"], want) {
		t.Fatal("the recovery credential store must log in only as its own role and identity")
	}
	spec, _ := objects["ExternalSecret"]["spec"].(map[string]any)
	wantData := []any{}
	for _, property := range []string{"access_key_id", "secret_access_key"} {
		wantData = append(wantData, map[string]any{"secretKey": property, "remoteRef": map[string]any{"key": recoveryKey, "property": property}})
	}
	if !reflect.DeepEqual(spec["secretStoreRef"], map[string]any{"name": recoveryStore, "kind": "SecretStore"}) ||
		!reflect.DeepEqual(spec["data"], wantData) {
		t.Fatal("vault-snapshot-r2 must read the recovery credential's own key through its own store")
	}
}

// recoveryCopyStep returns the vault-config step that fills the key, with the
// setting it copies from substituted the way Flux does.
func recoveryCopyStep(t *testing.T, source string) string {
	t.Helper()
	var job struct {
		Spec struct {
			Template struct {
				Spec struct {
					Containers []struct {
						Name    string
						Command []string
					}
				}
			}
		}
	}
	if err := yaml.Unmarshal(vaultConfigJob(t), &job); err != nil {
		t.Fatal(err)
	}
	script := ""
	for _, c := range job.Spec.Template.Spec.Containers {
		if c.Name == "vault-config" && len(c.Command) == 3 {
			script = c.Command[2]
		}
	}
	// End at the next step header, whatever its number, so a later step never
	// runs inside the copy step and answers for it.
	match := regexp.MustCompile(`(?s)\n(# --- 1h\. .*?)\n# --- [0-9]+[a-z]*\. `).FindStringSubmatch(script)
	if len(match) != 2 || strings.Count(match[1], "${r2_recovery_credential}") != 1 {
		t.Fatal("the vault-config Job has no recovery credential copy step")
	}
	return strings.ReplaceAll(match[1], "${r2_recovery_credential}", source)
}

// TestPinnedOpenBaoCopiesTheRecoveryCredentialOnce runs the copy step on the
// declared OpenBao release with synthetic values: nothing while the source is
// absent or incomplete, an exact copy of the two fields once, and never again
// after that. No value appears in its output.
func TestPinnedOpenBaoCopiesTheRecoveryCredentialOnce(t *testing.T) {
	if os.Getenv("EMAIL_CREDENTIAL_NATIVE_TEST") != "1" {
		t.Skip("real pinned OpenBao proof runs in CI")
	}
	var job struct {
		Spec struct {
			Template struct {
				Spec struct {
					Containers []struct{ Name, Image string }
				}
			}
		}
	}
	if err := yaml.Unmarshal(vaultConfigJob(t), &job); err != nil {
		t.Fatal(err)
	}
	image := ""
	for _, c := range job.Spec.Template.Spec.Containers {
		if c.Name == "vault-config" && strings.HasPrefix(c.Image, "quay.io/openbao/openbao:") && strings.Contains(c.Image, "@sha256:") {
			image = c.Image
		}
	}
	if image == "" {
		t.Fatal("native test must use the declared pinned OpenBao version")
	}
	const source = "infrastructure/backup/recovery-fixture"
	step := recoveryCopyStep(t, source)
	// The server listens only on the container's own loopback; every command
	// runs inside the container, so nothing needs a published port.
	command := exec.Command("docker", "run", "--rm", "--detach", "--network=none", "--read-only",
		"--cap-drop=ALL", "--security-opt=no-new-privileges", "--memory=256m", "--cpus=1", "--pids-limit=128",
		"--tmpfs", "/tmp:rw,nosuid,size=32m", "--env", "HOME=/tmp", "--entrypoint", "bao", image,
		"server", "-dev", "-dev-root-token-id="+syntheticToken, "-dev-listen-address=127.0.0.1:8200", "-dev-no-store-token")
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}
	out, err := command.Output()
	id := strings.TrimSpace(string(out))
	if err != nil || !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(id) {
		t.Fatalf("isolated native OpenBao container could not start: %s", nativeStartFailure(err))
	}
	t.Cleanup(func() {
		if err := exec.Command("docker", "rm", "--force", id).Run(); err != nil {
			t.Error("owned native OpenBao container cleanup failed")
		}
	})
	shell := func(script string) (string, error) {
		t.Helper()
		run := exec.Command("docker", "exec", "--env", "BAO_ADDR=http://127.0.0.1:8200", "--env", "BAO_TOKEN="+syntheticToken,
			id, "/bin/sh", "-ec", script)
		run.Env = command.Env
		output, err := run.CombinedOutput()
		return string(output), err
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := shell("bao status >/dev/null"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("isolated native OpenBao did not become ready")
		}
		time.Sleep(200 * time.Millisecond)
	}
	// Synthetic values with every character JSON has to escape that a key could hold.
	first := map[string]any{"access_key_id": `fixture-access-"one"\`, "secret_access_key": "fixture-secret/one+=="}
	second := map[string]any{"access_key_id": "fixture-access-two", "secret_access_key": "fixture-secret-two"}
	write := func(key string, data map[string]any) {
		t.Helper()
		body, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := shell("printf '%s' '" + string(body) + "' | bao kv put -mount=secret " + key + " - >/dev/null"); err != nil {
			t.Fatal("synthetic source could not be written")
		}
	}
	stored := func() (map[string]any, any, bool) {
		t.Helper()
		output, err := shell("bao kv get -mount=secret -format=json " + recoveryKey)
		if err != nil {
			return nil, nil, false
		}
		var result struct {
			Data struct {
				Data     map[string]any `json:"data"`
				Metadata map[string]any `json:"metadata"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(output), &result); err != nil {
			t.Fatal("stored recovery credential could not be read")
		}
		return result.Data.Data, result.Data.Metadata["version"], true
	}
	copyOnce := func(name, want string, values ...map[string]any) {
		t.Helper()
		output, err := shell(step)
		if err != nil {
			t.Fatalf("%s: the copy step failed the Job", name)
		}
		if !strings.Contains(output, want) {
			t.Fatalf("%s: the copy step did not report %q", name, want)
		}
		for _, data := range values {
			for _, value := range data {
				if strings.Contains(output, value.(string)) {
					t.Fatalf("%s: the copy step printed a value", name)
				}
			}
		}
	}

	copyOnce("absent source", "nothing to copy")
	if _, _, found := stored(); found {
		t.Fatal("an absent source still created the key")
	}
	write(source, map[string]any{"access_key_id": first["access_key_id"]})
	copyOnce("incomplete source", "could not be copied", first)
	if _, _, found := stored(); found {
		t.Fatal("an incomplete source still created the key")
	}
	write(source, map[string]any{"access_key_id": first["access_key_id"], "secret_access_key": first["secret_access_key"], "extra": "fixture-extra"})
	copyOnce("complete source", "Copied the recovery bucket credential", first)
	data, version, found := stored()
	if !found || !reflect.DeepEqual(data, first) || version != float64(1) {
		t.Fatal("the copy is not exactly the two credential fields in one version")
	}
	write(source, second)
	copyOnce("present key", "already present", first, second)
	data, version, _ = stored()
	if !reflect.DeepEqual(data, first) || version != float64(1) {
		t.Fatal("a later run replaced the recovery credential")
	}
}
