package main

import (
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

// observedDeployment is the production fixture with the flags the hetzner
// overlay gives the startup apply, for a cluster whose ${domain} is the
// fixture's.
func observedDeployment(t *testing.T) inputs {
	t.Helper()
	const overlay = "../../k8s/providers/hetzner/infrastructure/stalwart/"
	for path, flags := range map[string][]string{
		"server/patches/name-mail-server.yaml":         {"--web-hostname=stalwart.${domain}", "--mta-sts-enforce"},
		"server/patches/trust-mail-load-balancer.yaml": {"--mail-proxy-source="},
		"server/patches/enable-native-oidc.yaml":       {"--oidc-issuer=https://dex.${domain}"},
	} {
		raw, err := os.ReadFile(filepath.Join(overlay, path))
		if err != nil {
			t.Fatal(err)
		}
		for _, flag := range flags {
			if !strings.Contains(string(raw), "value: "+flag) {
				t.Errorf("%s no longer passes %s: update this fixture and the Settings", path, flag)
			}
		}
	}
	v := productionFixture()
	v.RuntimeVersion = "1.2.1"
	v.Hostname = "mail." + v.Domain
	v.webHostname, v.webmailHostname = "stalwart."+v.Domain, "mail."+v.Domain
	v.oidcIssuer, v.nativeOIDCInstalled = "https://dex."+v.Domain, true
	v.enforceMTASTS = true
	return v
}

// The provider's Settings and the startup apply declare the same values. A
// Setting that differs would report drift the server does not have, and one
// that may write could undo the startup apply.
func TestObservedSettingsMatchTheStartupApply(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join(observedSettingsDir, "setting-*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	deployment := observedDeployment(t)
	ops := planObjectsFor(t, deployment)
	var seen []string
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var manifest settingManifest
		// Flux fills in ${domain} on the cluster.
		raw = []byte(strings.ReplaceAll(string(raw), "${domain}", deployment.Domain))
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
