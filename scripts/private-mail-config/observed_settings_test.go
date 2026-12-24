package main

import (
	"encoding/json"
	"flag"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const observedSettingsDir = "../../k8s/bases/infrastructure/stalwart/settings"

// observedSettings are the singleton objects the Stalwart provider observes
// (monorepo#5328). The startup apply still writes them.
var observedSettings = []string{
	"Authentication", "Calendar", "DataRetention", "DkimReportSettings", "DmarcReportSettings",
	"DsnReportSettings", "Encryption", "Http", "Imap", "MtaExtensions",
	"MtaOutboundStrategy", "MtaStageAuth", "MtaStageData", "MtaStageEhlo",
	"MtaStageMail", "MtaStageRcpt", "MtaSts", "Security", "SenderAuth", "SieveSystemInterpreter",
	"SieveUserInterpreter", "SpamClassifier", "SpamPyzor", "SpamSettings",
	"SpfReportSettings", "SystemSettings", "TlsReportSettings",
}

// observedLists are the types with several objects the provider observes, each
// with the property its Settings find an object by, where a dot looks inside a
// property. Every object the startup apply declares of these types needs a
// Setting.
var observedLists = map[string]string{
	"Account": "name", "Application": "description", "Certificate": "certificate.filePath",
	"Directory": "description", "Domain": "name",
	"MtaInboundThrottle": "description", "MtaRoute": "name", "MtaTlsStrategy": "name",
	"NetworkListener": "name", "OAuthClient": "clientId", "SieveSystemScript": "name",
	"Tracer": "@type",
}

type settingManifest struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Namespace   string            `json:"namespace"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		ManagementPolicies []string `json:"managementPolicies"`
		ForProvider        struct {
			Object     string            `json:"object"`
			Match      map[string]string `json:"match"`
			Value      map[string]any    `json:"value"`
			References []struct {
				Property    string            `json:"property"`
				Placeholder string            `json:"placeholder"`
				Object      string            `json:"object"`
				Match       map[string]string `json:"match"`
			} `json:"references"`
			SecretRefs []struct {
				Property string `json:"property"`
				Name     string `json:"name"`
				Key      string `json:"key"`
				Format   string `json:"format"`
			} `json:"secretRefs"`
		} `json:"forProvider"`
	} `json:"spec"`
}

// unobservedProperties are the properties the startup apply sets and a Setting
// leaves out: the server hides a password, so the provider cannot compare it.
var unobservedProperties = map[string][]string{
	"MtaRoute": {"authSecret"},
}

// plannedAccounts returns what the startup apply declares for each account, by
// settingKey, on a server that has them all. A later update of an account
// replaces the properties it names.
func plannedAccounts(t *testing.T, v inputs) map[string]map[string]any {
	t.Helper()
	v.accountIDs = maps.Clone(v.accountIDs)
	for _, name := range []string{v.Administrator, v.Maintainer, v.Agent, portalBookingName, bookkeeperSandboxName} {
		if v.accountIDs[name] == "" {
			v.accountIDs[name] = "id-" + name
		}
	}
	plan, err := render(v)
	if err != nil {
		t.Fatal(err)
	}
	ops, err := planOperations(plan)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]map[string]any{}
	for _, op := range ops {
		if op.Object != "Account" {
			continue
		}
		if op.Type != "update" || op.ID == "" {
			t.Fatalf("the startup apply has a %s of accounts, want only updates", op.Type)
		}
		if byID[op.ID] == nil {
			byID[op.ID] = map[string]any{}
		}
		maps.Copy(byID[op.ID], op.Value)
	}
	accounts := map[string]map[string]any{}
	for name, id := range v.accountIDs {
		if byID[id] == nil {
			t.Fatalf("the startup apply does not declare the account with ID %s", id)
		}
		accounts[settingKey("Account", name)] = byID[id]
	}
	return accounts
}

// textAt returns the text at a dotted path, or "" if there is none.
func textAt(value map[string]any, path string) string {
	first, rest, nested := strings.Cut(path, ".")
	if inner, ok := value[first].(map[string]any); nested && ok {
		return textAt(inner, rest)
	}
	text, _ := value[path].(string)
	return text
}

// setTextAt sets the text at a dotted path, making the objects it is in. It
// reports false, and changes nothing there, if value already holds another.
func setTextAt(value map[string]any, path, text string) bool {
	first, rest, nested := strings.Cut(path, ".")
	held, found := value[first]
	if !nested {
		if found && held != any(text) {
			return false
		}
		value[first] = text
		return true
	}
	if !found {
		held = map[string]any{}
		value[first] = held
	}
	inner, ok := held.(map[string]any)
	return ok && setTextAt(inner, rest, text)
}

// A match never hides a value that contradicts it.
func TestAMatchCannotReplaceAValue(t *testing.T) {
	for path, want := range map[string]bool{
		"protocol": false, "useTls": false, "certificate.filePath": false, "protocol.name": false,
		"name": true, "certificate.@type": true, "privateKey.filePath": true,
	} {
		value := map[string]any{"protocol": "smtp", "useTls": true, "certificate": map[string]any{"@type": "File", "filePath": "/other"}}
		if got := setTextAt(value, path, "File"); got != want {
			t.Errorf("setTextAt(%q) = %t, want %t", path, got, want)
		}
	}
}

// settingKey names a Setting's object: the type, and for one of several objects
// what its match says.
func settingKey(object, match string) string { return object + "/" + match }

// planned returns what the startup apply declares, by settingKey for the
// types in observedLists and by type for a singleton, and the name each object
// of those types has within the plan, which "#name" refers to.
func planned(ops map[string]operation) (values map[string]map[string]any, names map[string]string) {
	values, names = map[string]map[string]any{}, map[string]string{}
	for object, op := range ops {
		property, list := observedLists[object]
		if !list {
			if op.Type == "update" {
				values[object] = op.Value
			}
			continue
		}
		for name, item := range op.Value {
			value, _ := item.(map[string]any)
			match := textAt(value, property)
			values[settingKey(object, match)], names[settingKey(object, match)] = value, name
		}
	}
	return values, names
}

// declared returns the key and every property of a Setting: its value, what it
// matches on and what it refers to, written as the startup apply writes it.
func declared(t *testing.T, path string, manifest settingManifest, names, accountIDs, secrets map[string]string) (string, map[string]any) {
	t.Helper()
	p := manifest.Spec.ForProvider
	key, value := p.Object, map[string]any{}
	for property, v := range p.Value {
		value[property] = v
	}
	if p.Match != nil {
		property := observedLists[p.Object]
		if p.Match[property] == "" {
			t.Errorf("%s: match = %v, want %q", path, p.Match, property)
		}
		key = settingKey(p.Object, p.Match[property])
		for matched, text := range p.Match {
			if !setTextAt(value, matched, text) {
				t.Errorf("%s: value contradicts match %s", path, matched)
			}
		}
	}
	for _, r := range p.SecretRefs {
		text := secrets[r.Name+"/"+r.Key]
		if text == "" {
			t.Errorf("%s: %s comes from a Secret the startup apply does not read", path, r.Property)
		}
		// The provider refuses a property that is set twice.
		if _, both := value[r.Property]; both {
			t.Errorf("%s: value or match also sets %s, which secretRefs fill", path, r.Property)
		}
		value[r.Property] = text
		if r.Format == "JSON" {
			var structured map[string]any
			if err := json.Unmarshal([]byte(text), &structured); err != nil {
				t.Fatalf("%s: %s: %v", path, r.Property, err)
			}
			value[r.Property] = structured
		}
	}
	for _, r := range p.References {
		if r.Placeholder != "" {
			id := ""
			switch r.Object {
			case "Account":
				id = accountIDs[r.Match["name"]]
			case "Domain":
				if name := names[settingKey(r.Object, r.Match["name"])]; name != "" {
					id = "#" + name
				}
			}
			if len(r.Match) != 1 || id == "" {
				t.Errorf("%s: %s refers to a %s the startup apply does not know", path, r.Property, r.Object)
			}
			value[r.Property] = placed(t, path, value[r.Property], r.Placeholder, id)
			continue
		}
		name := names[settingKey(r.Object, r.Match[observedLists[r.Object]])]
		if len(r.Match) != 1 || name == "" {
			t.Errorf("%s: %s refers to a %s the startup apply does not declare", path, r.Property, r.Object)
		}
		// The provider refuses a property that is in both.
		if _, both := value[r.Property]; both {
			t.Errorf("%s: value or match also sets %s, which references fill", path, r.Property)
		}
		value[r.Property] = "#" + name
	}
	return key, value
}

// placed returns value with id in place of placeholder, as the provider does.
func placed(t *testing.T, path string, value any, placeholder, id string) any {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), placeholder) {
		t.Errorf("%s: the placeholder %s is not in the value, so the provider refuses it", path, placeholder)
	}
	var out any
	if err := json.Unmarshal([]byte(strings.ReplaceAll(string(raw), placeholder, id)), &out); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return out
}

// overlay is the production overlay of the mail server.
const overlay = "../../k8s/providers/hetzner/infrastructure/stalwart/"

// load decodes the YAML file at path into v.
func load(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(raw, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

// startupArguments returns the arguments of the startup apply in the manifests
// built for production, with the cluster's ${domain} filled in. Building them
// counts every layer that sets an argument, not only the production overlay.
func startupArguments(t *testing.T, domain string) []string {
	t.Helper()
	built, err := exec.CommandContext(t.Context(), "kubectl", "kustomize", overlay).Output()
	if err != nil {
		t.Fatalf("build %s: %v", overlay, err)
	}
	for _, document := range strings.Split(string(built), "\n---\n") {
		var workload struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Template struct {
					Spec struct {
						InitContainers []struct {
							Name string   `json:"name"`
							Args []string `json:"args"`
						} `json:"initContainers"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
		}
		// Other kinds have other shapes, so only the kind counts until it matches.
		if !strings.Contains("\n"+document, "\nkind: StatefulSet\n") {
			continue
		}
		if err := yaml.Unmarshal([]byte(document), &workload); err != nil {
			t.Fatal(err)
		}
		if workload.Metadata.Name != "private-mail" {
			continue
		}
		for _, container := range workload.Spec.Template.Spec.InitContainers {
			if container.Name == "configure" && len(container.Args) != 0 {
				return strings.Split(strings.ReplaceAll(strings.Join(container.Args, "\n"), "${domain}", domain), "\n")
			}
		}
	}
	t.Fatal("the production manifests give the startup apply no arguments")
	return nil
}

// observedDeployment is the production fixture with the arguments production
// gives the startup apply, and production's ${domain}. The mail domain
// is another one: the parent of the mail server's hostname.
func observedDeployment(t *testing.T) (v inputs, domain string) {
	t.Helper()
	var cluster struct {
		Data struct {
			Domain string `json:"domain"`
		} `json:"data"`
	}
	load(t, "../../k8s/clusters/prod/bootstrap/config-map.yaml", &cluster)
	domain = cluster.Data.Domain
	arguments := startupArguments(t, domain)
	var names deploymentNames
	var proxy proxyOption
	var mailProxy mailProxySourceOption
	f := flag.NewFlagSet("private-mail-config", flag.ContinueOnError)
	names.register(f)
	f.Var(&proxy, "proxy-client-ip", "")
	f.Var(&mailProxy, "mail-proxy-source", "")
	if err := f.Parse(arguments); err != nil || f.NArg() != 0 {
		t.Fatalf("the startup apply's arguments %v: %v", arguments, err)
	}
	v = productionFixture()
	names.apply(&v)
	if proxy.value != nil {
		v.UseProxyClientIP = *proxy.value
	}
	_, v.Domain, _ = strings.Cut(v.Hostname, ".")
	v.mailProxySource, v.nativeOIDCInstalled = mailProxy.value, true
	// The upload rule names the maintainer's account by the ID it has on a
	// server that is set up already.
	v.accountIDs = map[string]string{v.Maintainer: "b1"}
	return v, domain
}

// observedPaths returns the Setting files the kustomization deploys, which
// must be all of them.
func observedPaths(t *testing.T) []string {
	t.Helper()
	var kustomization struct {
		Resources []string `json:"resources"`
	}
	load(t, filepath.Join(observedSettingsDir, "kustomization.yaml"), &kustomization)
	var deployed []string
	for _, resource := range kustomization.Resources {
		if strings.HasPrefix(resource, "setting-") {
			deployed = append(deployed, filepath.Join(observedSettingsDir, resource))
		}
	}
	sort.Strings(deployed)
	files, err := filepath.Glob(filepath.Join(observedSettingsDir, "setting-*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(deployed, files) {
		t.Errorf("the kustomization deploys %v, but the Settings are %v", deployed, files)
	}
	return deployed
}

// The provider's Settings and the startup apply declare the same values. A
// Setting that differs would report drift the server does not have, and one
// that may write could undo the startup apply.
func TestObservedSettingsMatchTheStartupApply(t *testing.T) {
	deployment, domain := observedDeployment(t)
	deployment.MaintainerAliases = []string{"former-a", "former-b"}
	// Production's private settings keep the agent's account without aliases.
	deployment.AgentAliases = []string{}
	aliasesSecret, aliases := renderedAliases(t, deployment.Maintainer, "former-a@"+deployment.Domain+",former-b@"+deployment.Domain)
	plan, names := planned(planObjectsFor(t, deployment))
	filled := strings.NewReplacer("${domain}", domain, "${private_mail_administrator}", deployment.Administrator,
		"${private_mail_agent}", deployment.Agent, "${private_mail_maintainer}", deployment.Maintainer)
	secrets := map[string]string{
		"private-mail-relay/username": deployment.relayUsername,
		aliasesSecret:                 aliases,
	}
	expected := slices.Clone(observedSettings)
	for key := range names {
		expected = append(expected, key)
	}
	for key, value := range plannedAccounts(t, deployment) {
		plan[key], expected = value, append(expected, key)
	}
	sort.Strings(expected)
	var seen []string
	for _, path := range observedPaths(t) {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var manifest settingManifest
		// Flux fills these in on the cluster.
		raw = []byte(filled.Replace(string(raw)))
		if err := yaml.Unmarshal(raw, &manifest); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		object := manifest.Spec.ForProvider.Object
		key, value := declared(t, path, manifest, names, deployment.accountIDs, secrets)
		seen = append(seen, key)
		if manifest.APIVersion != "stalwart.m.crossplane.io/v1alpha1" || manifest.Kind != "Setting" || manifest.Metadata.Namespace != "private-mail" {
			t.Errorf("%s: not a Setting in private-mail", path)
		}
		if manifest.Metadata.Annotations["crossplane.io/external-name"] != object {
			t.Errorf("%s: the external name must be the object, or the provider creates instead of adopting", path)
		}
		// A Setting may write what the startup apply writes too, since both have
		// the same value. None may delete, and the provider's key cannot change
		// an account.
		manages := reflect.DeepEqual(manifest.Spec.ManagementPolicies, []string{"Observe", "Create", "Update"})
		if !reflect.DeepEqual(manifest.Spec.ManagementPolicies, []string{"Observe"}) && (!manages || object == "Account") {
			t.Errorf("%s: managementPolicies = %v", path, manifest.Spec.ManagementPolicies)
		}
		planned, ok := plan[key]
		if !ok {
			t.Errorf("%s: the startup apply does not declare %s", path, key)
			continue
		}
		for _, property := range unobservedProperties[object] {
			if _, ok := planned[property]; !ok {
				t.Errorf("%s: the startup apply no longer sets %s", path, property)
			}
			delete(planned, property)
		}
		want, err := yaml.Marshal(planned)
		if err != nil {
			t.Fatal(err)
		}
		got, err := yaml.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(want) {
			t.Errorf("%s: value differs from the startup apply\n got: %s\nwant: %s", path, got, want)
		}
	}
	sort.Strings(seen)
	if !reflect.DeepEqual(seen, expected) {
		t.Errorf("observed settings = %v, want %v", seen, expected)
	}
}
