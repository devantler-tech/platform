package bulwark_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestMailBrowserProxyHasItsOwnClientCredentialsAndUpstream(t *testing.T) {
	objects := production(t)
	proxy := mapping(t, objectIn(t, objects, "HelmRelease", ssoNamespace, "oauth2-proxy-mail")["spec"])
	values := mapping(t, proxy["values"])
	config := mapping(t, values["config"])
	if config["existingSecret"] != "oauth2-proxy-mail-credentials" {
		t.Fatal("the mail proxy must reference its own credential projection")
	}
	if values["nameOverride"] != "oauth2-proxy-mail" || proxy["releaseName"] != "oauth2-proxy-mail" {
		t.Fatal("the mail proxy must have its own app and instance labels")
	}
	if mapping(t, values["serviceAccount"])["automountServiceAccountToken"] != false {
		t.Fatal("the mail proxy does not need a Kubernetes API token")
	}
	configFile, ok := config["configFile"].(string)
	if !ok {
		t.Fatal("the mail proxy must define its configuration")
	}
	lines := strings.Split(configFile, "\n")
	for _, line := range []string{
		`allowed_groups = ["company-mail-browser"]`,
		`approval_prompt = "auto"`,
		`code_challenge_method = "S256"`,
		`insecure_oidc_skip_nonce = false`,
		`cookie_name = "__Host-company-mail"`,
		`cookie_secure = true`,
		`cookie_httponly = true`,
		`reverse_proxy = false`,
		`pass_basic_auth = false`,
		`pass_user_headers = false`,
		`upstreams = ["http://auth-proxy-mail.oauth2-proxy.svc.cluster.local.:80"]`,
	} {
		if !slices.Contains(lines, line) {
			t.Errorf("the mail proxy config is missing %q", line)
		}
	}

}

func TestMailBrowserReadsTheSameOpenBaoClientSecretOnBothSides(t *testing.T) {
	objects := production(t)
	const clientKey = "infrastructure/oidc/mail-browser-client"
	const cookieKey = "infrastructure/oidc/mail-browser-cookie"
	remote := func(property, key string) map[string]any {
		return map[string]any{"secretKey": property, "remoteRef": map[string]any{"key": key, "property": property}}
	}
	dex := mapping(t, objectIn(t, objects, "ExternalSecret", "dex", "dex-mail-browser-client")["spec"])
	if !reflect.DeepEqual(dex["data"], []any{remote("client-secret", clientKey)}) {
		t.Fatal("Dex must read only the dedicated client secret from OpenBao")
	}
	proxy := mapping(t, objectIn(t, objects, "ExternalSecret", ssoNamespace, "oauth2-proxy-mail")["spec"])
	if !reflect.DeepEqual(proxy["data"], []any{remote("client-secret", clientKey), remote("cookie-secret", cookieKey)}) {
		t.Fatal("the mail proxy must read the same client secret as Dex and a separate cookie secret")
	}
	seed := mapping(t, objectIn(t, objects, "PushSecret", "openbao", "push-mail-browser")["spec"])
	if seed["updatePolicy"] != "IfNotExists" {
		t.Fatal("new seeds must preserve credentials from a restored OpenBao")
	}
}

func TestMailBrowserCredentialArrivalChangesDexPodTemplate(t *testing.T) {
	objects := production(t)
	secret := mapping(t, objectIn(t, objects, "ExternalSecret", "dex", "dex-mail-browser-client")["spec"])
	template := mapping(t, mapping(t, secret["target"])["template"])
	labels := mapping(t, mapping(t, template["metadata"])["labels"])
	if labels["reconcile.fluxcd.io/watch"] != "Enabled" {
		t.Fatal("Flux must reconcile Dex when the credential projection arrives")
	}
	values, ok := mapping(t, template["data"])["values.yaml"].(string)
	if !ok {
		t.Fatal("the credential projection must supply Dex Helm values")
	}
	var chartValues struct {
		PodAnnotations map[string]string `json:"podAnnotations"`
	}
	if err := yaml.Unmarshal([]byte(values), &chartValues); err != nil {
		t.Fatal(err)
	}
	if chartValues.PodAnnotations["platform.devantler.tech/mail-browser-credentials"] != "ready" {
		t.Fatal("the credential must change Dex's pod template so new pods load it")
	}
}

func TestMailBrowserUsesOnlyTheTwoMailHosts(t *testing.T) {
	objects := production(t)
	controllers := render(t, "k8s/providers/hetzner/infrastructure/controllers")
	grant := mapping(t, objectIn(t, controllers, "ReferenceGrant", ssoNamespace, "allow-mail-browser-backends")["spec"])
	wantSources := []any{
		map[string]any{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute", "namespace": namespace},
		map[string]any{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute", "namespace": mailNamespace},
	}
	wantDestination := []any{map[string]any{"group": "", "kind": "Service", "name": "oauth2-proxy-mail"}}
	if !reflect.DeepEqual(grant["from"], wantSources) || !reflect.DeepEqual(grant["to"], wantDestination) {
		t.Fatal("only the two mail namespaces may route to the dedicated browser proxy")
	}
	platformGrant := mapping(t, objectIn(t, controllers, "ReferenceGrant", ssoNamespace, "allow-oauth2-proxy-backends")["spec"])
	for _, entry := range sequence(t, platformGrant["from"]) {
		switch mapping(t, entry)["namespace"] {
		case namespace, mailNamespace:
			t.Fatal("mail routes must use the dedicated grant")
		}
	}

	dex := mapping(t, objectIn(t, objects, "HelmRelease", "dex", "dex")["spec"])
	config := mapping(t, mapping(t, dex["values"])["config"])
	browserClients := 0
	for _, entry := range sequence(t, config["staticClients"]) {
		client := mapping(t, entry)
		if client["id"] != "company-mail-browser" {
			continue
		}
		browserClients++
		wantCallbacks := []any{
			"https://mail.${domain}/oauth2/callback",
			"https://mail.${domain}:443/oauth2/callback",
			"https://stalwart.${domain}/oauth2/callback",
			"https://stalwart.${domain}:443/oauth2/callback",
		}
		if !reflect.DeepEqual(client["redirectURIs"], wantCallbacks) {
			t.Fatal("the mail browser client must register only the two mail hosts")
		}
		if client["public"] != nil || client["secretEnv"] != "DEX_MAIL_BROWSER_CLIENT_SECRET" ||
			client["trustedPeers"] != nil || !reflect.DeepEqual(client["allowedConnectors"], []any{"github-mail"}) {
			t.Fatal("the mail browser client must be confidential and use only the mail GitHub connector, without cross-client trust")
		}
	}
	if browserClients != 1 {
		t.Fatalf("the mail browser needs exactly one Dex client, found %d", browserClients)
	}
}
