package emailcredentials_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const roleExternalNamePrefix = "auth/kubernetes/role/"

// crossplaneRole is one Kubernetes sign-in role that Crossplane manages.
type crossplaneRole struct {
	ServiceAccounts []string
	Namespaces      []string
	Policies        []string
}

// openbaoDocument represents an object in a managed OpenBao bundle.
type openbaoDocument struct {
	resource   string
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Metadata   struct {
		Name        string            `yaml:"name"`
		Annotations map[string]string `yaml:"annotations"`
	} `yaml:"metadata"`
	Spec struct {
		ManagementPolicies []string `yaml:"managementPolicies"`
		ForProvider        struct {
			Name                          string   `yaml:"name"`
			Policy                        string   `yaml:"policy"`
			Backend                       string   `yaml:"backend"`
			RoleName                      string   `yaml:"roleName"`
			RoleType                      string   `yaml:"roleType"`
			BoundSubject                  string   `yaml:"boundSubject"`
			BoundAudiences                []string `yaml:"boundAudiences"`
			UserClaim                     string   `yaml:"userClaim"`
			TokenType                     string   `yaml:"tokenType"`
			TokenNoDefaultPolicy          bool     `yaml:"tokenNoDefaultPolicy"`
			TokenTTL                      int      `yaml:"tokenTtl"`
			TokenMaxTTL                   int      `yaml:"tokenMaxTtl"`
			BoundServiceAccountNames      []string `yaml:"boundServiceAccountNames"`
			BoundServiceAccountNamespaces []string `yaml:"boundServiceAccountNamespaces"`
			TokenPolicies                 []string `yaml:"tokenPolicies"`
			Path                          string   `yaml:"path"`
			Type                          string   `yaml:"type"`
			DBName                        string   `yaml:"dbName"`
			AutoRotatePeriod              int      `yaml:"autoRotatePeriod"`
			MinDecryptionVersion          int      `yaml:"minDecryptionVersion"`
			DeletionAllowed               bool     `yaml:"deletionAllowed"`
			Exportable                    bool     `yaml:"exportable"`
			AllowPlaintextBackup          bool     `yaml:"allowPlaintextBackup"`
		} `yaml:"forProvider"`
	} `yaml:"spec"`
}

// openbaoDocuments reads the infrastructure and apps OpenBao bundles.
func openbaoDocuments(t *testing.T) []openbaoDocument {
	t.Helper()
	var documents []openbaoDocument
	for _, path := range []string{
		"k8s/bases/infrastructure/openbao/infrastructure-access",
		"k8s/bases/infrastructure/stalwart/access",
		"k8s/providers/hetzner/infrastructure/github-credentials/access",
		"k8s/providers/hetzner/infrastructure/openbao/replacement-observer",
		"k8s/providers/hetzner/apps/openbao",
	} {
		dir := filepath.Join(repositoryRoot(), path)
		raw, err := os.ReadFile(filepath.Join(dir, "kustomization.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		var kustomization struct {
			Resources []string `yaml:"resources"`
		}
		if err := yaml.Unmarshal(raw, &kustomization); err != nil {
			t.Fatal(err)
		}
		for _, resource := range kustomization.Resources {
			resourcePath := filepath.Join(dir, resource)
			data, err := os.ReadFile(resourcePath)
			if err != nil {
				t.Fatal(err)
			}
			decoder := yaml.NewDecoder(bytes.NewReader(data))
			for {
				document := openbaoDocument{resource: resourcePath}
				err := decoder.Decode(&document)
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("%s: %v", resourcePath, err)
				}
				documents = append(documents, document)
			}
		}
	}
	return documents
}

// isKind reports whether a document is the given kind in the given
// upbound-provider-vault API group, such as "kubernetes" or "jwt".
func isKind(document openbaoDocument, group, kind string) bool {
	return document.Kind == kind && strings.HasPrefix(document.APIVersion, group+".vault.m.upbound.io/")
}

// leavesDelete reports whether a managed resource lists its management
// policies and leaves Delete out of them, so removing its file never deletes
// it from OpenBao. An empty list means the default, `*`, which includes Delete.
func leavesDelete(document openbaoDocument) bool {
	policies := document.Spec.ManagementPolicies
	return len(policies) > 0 && !slices.Contains(policies, "Delete") && !slices.Contains(policies, "*")
}

// crossplaneOpenBao reads what Crossplane manages in OpenBao (platform#7304):
// each Policy and each Kubernetes AuthBackendRole in the OpenBao bundles.
// Policies are keyed by name, roles by role name.
// A resource whose names disagree is an error, because its external name is
// what adopts the policy or role the Job wrote.
func crossplaneOpenBao(t *testing.T) (map[string]string, map[string]crossplaneRole) {
	t.Helper()
	policies := map[string]string{}
	roles := map[string]crossplaneRole{}
	for _, document := range openbaoDocuments(t) {
		resource := document.resource
		name := document.Metadata.Name
		externalName := document.Metadata.Annotations["crossplane.io/external-name"]
		switch {
		case document.Kind == "Policy" && strings.HasPrefix(document.APIVersion, "vault.vault.m.upbound.io/"):
			if document.Spec.ForProvider.Name != name || externalName != name {
				t.Fatalf("%s: Policy %s must use its own name as forProvider.name and as its external name", resource, name)
			}
			if !leavesDelete(document) {
				t.Fatalf("%s: Policy %s must leave Delete out of its management policies", resource, name)
			}
			if _, twice := policies[name]; twice {
				t.Fatalf("Policy %s is declared twice", name)
			}
			policy := document.Spec.ForProvider.Policy
			if name == "flux-sops-canary-decrypt" &&
				strings.Join(strings.Fields(policy), " ") != `path "flux-sops/decrypt/canary" { capabilities = ["update"] }` {
				t.Fatalf("%s: the Flux canary login must only decrypt with the canary key", resource)
			}
			policies[name] = policy
		case document.Kind == "AuthBackendRole" && strings.HasPrefix(document.APIVersion, "kubernetes.vault.m.upbound.io/"):
			forProvider := document.Spec.ForProvider
			if forProvider.RoleName != name || externalName != roleExternalNamePrefix+name || forProvider.Backend != "kubernetes" {
				t.Fatalf("%s: AuthBackendRole %s must use its own name as roleName, the kubernetes backend, and %s%s as its external name", resource, name, roleExternalNamePrefix, name)
			}
			if !leavesDelete(document) {
				t.Fatalf("%s: AuthBackendRole %s must leave Delete out of its management policies", resource, name)
			}
			if _, twice := roles[name]; twice {
				t.Fatalf("AuthBackendRole %s is declared twice", name)
			}
			roles[name] = crossplaneRole{
				ServiceAccounts: forProvider.BoundServiceAccountNames,
				Namespaces:      forProvider.BoundServiceAccountNamespaces,
				Policies:        forProvider.TokenPolicies,
			}
		}
	}
	if len(policies) == 0 {
		t.Fatal("no Crossplane-managed OpenBao policy was read")
	}
	if len(roles) == 0 {
		t.Fatal("no Crossplane-managed Kubernetes sign-in role was read")
	}
	return policies, roles
}

// crossplaneSecretsEngines reads the secrets engines Crossplane manages in
// OpenBao: each Mount, and each database connection and static role inside a
// managed mount, and each Transit key. It returns the managed mount paths and every OpenBao path
// the provider writes for them: a mount and its tune path, a connection's
// config path, a static role's path, a Transit key and its config path. Each external name must be that path, so
// it adopts what the Job wrote, and none may claim Delete: deleting a mount
// deletes every role in it.
func crossplaneSecretsEngines(t *testing.T) (map[string]bool, []string) {
	t.Helper()
	mounts := map[string]bool{}
	var paths []string
	backends := map[string]string{}
	connections := map[string]bool{}
	databases := map[string]string{}
	for _, document := range openbaoDocuments(t) {
		forProvider := document.Spec.ForProvider
		externalName := document.Metadata.Annotations["crossplane.io/external-name"]
		var path string
		switch {
		case document.Kind == "Mount" && strings.HasPrefix(document.APIVersion, "vault.vault.m.upbound.io/"):
			if forProvider.Path == "" || strings.Contains(forProvider.Path, "/") || externalName != forProvider.Path {
				t.Fatalf("%s: Mount %s must name one path segment and use it as its external name", document.resource, document.Metadata.Name)
			}
			mounts[forProvider.Path] = true
			path = "sys/mounts/" + forProvider.Path
			paths = append(paths, path+"/tune")
		case document.Kind == "SecretBackendConnection" && strings.HasPrefix(document.APIVersion, "database.vault.m.upbound.io/"):
			path = forProvider.Backend + "/config/" + forProvider.Name
			backends[document.resource] = forProvider.Backend
			connections[forProvider.Backend+"/"+forProvider.Name] = true
		case document.Kind == "SecretBackendStaticRole" && strings.HasPrefix(document.APIVersion, "database.vault.m.upbound.io/"):
			path = forProvider.Backend + "/static-roles/" + forProvider.Name
			backends[document.resource] = forProvider.Backend
			databases[document.resource] = forProvider.Backend + "/" + forProvider.DBName
		case isKind(document, "transit", "SecretBackendKey"):
			path = forProvider.Backend + "/keys/" + forProvider.Name
			paths = append(paths, path+"/config")
			backends[document.resource] = forProvider.Backend
			if path == "flux-sops/keys/canary" &&
				(forProvider.Type != "aes256-gcm96" || forProvider.AutoRotatePeriod != 2592000 ||
					forProvider.MinDecryptionVersion != 1 || forProvider.DeletionAllowed ||
					forProvider.Exportable || forProvider.AllowPlaintextBackup) {
				t.Fatalf("%s: Flux SOPS canary key must rotate every 30 days, retain prior versions and forbid deletion and export", document.resource)
			}
		case isKind(document, "vault", "Policy"), isKind(document, "kubernetes", "AuthBackendRole"),
			isKind(document, "jwt", "AuthBackend"), isKind(document, "jwt", "AuthBackendRole"):
			// crossplaneOpenBao and crossplaneSignInMethods read these.
			continue
		case strings.Contains(document.APIVersion, ".vault.m.upbound.io/"), strings.Contains(document.APIVersion, ".vault.upbound.io/"):
			// Namespaced kinds this check does not read, and every
			// cluster-scoped kind, which the platform does not use.
			t.Fatalf("%s: %s %s is a kind this check does not read; teach it the OpenBao path the kind writes", document.resource, document.Kind, document.Metadata.Name)
		default:
			continue
		}
		if document.Kind != "Mount" && (forProvider.Name != document.Metadata.Name || externalName != path) {
			t.Fatalf("%s: %s %s must use its own name and %s as its external name", document.resource, document.Kind, document.Metadata.Name, path)
		}
		if !leavesDelete(document) {
			t.Fatalf("%s: %s %s must leave Delete out of its management policies", document.resource, document.Kind, document.Metadata.Name)
		}
		if slices.Contains(paths, path) {
			t.Fatalf("%s is declared twice", path)
		}
		paths = append(paths, path)
	}
	for resource, backend := range backends {
		if !mounts[backend] {
			t.Fatalf("%s: its mount %q is not a managed Mount", resource, backend)
		}
	}
	for resource, database := range databases {
		if !connections[database] {
			t.Fatalf("%s: its connection %q is not a managed SecretBackendConnection", resource, database)
		}
	}
	if len(mounts) == 0 {
		t.Fatal("no Crossplane-managed secrets engine was read")
	}
	return mounts, paths
}

// createReadUpdate is what the provider's token may do on a path it manages.
var createReadUpdate = []string{"create", "read", "update"}

// crossplaneSignInMethods reads the JWT and OIDC sign-in methods Crossplane
// manages in OpenBao, and the roles in them. It returns the managed method
// paths, each method role's policies keyed by its path, and the capabilities
// the provider needs on every OpenBao path it touches for them.
//
// A method is read at `sys/mounts/auth/<path>`, tuned at
// `sys/mounts/auth/<path>/tune` and configured at `auth/<path>/config`.
// Enabling it again, if it is ever gone, takes update and `sudo` on
// `sys/auth/<path>`. Each external name must be the path the Job wrote, so it
// adopts it, and none may claim Delete: disabling a method deletes its roles.
func crossplaneSignInMethods(t *testing.T) (map[string]bool, map[string][]string, map[string][]string) {
	t.Helper()
	methods := map[string]bool{}
	rolePolicies := map[string][]string{}
	capabilities := map[string][]string{}
	add := func(path string, granted []string) {
		if _, twice := capabilities[path]; twice {
			t.Fatalf("%s is declared twice", path)
		}
		capabilities[path] = granted
	}
	backends := map[string]string{}
	for _, document := range openbaoDocuments(t) {
		forProvider := document.Spec.ForProvider
		name := document.Metadata.Name
		externalName := document.Metadata.Annotations["crossplane.io/external-name"]
		switch {
		case isKind(document, "jwt", "AuthBackend"):
			path := forProvider.Path
			if path == "" || strings.Contains(path, "/") || externalName != path || name != path {
				t.Fatalf("%s: AuthBackend %s must name one path segment and use it as its name and its external name", document.resource, name)
			}
			if forProvider.Type != "oidc" && forProvider.Type != "jwt" {
				t.Fatalf("%s: AuthBackend %s must be of type oidc or jwt, not %q", document.resource, name, forProvider.Type)
			}
			methods[path] = true
			add("sys/auth/"+path, []string{"update", "sudo"})
			add("sys/mounts/auth/"+path, []string{"read"})
			add("sys/mounts/auth/"+path+"/tune", createReadUpdate)
			add("auth/"+path+"/config", createReadUpdate)
		case isKind(document, "jwt", "AuthBackendRole"):
			roleName := name
			if forProvider.Backend == "flux-sops" {
				// Flux derives the login role as namespace_account, while the
				// Kubernetes managed resource needs a DNS-compatible name.
				roleName = "flux-system_flux-sops-canary"
				if name != "flux-system-flux-sops-canary" || forProvider.RoleType != "jwt" ||
					forProvider.BoundSubject != "system:serviceaccount:flux-system:flux-sops-canary" ||
					!slices.Equal(forProvider.BoundAudiences, []string{"https://openbao-arc.openbao.svc.cluster.local:8204"}) ||
					forProvider.UserClaim != "sub" || forProvider.TokenType != "batch" ||
					!forProvider.TokenNoDefaultPolicy || forProvider.TokenTTL != 120 || forProvider.TokenMaxTTL != 120 ||
					!slices.Equal(forProvider.TokenPolicies, []string{"flux-sops-canary-decrypt"}) {
					t.Fatalf("%s: the Flux canary login must bind its exact workload, audience and short-lived decrypt policy", document.resource)
				}
			}
			path := "auth/" + forProvider.Backend + "/role/" + roleName
			if forProvider.RoleName != roleName || forProvider.Backend == "" || externalName != path {
				t.Fatalf("%s: AuthBackendRole %s must use %s as roleName and %s as its external name", document.resource, name, roleName, path)
			}
			if len(forProvider.TokenPolicies) == 0 {
				t.Fatalf("%s: AuthBackendRole %s must carry a policy", document.resource, name)
			}
			backends[document.resource] = forProvider.Backend
			rolePolicies[path] = forProvider.TokenPolicies
			add(path, createReadUpdate)
		default:
			continue
		}
		if !leavesDelete(document) {
			t.Fatalf("%s: %s %s must leave Delete out of its management policies", document.resource, document.Kind, name)
		}
	}
	for resource, backend := range backends {
		if !methods[backend] {
			t.Fatalf("%s: its sign-in method %q is not a managed AuthBackend", resource, backend)
		}
	}
	if len(methods) == 0 {
		t.Fatal("no Crossplane-managed sign-in method was read")
	}
	return methods, rolePolicies, capabilities
}

// commandPosition matches the start of an OpenBao CLI command (`bao`, or its
// `vault` alias) wherever the shell would run one: at the start of a line,
// after `;`, `&&`, `||`, `|`, `(`, `$(`, `{` or a backtick, after `if`,
// `elif`, `then`, `else`, `do`, `while`, `until` or `!`, after `command`,
// `exec` or `env`, and after variable assignments such as `VAR=x bao`,
// `BAO_ADDR="$(addr 0)" bao` or `X=$(addr 0) bao`. A command inside a comment
// or a quoted string does not match.
const commandPosition = `(?m)(?:^|[;&|({` + "`" + `])\s*(?:(?:if|elif|then|else|do|while|until|!|command|exec|env)\s+)*(?:[A-Za-z_][A-Za-z0-9_]*=(?:"[^"]*"|'[^']*'|\$\([^)]*\)|\S)*\s+)*(?:bao|vault)\s+`

// pathStart matches where a path named in a command starts: the start of the
// arguments, whitespace, a quote or `=`, and then an optional leading slash,
// which the CLI drops.
const pathStart = `(?:^|[\s"'=])/?`

// pathEnd matches where a path named in a command ends: a slash, a quote,
// whitespace, a shell separator or the end of the line.
const pathEnd = `(?:/|["'\s;&|)}` + "`" + `]|$)`

// shellWords splits a command's arguments into words as the shell does, as
// far as these scans need: at whitespace outside quotes, with the quotes
// removed and a backslash outside single quotes taking the next character
// literally, up to a word that starts outside quotes with a shell separator
// or a comment. A `#` or separator inside quotes or inside a word does not
// end the scan, so a later command on the line is read too, which only
// widens what is refused.
func shellWords(arguments string) []string {
	var words []string
	var word strings.Builder
	inWord, escaped := false, false
	var quote rune
	for _, r := range arguments {
		switch {
		case escaped:
			word.WriteRune(r)
			escaped = false
		case r == '\\' && quote != '\'':
			escaped, inWord = true, true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote, inWord = r, true
		case r == ' ' || r == '\t':
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
		case !inWord && strings.ContainsRune(";&|)}#", r):
			return words
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	if inWord {
		words = append(words, word.String())
	}
	return words
}

// operands returns a command's words that are not flags, and the value of a
// `-path` or `--path` flag, without the leading slash the CLI drops. A flag
// value given after a space is kept as an operand, which only widens what is
// read.
func operands(arguments string) []string {
	var found []string
	for _, word := range shellWords(arguments) {
		if strings.HasPrefix(word, "-") {
			flag := strings.TrimLeft(word, "-")
			if !strings.HasPrefix(flag, "path=") {
				continue
			}
			word = strings.TrimPrefix(flag, "path=")
		}
		found = append(found, strings.TrimPrefix(word, "/"))
	}
	return found
}

// variableSignInPath and variableMountPath match a path under a sign-in
// method or a mount that the shell completes from a variable, anywhere in a
// command's arguments, `from=` and `to=` values included.
var (
	variableSignInPath = regexp.MustCompile(pathStart + `(?:sys/(?:mounts/)?)?auth/[^\s;&|)}` + "`" + `]*\$`)
	variableMountPath  = regexp.MustCompile(pathStart + `sys/mounts/[^\s;&|)}` + "`" + `]*\$|\bsys/remount\b.*\b(?:from|to)=["']?\$`)
)

// variableTarget reports whether the shell completes a command's target from
// a variable, so which method or mount it names is unknown until the Job
// runs: an operand that starts with a variable, a variable in any operand of
// `auth` or `secrets` enable, tune, disable or move, or a variable inside a
// path the given pattern matches. A variable in a value or a flag, such as
// `ttl="$ttl"`, is not a target.
func variableTarget(subcommand, arguments string, inside *regexp.Regexp) bool {
	for _, operand := range operands(arguments) {
		if strings.HasPrefix(operand, "$") ||
			(subcommand != "write" && subcommand != "delete" && strings.Contains(operand, "$")) {
			return true
		}
	}
	return inside.MatchString(arguments)
}

// jobSignInCommands returns every command in command position that enables,
// tunes, disables, moves or writes one of the given sign-in methods or a path
// inside it, so a method Crossplane manages keeps one writer. A sign-in path
// or `bao auth` argument completed from a variable is returned too, because it
// could name any method. A command continued with a backslash is read whole.
func jobSignInCommands(configuration string, methods map[string]bool) []string {
	configuration = strings.ReplaceAll(configuration, "\\\n", " ")
	command := regexp.MustCompile(commandPosition + `(write|delete|auth\s+(?:enable|tune|disable|move))\b(.*)$`)
	var found []string
	for _, match := range command.FindAllStringSubmatch(configuration, -1) {
		if variableTarget(strings.Fields(match[1])[0], match[2], variableSignInPath) {
			found = append(found, strings.TrimSpace(match[0]))
			continue
		}
		for method := range methods {
			quoted := regexp.QuoteMeta(method)
			// A path that names the method, in any API spelling.
			named := pathStart + `(?:sys/(?:mounts/)?)?auth/` + quoted + pathEnd
			if strings.HasPrefix(match[1], "auth") {
				// `bao auth enable oidc`, `-path=oidc`, `bao auth tune oidc/`.
				named += `|` + pathStart + quoted + pathEnd
			}
			if regexp.MustCompile(named).MatchString(match[2]) {
				found = append(found, strings.TrimSpace(match[0]))
				break
			}
		}
	}
	return found
}

func TestJobSignInCommandsFindsEveryCommandOnAManagedMethod(t *testing.T) {
	methods := map[string]bool{"oidc": true}
	for _, written := range []string{
		"  bao auth enable oidc\n",
		"  bao auth enable -path=oidc oidc\n",
		"  if bao write auth/oidc/config \\\n    oidc_client_id=\"public-client\"; then\n",
		"  bao write auth/oidc/role/admin - <<'OIDC_ROLE_JSON'\n",
		"  bao auth tune -listing-visibility=unauth oidc/\n",
		"  bao auth disable oidc\n",
		"  bao write sys/auth/oidc type=oidc\n",
		"  bao write sys/mounts/auth/oidc/tune listing_visibility=hidden\n",
		"  bao delete auth/oidc/role/admin\n",
		"  OUT=$(bao write auth/oidc/config oidc_client_id=x)\n",
		"  true && bao auth enable oidc\n",
		"  BAO_TOKEN=x bao auth tune -listing-visibility=unauth oidc/\n",
		"  vault write auth/oidc/role/admin user_claim=email\n",
		"  for i in 1; do bao auth disable oidc; done\n",
		"  until bao write auth/oidc/config oidc_client_id=x; do sleep 1; done\n",
		"  while ! bao auth enable oidc; do sleep 1; done\n",
		"  if true; then :; else bao auth enable oidc; fi\n",
		"  { bao auth disable oidc; }\n",
		"  bao write /auth/oidc/config oidc_client_id=x\n",
		"  bao write \"auth/$m/config\" oidc_client_id=x\n",
		"  bao auth disable \"$m\"\n",
		"  env BAO_TOKEN=x bao auth enable oidc\n",
		"  command bao auth enable oidc\n",
		"  BAO_ADDR=\"$(addr 0)\" bao auth disable oidc\n",
		"  BAO_ADDR=\"$(addr \"$1\")\" bao write auth/oidc/config x=y\n",
		"  for p in auth/oidc/config; do bao write \"$p\" x=y; done\n",
		"  bao write -header=\"X-A: b\" \"auth/$m/config\" x=y\n",
		"  bao write -format json \"auth/$m/config\" x=y\n",
		"  bao write sys/remount from=\"auth/$m\" to=auth/x\n",
		"  bao auth enable --path=\"$p\" jwt\n",
		"  bao delete -format json \"sys/auth/$m\"\n",
		"  X=$(addr 0) bao write auth/oidc/config x=y\n",
		"  bao auth enable -description=\"team #1\" -path=\"$p\" jwt\n",
		"  bao write -header=\"X-Note: #1\" \"auth/$m/config\" x=y\n",
		"  bao auth tune -description='a; b' \"$m\"\n",
		"  bao write -header=\"a \\\" b\" \"$p\" x=y\n",
		"  bao auth enable -description=it\\'s -path=\"$p\" jwt\n",
	} {
		if found := jobSignInCommands(written, methods); len(found) != 1 {
			t.Errorf("%q: want one command on the oidc method, got %v", written, found)
		}
	}
	for _, other := range []string{
		"  bao auth enable kubernetes\n",
		"  bao write auth/kubernetes/role/oidc-reader ttl=1h\n",
		"  bao write auth/kubernetes/config kubernetes_host=https://oidc.example\n",
		"  # bao write auth/oidc/config\n",
		"  if ! bao auth list -format=json | grep -q '\"oidc/\"'; then\n",
		"  bao write auth/oidcs/config x=y\n",
		"  bao policy write infra-oidc-readonly - <<'POLICY'\n",
		"  bao write secret/data/infrastructure/oidc/dex client-secret=x\n",
		"  echo \"bao write auth/oidc/config\"\n",
		"  kubao write auth/oidc/config x=y\n",
		"  bao auth tune -default-lease-ttl=\"$ttl\" kubernetes/\n",
		"  bao write auth/kubernetes/config kubernetes_host=\"$KUBERNETES_HOST\"\n",
		"  unseal_pod() { printf '%s' \"$2\" | BAO_ADDR=\"$(addr \"$1\")\" bao write sys/unseal key=- >/dev/null; }\n",
		"  bao write auth/kubernetes/config x=y # $note\n",
	} {
		if found := jobSignInCommands(other, methods); len(found) != 0 {
			t.Errorf("%q: want no command on the oidc method, got %v", other, found)
		}
	}
}

// jobEngineCommands returns every command in command position that enables,
// tunes, disables, moves, deletes or writes inside one of the given mounts,
// including through `sys/mounts/<mount>` and `sys/remount`, so a mount
// Crossplane manages keeps one writer. A command continued with a backslash
// is read whole.
func jobEngineCommands(configuration string, mounts map[string]bool) []string {
	configuration = strings.ReplaceAll(configuration, "\\\n", " ")
	command := regexp.MustCompile(commandPosition + `(write|delete|secrets\s+(?:enable|tune|disable|move))\b(.*)$`)
	var found []string
	for _, match := range command.FindAllStringSubmatch(configuration, -1) {
		if variableTarget(strings.Fields(match[1])[0], match[2], variableMountPath) {
			found = append(found, strings.TrimSpace(match[0]))
			continue
		}
		for mount := range mounts {
			named := regexp.MustCompile(`(?:` + pathStart + `|sys/mounts/)` + regexp.QuoteMeta(mount) + pathEnd)
			if named.MatchString(match[2]) {
				found = append(found, strings.TrimSpace(match[0]))
				break
			}
		}
	}
	return found
}

func TestJobEngineCommandsFindsEveryCommandInAManagedMount(t *testing.T) {
	mounts := map[string]bool{"database": true}
	for _, written := range []string{
		"  bao secrets enable database\n",
		"  if ! bao secrets enable -path=database database; then\n",
		"  bao write database/config/umami-postgres \\\n",
		"    elif bao write \"database/static-roles/umami-$COLOUR\" \\\n",
		"  bao secrets tune -max-lease-ttl=1h database/\n",
		"  bao delete sys/mounts/database\n",
		"  bao write sys/mounts/database/tune max_lease_ttl=1h\n",
		"  bao write sys/remount from=database to=db\n",
		"  bao write \\\n    database/config/umami-postgres plugin_name=postgresql-database-plugin\n",
		"  OUT=$(bao write database/config/umami-postgres x=y)\n",
		"  true && bao secrets enable database\n",
		"  BAO_TOKEN=x bao delete sys/mounts/database\n",
		"  vault write database/static-roles/umami x=y\n",
		"  until bao write database/config/umami-postgres x=y; do sleep 1; done\n",
		"  if true; then :; else bao secrets enable database; fi\n",
		"  { bao secrets disable database; }\n",
		"  bao write /database/config/umami-postgres x=y\n",
		"  bao delete /sys/mounts/database\n",
		"  BAO_ADDR=\"$(addr 0)\" bao write database/config/umami-postgres x=y\n",
		"  bao write \"$mount/config/umami-postgres\" x=y\n",
		"  bao secrets disable \"$m\"\n",
		"  bao delete \"sys/mounts/$m\"\n",
		"  bao write -format json \"$mount/config/umami-postgres\" x=y\n",
		"  bao write -header=\"A: b\" \"$m/config/x\" y=z\n",
		"  bao write sys/remount from=\"$m\" to=x\n",
		"  bao secrets enable -description=\"team #1\" -path=\"$m\" kv\n",
		"  bao write -header=\"X-Note: #1\" \"$m/config/x\" y=z\n",
		"  bao secrets enable -description=it\\'s -path=\"$m\" kv\n",
	} {
		if found := jobEngineCommands(written, mounts); len(found) != 1 {
			t.Errorf("%q: want one command in the database mount, got %v", written, found)
		}
	}
	for _, other := range []string{
		"  bao secrets enable -path=secret -version=2 kv\n",
		"  bao write auth/kubernetes/role/database-reader ttl=1h\n",
		"  # bao write database/config/umami-postgres\n",
		"  if ! bao secrets list -format=json | grep -q '\"database/\"'; then\n",
		"  bao write sys/mounts/databases type=kv\n",
		"  bao delete sys/mounts/secret\n",
		"  echo \"bao write database/config/umami-postgres\"\n",
		"  bao write secret/data/infrastructure/database x=y\n",
		"  bao secrets tune -max-lease-ttl=\"$ttl\" secret/\n",
		"  bao write secret/data/infrastructure/oidc value=\"$v\"\n",
	} {
		if found := jobEngineCommands(other, mounts); len(found) != 0 {
			t.Errorf("%q: want no command in the database mount, got %v", other, found)
		}
	}
}

// policyCapabilities reads the capabilities of every path in the HCL policy
// the configuration writes under name. A path whose block holds anything but
// its capabilities, or a path declared twice, is an error, so no capability
// goes unread.
func policyCapabilities(configuration, name string) (map[string][]string, error) {
	start := regexp.MustCompile(`(?m)^\s*bao policy write ` + regexp.QuoteMeta(name) + ` - <<'?([A-Z_]+)'?$`).FindStringSubmatchIndex(configuration)
	if start == nil {
		return nil, errors.New("policy " + name + " is not written")
	}
	rest := configuration[start[1]:]
	end := regexp.MustCompile(`(?m)^\s*` + configuration[start[2]:start[3]] + `\s*$`).FindStringIndex(rest)
	if end == nil {
		return nil, errors.New("policy " + name + " does not end")
	}
	body := rest[:end[0]]
	capabilities := map[string][]string{}
	block := regexp.MustCompile(`(?m)^\s*path\s+"([^"]+)"\s*\{\s*capabilities\s*=\s*\[([^\]]*)\]\s*\}`)
	for _, found := range block.FindAllStringSubmatch(body, -1) {
		var granted []string
		for _, capability := range strings.Split(found[2], ",") {
			granted = append(granted, strings.Trim(strings.TrimSpace(capability), `"`))
		}
		capabilities[found[1]] = granted
	}
	if paths := len(regexp.MustCompile(`(?m)^\s*path\s+"`).FindAllString(body, -1)); paths == 0 || paths != len(capabilities) {
		return nil, errors.New("policy " + name + ": the capabilities of some of its paths were not read")
	}
	return capabilities, nil
}

func TestPolicyCapabilitiesReadsEveryPath(t *testing.T) {
	capabilities, err := policyCapabilities("  bao policy write p - <<'POLICY'\n"+
		"    path \"a\" {\n      capabilities = [\"create\", \"read\", \"update\"]\n    }\n"+
		"    path \"b\" {\n      capabilities = [\"read\", \"delete\"]\n    }\n"+
		"  POLICY\n", "p")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(capabilities["a"], []string{"create", "read", "update"}) || !slices.Equal(capabilities["b"], []string{"read", "delete"}) {
		t.Errorf("want each path's capabilities, got %v", capabilities)
	}
	for name, unreadable := range map[string]string{
		"a block with more than capabilities": "  bao policy write p - <<'POLICY'\n    path \"a\" {\n      capabilities = [\"read\"]\n      allowed_parameters = {}\n    }\n  POLICY\n",
		"a path declared twice":               "  bao policy write p - <<'POLICY'\n    path \"a\" {\n      capabilities = [\"read\"]\n    }\n    path \"a\" {\n      capabilities = [\"sudo\"]\n    }\n  POLICY\n",
		"an unterminated policy":              "  bao policy write p - <<'POLICY'\n    path \"a\" {\n      capabilities = [\"read\"]\n    }\n",
		"no policy":                           "  bao policy write q - <<'POLICY'\n  POLICY\n",
	} {
		if _, err := policyCapabilities(unreadable, "p"); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// jobRoleWrites reads the name of every Kubernetes sign-in role the Job writes.
// A role whose name the shell builds from a variable is an error: it could be
// any role, so the scan could not tell which ones the Job owns.
func jobRoleWrites(configuration string) (map[string]bool, error) {
	write := regexp.MustCompile(`(?m)^\s*bao write(?:\s+-\S+)*\s+"?auth/kubernetes/role/([^"\s]+)"?`)
	roles := map[string]bool{}
	for _, match := range write.FindAllStringSubmatch(configuration, -1) {
		if strings.Contains(match[1], "$") {
			return nil, errors.New("the Job writes the role " + match[1] + ", whose name comes from a variable")
		}
		roles[match[1]] = true
	}
	// Counted in command position, so a comment naming the path is not one.
	if written := len(regexp.MustCompile(`(?m)^\s*bao write(?:\s+-\S+)*\s+"?auth/kubernetes/role/`).FindAllString(configuration, -1)); written != len(roles) {
		return nil, errors.New("the Job writes a Kubernetes sign-in role the scan did not read, or one role twice")
	}
	return roles, nil
}

func TestJobRoleWritesReadsEveryRoleAndRefusesVariables(t *testing.T) {
	roles, err := jobRoleWrites("  bao write auth/kubernetes/role/one \\\n    ttl=1h\n" +
		"  bao write auth/kubernetes/role/two - <<'TWO'\n  {}\n  TWO\n" +
		"  bao write -format=json auth/kubernetes/role/three ttl=1h\n" +
		"  # bao write auth/kubernetes/role/comment\n")
	if err != nil {
		t.Fatal(err)
	}
	if !hasExactly(roles, "one", "two", "three") {
		t.Errorf("want roles one, two and three, got %v", roles)
	}
	for name, unreadable := range map[string]string{
		"a role named by a variable": "  bao write \"auth/kubernetes/role/app-$env\" - <<ROLE\n  ROLE\n",
		"a role written twice":       "  bao write auth/kubernetes/role/one ttl=1h\n  bao write auth/kubernetes/role/one ttl=2h\n",
	} {
		if _, err := jobRoleWrites(unreadable); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func hasExactly(got map[string]bool, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for _, name := range want {
		if !got[name] {
			return false
		}
	}
	return true
}

// The provider's token may change exactly the policies, sign-in roles and
// secrets engines Crossplane manages: each policy by name under both API
// paths, each role by name, each engine object by path, and nothing else, so
// it can never rewrite its own grant or the roles that sign in ESO and
// Crossplane. One missing from the grant would never sync. The Job no longer
// writes any of them, so each has one writer.
func TestCrossplaneMayChangeExactlyTheManagedPoliciesAndRoles(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repositoryRoot(), "k8s/bases/infrastructure/openbao/config/job.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	grants, err := policyGrants(string(data))
	if err != nil {
		t.Fatal(err)
	}
	jobRoles, err := jobRoleWrites(string(data))
	if err != nil {
		t.Fatal(err)
	}
	managed, roles := crossplaneOpenBao(t)
	mounts, enginePaths := crossplaneSecretsEngines(t)
	methods, methodRolePolicies, methodCapabilities := crossplaneSignInMethods(t)

	var want []string
	for name := range managed {
		want = append(want, "sys/policy/"+name, "sys/policies/acl/"+name)
	}
	for name := range roles {
		want = append(want, roleExternalNamePrefix+name)
	}
	want = append(want, enginePaths...)
	for path := range methodCapabilities {
		want = append(want, path)
	}
	var got []string
	writtenByJob := map[string]bool{}
	for found := range grants {
		writtenByJob[found.policy] = true
		if found.policy == "openbao-crossplane" {
			got = append(got, found.path)
		}
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("openbao-crossplane must grant exactly the managed policies and roles.\n got: %v\nwant: %v", got, want)
	}
	// Each path is created, read and updated, never deleted or listed: no
	// managed resource claims Delete. The one exception is a sign-in method's
	// own two paths, which crossplaneSignInMethods names: `sudo` only where
	// enabling the method needs it.
	capabilities, err := policyCapabilities(string(data), "openbao-crossplane")
	if err != nil {
		t.Fatal(err)
	}
	for path, granted := range capabilities {
		expected := createReadUpdate
		if method, ok := methodCapabilities[path]; ok {
			expected = method
		}
		if !slices.Equal(granted, expected) {
			t.Errorf("openbao-crossplane must grant exactly %v on %s, not %v", expected, path, granted)
		}
	}

	for name := range managed {
		if writtenByJob[name] {
			t.Errorf("both the Job and Crossplane write policy %s", name)
		}
	}
	for name := range roles {
		if jobRoles[name] {
			t.Errorf("both the Job and Crossplane write role %s", name)
		}
	}
	for _, command := range jobEngineCommands(string(data), mounts) {
		t.Errorf("both the Job and Crossplane write a secrets engine Crossplane manages: %s", command)
	}
	for _, command := range jobSignInCommands(string(data), methods) {
		t.Errorf("both the Job and Crossplane write a sign-in method Crossplane manages: %s", command)
	}
	// A method's role may hand out only a policy something writes, never the
	// provider's own grant.
	for path, policies := range methodRolePolicies {
		for _, policy := range policies {
			if policy == "openbao-crossplane" || policy == "crossplane-token-minter" {
				t.Errorf("role %s must not carry %s", path, policy)
			}
			if _, ok := managed[policy]; !ok && !writtenByJob[policy] {
				t.Errorf("role %s carries policy %s, which nothing writes", path, policy)
			}
		}
	}
	for _, own := range []string{"openbao-crossplane", "crossplane-token-minter"} {
		if _, ok := managed[own]; ok {
			t.Errorf("Crossplane must not manage %s, the grant its own token comes from", own)
		}
	}
	// ESO signs in with these, and Crossplane gets its token through ESO.
	for _, own := range []string{"external-secrets", "crossplane-token-minter"} {
		if _, ok := roles[own]; ok {
			t.Errorf("Crossplane must not manage role %s, which its own token depends on", own)
		}
		if !jobRoles[own] {
			t.Errorf("the Job must keep writing role %s, which Crossplane's token depends on", own)
		}
	}
	// A managed role may hand out only a policy something writes, never the
	// provider's own grant.
	for name, role := range roles {
		if len(role.ServiceAccounts) == 0 || len(role.Namespaces) == 0 || len(role.Policies) == 0 {
			t.Errorf("role %s must bind a service account and a namespace, and carry a policy", name)
		}
		for _, account := range append(slices.Clone(role.ServiceAccounts), role.Namespaces...) {
			if strings.Contains(account, "*") {
				t.Errorf("role %s must bind exact service accounts and namespaces, not %q", name, account)
			}
		}
		for _, policy := range role.Policies {
			if policy == "openbao-crossplane" || policy == "crossplane-token-minter" {
				t.Errorf("role %s must not carry %s", name, policy)
			}
			if _, ok := managed[policy]; !ok && !writtenByJob[policy] {
				t.Errorf("role %s carries policy %s, which nothing writes", name, policy)
			}
		}
	}
}
