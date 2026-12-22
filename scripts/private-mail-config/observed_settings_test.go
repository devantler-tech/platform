package main

import (
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const observedSettingsDir = "../../k8s/bases/infrastructure/stalwart/settings"

// observedSettings are the singleton objects the Stalwart provider observes
// (monorepo#5328). The startup apply still writes them.
var observedSettings = []string{
	"Calendar", "DataRetention", "DkimReportSettings", "DmarcReportSettings",
	"DsnReportSettings", "Encryption", "Http", "Imap", "MtaExtensions",
	"MtaOutboundStrategy", "MtaStageAuth", "MtaStageData", "MtaStageEhlo",
	"MtaStageMail", "MtaSts", "Security", "SenderAuth", "SieveSystemInterpreter",
	"SieveUserInterpreter", "SpamClassifier", "SpamPyzor", "SpamSettings",
	"SpfReportSettings", "SystemSettings", "TlsReportSettings",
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
			Object string         `json:"object"`
			Value  map[string]any `json:"value"`
		} `json:"forProvider"`
	} `json:"spec"`
}

// unobservedProperties are the properties the startup apply sets and a Setting
// leaves out, because a manifest cannot hold them: an ID the server assigns, or
// a value that depends on a private input.
var unobservedProperties = map[string][]string{
	"Http":           {"allowedEndpoints"},
	"MtaStageData":   {"script"},
	"SystemSettings": {"defaultCertificateId", "defaultDomainId"},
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

// startupArguments returns the arguments that the JSON patches a kustomization
// lists add to the startup apply, with the cluster's ${domain} filled in.
func startupArguments(t *testing.T, dir, domain string) []string {
	t.Helper()
	var kustomization struct {
		Patches []struct {
			Path string `json:"path"`
		} `json:"patches"`
	}
	load(t, filepath.Join(dir, "kustomization.yaml"), &kustomization)
	var arguments []string
	for _, patch := range kustomization.Patches {
		var content any
		if patch.Path == "" {
			continue
		}
		load(t, filepath.Join(dir, patch.Path), &content)
		operations, _ := content.([]any) // a strategic merge patch is a map
		// The container's place can change within a patch that removes another,
		// so any init container counts once the patch has named configure. The
		// setup's own flags refuse an argument that is not theirs.
		configures := false
		for _, item := range operations {
			op, _ := item.(map[string]any)
			path, _ := op["path"].(string)
			value, _ := op["value"].(string)
			if !strings.HasPrefix(path, "/spec/template/spec/initContainers/") {
				continue
			}
			if op["op"] == "test" && strings.HasSuffix(path, "/name") && value == "configure" {
				configures = true
			}
			if configures && op["op"] == "add" && strings.HasSuffix(path, "/args/-") {
				arguments = append(arguments, strings.ReplaceAll(value, "${domain}", domain))
			}
		}
	}
	return arguments
}

// observedDeployment is the production fixture with the arguments the hetzner
// overlay gives the startup apply, and production's ${domain}. The mail domain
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
	arguments := append(startupArguments(t, overlay+"server", domain), startupArguments(t, overlay, domain)...)
	var names deploymentNames
	var mailProxy mailProxySourceOption
	f := flag.NewFlagSet("private-mail-config", flag.ContinueOnError)
	names.register(f)
	f.Var(&mailProxy, "mail-proxy-source", "")
	if err := f.Parse(arguments); err != nil || f.NArg() != 0 {
		t.Fatalf("the overlay's arguments %v: %v", arguments, err)
	}
	v = productionFixture()
	names.apply(&v)
	_, v.Domain, _ = strings.Cut(v.Hostname, ".")
	v.mailProxySource, v.nativeOIDCInstalled = mailProxy.value, true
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
	ops := planObjectsFor(t, deployment)
	var seen []string
	for _, path := range observedPaths(t) {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var manifest settingManifest
		// Flux fills in ${domain} on the cluster.
		raw = []byte(strings.ReplaceAll(string(raw), "${domain}", domain))
		if err := yaml.Unmarshal(raw, &manifest); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		object := manifest.Spec.ForProvider.Object
		seen = append(seen, object)
		if manifest.APIVersion != "stalwart.m.crossplane.io/v1alpha1" || manifest.Kind != "Setting" || manifest.Metadata.Namespace != "private-mail" {
			t.Errorf("%s: not a Setting in private-mail", path)
		}
		if manifest.Metadata.Annotations["crossplane.io/external-name"] != object {
			t.Errorf("%s: the external name must be the object, or the provider creates instead of adopting", path)
		}
		// Nothing may write or delete until the startup apply stops owning it.
		if !reflect.DeepEqual(manifest.Spec.ManagementPolicies, []string{"Observe"}) {
			t.Errorf("%s: managementPolicies = %v, want only Observe", path, manifest.Spec.ManagementPolicies)
		}
		op, ok := ops[object]
		if !ok || op.Type != "update" {
			t.Errorf("%s: the startup apply does not update %s", path, object)
			continue
		}
		for _, property := range unobservedProperties[object] {
			if _, ok := op.Value[property]; !ok {
				t.Errorf("%s: the startup apply no longer sets %s", path, property)
			}
			delete(op.Value, property)
		}
		want, err := yaml.Marshal(op.Value)
		if err != nil {
			t.Fatal(err)
		}
		got, err := yaml.Marshal(manifest.Spec.ForProvider.Value)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(want) {
			t.Errorf("%s: value differs from the startup apply\n got: %s\nwant: %s", path, got, want)
		}
	}
	sort.Strings(seen)
	if !reflect.DeepEqual(seen, observedSettings) {
		t.Errorf("observed settings = %v, want %v", seen, observedSettings)
	}
}
