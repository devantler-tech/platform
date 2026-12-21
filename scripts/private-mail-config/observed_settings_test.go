package main

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"

	"sigs.k8s.io/yaml"
)

const observedSettingsDir = "../../k8s/bases/infrastructure/stalwart/settings"

// observedSettings are the singleton objects the Stalwart provider observes
// (monorepo#5328). Each has the same value on every deployment, so its Setting
// can be a plain manifest. The startup apply still writes them.
var observedSettings = []string{
	"DataRetention", "DkimReportSettings", "DmarcReportSettings", "DsnReportSettings",
	"Imap", "MtaExtensions", "MtaOutboundStrategy", "Security",
	"SieveSystemInterpreter", "SieveUserInterpreter", "SpamClassifier", "SpamPyzor",
	"SpfReportSettings", "TlsReportSettings",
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

// The provider's Settings and the startup apply declare the same values. A
// Setting that differs would report drift the server does not have, and one
// that may write could undo the startup apply.
func TestObservedSettingsMatchTheStartupApply(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join(observedSettingsDir, "setting-*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	ops := planObjects(t)
	var seen []string
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var manifest settingManifest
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
