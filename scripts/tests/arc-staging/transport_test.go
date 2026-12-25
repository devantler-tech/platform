package arcstaging_test

import (
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const transportPath = "k8s/providers/hetzner/infrastructure/controllers/openbao/transport/"

const publicListenerHCL = `listener "tcp" {
  address = "0.0.0.0:8204"
  cluster_address = "127.0.0.1:8205"
  tls_cert_file = "/openbao/arc-tls/tls.crt"
  tls_key_file = "/openbao/arc-tls/tls.key"
  tls_min_version = "tls12"
  tls_disable_client_certs = true
}
`

func TestTransportCIRequiresThePinnedNativeHubbleParser(t *testing.T) {
	t.Parallel()

	workflow := readYAML(t, ".github/workflows/ci.yaml")
	steps := field(t, workflow, "jobs", "validate-repository-guards", "steps").([]any)
	count := 0
	for _, value := range steps {
		step := value.(map[string]any)
		run, _ := step["run"].(string)
		if !strings.Contains(run, "bash scripts/tests/test-verify-arc-transport.sh") {
			continue
		}
		count++
		if _, conditional := step["if"]; conditional {
			t.Fatal("native transport parser validation must run on every PR and merge group")
		}
		for _, required := range []string{
			"https://github.com/cilium/hubble/releases/download/v1.20.2/hubble-linux-amd64.tar.gz",
			"03f248a50cad11e728bf9383382392c57148fd6a19853ad359fb7598dae29312",
			"sha256sum --check",
			"export HUBBLE_TEST_BIN=",
		} {
			if !strings.Contains(run, required) {
				t.Fatalf("transport CI does not require the pinned native parser: missing %s", required)
			}
		}
		if strings.Index(run, "export HUBBLE_TEST_BIN=") > strings.Index(run, "bash scripts/tests/test-verify-arc-transport.sh") {
			t.Fatal("the native parser must be available before the transport fixture runs")
		}
	}
	if count != 1 {
		t.Fatal("transport CI must run exactly one mandatory native parser fixture")
	}
}

func TestPublicListenerNativeScanRunsAfterPinnedKSailSetup(t *testing.T) {
	workflow := readYAML(t, ".github/workflows/ci.yaml")
	steps := field(t, workflow, "jobs", "validate", "steps").([]any)
	setup, scan, scanCount := -1, -1, 0
	for index, value := range steps {
		step := value.(map[string]any)
		run, _ := step["run"].(string)
		if strings.TrimSpace(run) == ".github/scripts/setup-ksail.sh" {
			if setup != -1 {
				t.Fatal("manifest validation must install one pinned KSail release")
			}
			setup = index
			version, ok := field(t, step, "env", "KSAIL_VERSION").(string)
			if !ok || version == "" {
				t.Fatal("the native scanner must use the job's pinned KSail release")
			}
			if _, conditional := step["if"]; conditional {
				t.Fatal("the native scanner's KSail installation must be unconditional")
			}
		}
		for _, line := range strings.Split(run, "\n") {
			if strings.TrimSpace(line) == "bash scripts/tests/test-arc-listener-public-content.sh" {
				scan, scanCount = index, scanCount+1
				equal(t, step["if"], "needs.changes.outputs.k8s == 'true'")
			}
		}
	}
	if setup < 0 || scanCount != 1 || scan <= setup {
		t.Fatal("the mandatory public-listener native scan must run once after pinned KSail installation")
	}
}

func TestListenerCredentialFalsePositiveRequiresPublicContentEnforcement(t *testing.T) {
	config := readYAML(t, transportPath+"config-map-listener.yaml")
	equal(t, field(t, config, "metadata", "name"), "arc-openbao-listener")
	equal(t, field(t, config, "metadata", "namespace"), "openbao")
	data := field(t, config, "data").(map[string]any)
	if len(data) != 1 {
		t.Fatal("the excepted ConfigMap may contain only the public listener")
	}
	equal(t, data["listener.hcl"], publicListenerHCL)
	if _, exists := config["binaryData"]; exists {
		t.Fatal("the excepted ConfigMap must not contain opaque data")
	}
	exception := readYAML(t, "k8s/bases/infrastructure/cluster-security-exceptions/arc-openbao-listener.yaml")
	resources := field(t, exception, "spec", "match", "resources").([]any)
	controls := field(t, exception, "spec", "posture").([]any)
	if len(resources) != 1 || len(controls) != 1 {
		t.Fatal("only this ConfigMap's credential-text false positive may be excepted")
	}
	equal(t, field(t, resources[0], "kind"), "ConfigMap")
	equal(t, field(t, resources[0], "name"), "^arc-openbao-listener$")
	equal(t, field(t, controls[0], "controlID"), "C-0012")
	equal(t, field(t, controls[0], "action"), "ignore")
	policy := readYAML(t, "k8s/bases/infrastructure/cluster-policies/best-practices/restrict-arc-openbao-listener-settings.yaml")
	equal(t, field(t, policy, "kind"), "ValidatingPolicy")
	spec := field(t, policy, "spec").(map[string]any)
	if !reflect.DeepEqual(spec["evaluation"], map[string]any{"background": map[string]any{"enabled": true}}) {
		t.Fatal("listener admission must retain its default admission mode and background audit")
	}
	equal(t, spec["failurePolicy"], "Fail")
	if !reflect.DeepEqual(spec["validationActions"], []any{"Deny"}) {
		t.Fatal("listener admission must refuse a violation")
	}
	for key := range spec {
		if !slices.Contains([]string{"failurePolicy", "validationActions", "evaluation", "matchConstraints", "matchConditions", "variables", "validations"}, key) {
			t.Fatalf("listener admission must not add a bypass or action override: %s", key)
		}
	}
	rule := func(version string) any {
		return map[string]any{
			"apiGroups": []any{""}, "apiVersions": []any{version}, "operations": []any{"*"},
			"resources": []any{"configmaps"}, "resourceNames": []any{"arc-openbao-listener"},
		}
	}
	// Deleting a collection sends no name, so that rule covers every ConfigMap and the
	// reserved-name condition picks the listener from the stored object.
	collection := map[string]any{
		"apiGroups": []any{""}, "apiVersions": []any{"v1"}, "operations": []any{"DELETE"},
		"resources": []any{"configmaps"},
	}
	if !reflect.DeepEqual(spec["matchConstraints"], map[string]any{"resourceRules": []any{rule("*"), rule("v1"), collection}}) {
		t.Fatal("listener admission must cover its name in every namespace")
	}
	names := []any{}
	for _, condition := range spec["matchConditions"].([]any) {
		names = append(names, field(t, condition, "name"))
	}
	if !reflect.DeepEqual(names, []any{"reserved-name", "not-grandfathered-update"}) {
		t.Fatal("listener admission must not skip any other request")
	}
	validations := spec["validations"].([]any)
	if len(validations) != 1 {
		t.Fatal("public listener admission must have exactly one enforced rule")
	}
	expression := strings.Join(strings.Fields(field(t, validations[0], "expression").(string)), " ")
	lines := []string{}
	for _, line := range strings.SplitAfter(strings.TrimSuffix(publicListenerHCL, "\n"), "\n") {
		lines = append(lines, strconv.Quote(strings.TrimSuffix(line, "\n")+"\n"))
	}
	expected := "variables.target.metadata.?namespace.orValue('') == 'openbao' && " +
		"has(variables.target.data) && variables.target.data != null && variables.target.data.size() == 1 && " +
		"variables.target.data[?'listener.hcl'].orValue('') == ( " + strings.Join(strings.Fields(strings.Join(lines, " + ")), " ") + " ) && " +
		"(!has(variables.target.binaryData) || variables.target.binaryData == null || variables.target.binaryData.size() == 0)"
	equal(t, expression, expected)
	aggregate := readYAML(t, "k8s/bases/infrastructure/cluster-policies/kustomization.yaml")
	count := 0
	for _, resource := range field(t, aggregate, "resources").([]any) {
		if resource == "best-practices/restrict-arc-openbao-listener-settings.yaml" {
			count++
		}
	}
	if count != 1 {
		t.Fatal("both providers must deploy the public-content admission policy once")
	}
}

func TestCredentialStoreRequiresDedicatedVerifiedTLS(t *testing.T) {
	store := readYAML(t, "k8s/bases/infrastructure/actions-runners/credentials/secret-store.yaml")
	vault := field(t, store, "spec", "provider", "vault")
	equal(t, field(t, vault, "server"), "https://openbao-arc.openbao.svc.cluster.local:8204")
	equal(t, field(t, vault, "caProvider", "type"), "ConfigMap")
	equal(t, field(t, vault, "caProvider", "name"), "arc-openbao-ca")
	equal(t, field(t, vault, "caProvider", "key"), "ca.crt")
}

func TestCredentialAuthenticationStagingDoesNotReadAppKeys(t *testing.T) {
	stage := readYAML(t, "k8s/providers/hetzner/infrastructure/arc-credential-transport/kustomization.yaml")
	resources := field(t, stage, "resources").([]any)
	if len(resources) != 1 {
		t.Fatal("credential staging must contain only its authentication component")
	}
	equal(t, resources[0], "../../../../bases/infrastructure/actions-runners/credentials/")
	credentials := readYAML(t, "k8s/bases/infrastructure/actions-runners/credentials/kustomization.yaml")
	resources = field(t, credentials, "resources").([]any)
	if len(resources) != 2 {
		t.Fatal("authentication staging must not include any key reader or runner")
	}
	equal(t, resources[0], "service-account.yaml")
	equal(t, resources[1], "secret-store.yaml")
}

func TestCredentialTLSDoesNotReplaceRunningRaftServers(t *testing.T) {
	canary := readYAML(t, "k8s/providers/hetzner/infrastructure/controllers/openbao/patches/standby-oidc-canary.yaml")
	patches := field(t, canary, "spec", "postRenderers").([]any)
	patch := field(t, patches[0], "kustomize", "patches").([]any)[0]
	text := field(t, patch, "patch").(string)
	if !strings.Contains(text, "type: OnDelete") || strings.Contains(text, "RollingUpdate") {
		t.Fatal("TLS must not replace a running Raft server")
	}
	service := readYAML(t, transportPath+"service.yaml")
	equal(t, field(t, service, "spec", "selector", "statefulset.kubernetes.io/pod-name"), "openbao-2")
	ports := field(t, service, "spec", "ports").([]any)
	if len(ports) != 1 {
		t.Fatal("credential service must expose only TLS")
	}
	equal(t, field(t, ports[0], "port"), 8204)
	equal(t, field(t, ports[0], "targetPort"), 8204)
}

func TestCredentialTLSHasNarrowCertificateAndTrust(t *testing.T) {
	certificate := readYAML(t, transportPath+"certificate.yaml")
	equal(t, field(t, certificate, "metadata", "namespace"), "openbao")
	equal(t, field(t, certificate, "spec", "issuerRef", "name"), "arc-openbao-ca")
	equal(t, field(t, certificate, "spec", "secretName"), "arc-openbao-server-tls")
	names := field(t, certificate, "spec", "dnsNames").([]any)
	if len(names) != 1 || names[0] != "openbao-arc.openbao.svc.cluster.local" {
		t.Fatal("certificate must bind the one credential service identity")
	}
	bundle := readYAML(t, transportPath+"bundle.yaml")
	equal(t, field(t, bundle, "metadata", "name"), "arc-openbao-ca")
	equal(t, field(t, bundle, "spec", "target", "configMap", "key"), "ca.crt")
	equal(t, field(t, bundle, "spec", "target", "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name"), "arc-runners")
	sources := field(t, bundle, "spec", "sources").([]any)
	if len(sources) != 1 {
		t.Fatal("credential trust must not include unrelated authorities")
	}
	equal(t, field(t, sources[0], "secret", "name"), "arc-openbao-ca")
	equal(t, field(t, sources[0], "secret", "key"), "tls.crt")
}

func TestCredentialTLSAppendsListenerWithoutReplacingStorage(t *testing.T) {
	config := readYAML(t, transportPath+"config-map-listener.yaml")
	text := field(t, config, "data", "listener.hcl").(string)
	for _, fragment := range []string{"listener \"tcp\"", "0.0.0.0:8204", "127.0.0.1:8205", "tls_min_version = \"tls12\"", "tls_cert_file", "tls_key_file"} {
		if !strings.Contains(text, fragment) {
			t.Fatalf("missing native TLS setting %s", fragment)
		}
	}
	for _, forbidden := range []string{"tls_disable =", "storage ", "audit ", "api_addr", "cluster_addr ="} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("supplemental listener changes existing server setting %s", forbidden)
		}
	}
	patch := readYAML(t, transportPath+"patches/enable-arc-transport.yaml")
	equal(t, field(t, patch, "spec", "values", "server", "extraArgs"), "-config=/openbao/arc-transport/listener.hcl")
}

func TestCertificateReloadDoesNotReceiveAPIOrKeyMounts(t *testing.T) {
	patch := readYAML(t, transportPath+"patches/enable-arc-transport.yaml")
	server := field(t, patch, "spec", "values", "server")
	renderers := field(t, patch, "spec", "postRenderers").([]any)
	patches := field(t, renderers[0], "kustomize", "patches").([]any)
	if !strings.Contains(field(t, patches[0], "patch").(string), "automountServiceAccountToken: false") {
		t.Fatal("the post-rendered Pod must disable API token injection")
	}
	containers := field(t, server, "extraContainers").([]any)
	if len(containers) != 1 {
		t.Fatal("expected only the native TLS reload helper")
	}
	reloader := containers[0].(map[string]any)
	if _, ok := reloader["volumeMounts"]; ok {
		t.Fatal("reload helper must not receive credential mounts")
	}
	equal(t, field(t, reloader, "securityContext", "runAsUser"), 100)
	equal(t, field(t, reloader, "securityContext", "allowPrivilegeEscalation"), false)
	equal(t, field(t, reloader, "securityContext", "readOnlyRootFilesystem"), true)
}
