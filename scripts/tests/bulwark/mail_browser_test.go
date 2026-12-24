package bulwark_test

import (
	"reflect"
	"regexp"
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

func TestMailBrowserClientStaysOffUntilItsCredentialArrives(t *testing.T) {
	release := mapping(t, objectIn(t, production(t), "HelmRelease", "dex", "dex")["spec"])
	config := mapping(t, mapping(t, release["values"])["config"])
	clients, ok := config["staticClients"].([]any)
	if !ok {
		t.Fatal("Dex must declare its static clients")
	}
	for _, entry := range clients {
		client := mapping(t, entry)
		if client["id"] != "company-mail-browser" {
			continue
		}
		if client["secretEnvOptional"] != true {
			t.Fatal("Dex must keep the mail browser client off while its credential is absent")
		}
		return
	}
	t.Fatal("Dex must register the mail browser client")
}

// Dex decides who may open a mailbox by the connector that signed them in, and
// refuses to start when a mail client's connector or callback is wrong.
func TestDexKeepsMailAndPlatformClientsOnTheirOwnConnector(t *testing.T) {
	release := mapping(t, objectIn(t, production(t), "HelmRelease", "dex", "dex")["spec"])
	config := mapping(t, mapping(t, release["values"])["config"])
	administration := mapping(t, mapping(t, config["oauth2"])["mailAdministration"])
	if administration["connectorID"] != "github-mail" {
		t.Fatal("mail administrators must sign in through the mail connector")
	}
	// Dex starts without a connector that a client names, and only that
	// client's sign-in fails.
	connectors, _ := config["connectors"].([]any)
	var connectorIDs []any
	for _, entry := range connectors {
		connectorIDs = append(connectorIDs, mapping(t, entry)["id"])
	}
	if !reflect.DeepEqual(connectorIDs, []any{"github", "github-mail"}) {
		t.Fatalf("Dex must define the platform and mail connectors, got %v", connectorIDs)
	}
	wantConnector := map[string]string{
		"public-client": "github", "kubectl": "github", "actual-budget-oidc-v1": "github",
		"company-mail-browser": "github-mail", "company-mail-admin": "github-mail", "company-mail-webmail": "github-mail",
	}
	const mail, stalwart = `^https://mail\.\$\{domain\}`, `^https://stalwart\.\$\{domain\}`
	callbacks := map[string][]*regexp.Regexp{
		"company-mail-browser": {
			regexp.MustCompile(mail + `/oauth2/callback$`), regexp.MustCompile(mail + `:443/oauth2/callback$`),
			regexp.MustCompile(stalwart + `/oauth2/callback$`), regexp.MustCompile(stalwart + `:443/oauth2/callback$`),
		},
		"company-mail-admin": {
			regexp.MustCompile(stalwart + `/admin/oauth/callback$`), regexp.MustCompile(stalwart + `/account/oauth/callback$`),
		},
		"company-mail-webmail": {regexp.MustCompile(mail + `/[a-z]{2}(-[A-Z]{2})?/auth/callback$`)},
	}
	clients, ok := config["staticClients"].([]any)
	if !ok {
		t.Fatal("Dex must declare its static clients")
	}
	for _, entry := range clients {
		client := mapping(t, entry)
		id, _ := client["id"].(string)
		connector, known := wantConnector[id]
		if !known {
			t.Errorf("client %q has no reviewed connector", id)
			continue
		}
		delete(wantConnector, id)
		if !reflect.DeepEqual(client["allowedConnectors"], []any{connector}) {
			t.Errorf("client %q must use only the %s connector, got %v", id, connector, client["allowedConnectors"])
		}
		allowed, mailClient := callbacks[id]
		if !mailClient {
			continue
		}
		if client["trustedPeers"] != nil {
			t.Errorf("mail client %q must not trust another client's tokens", id)
		}
		if id == "company-mail-browser" {
			if client["secretEnv"] != "DEX_MAIL_BROWSER_CLIENT_SECRET" || client["public"] != nil {
				t.Errorf("client %q must authenticate with its own credential", id)
			}
		} else if client["public"] != true {
			t.Errorf("client %q has no credential, so Dex refuses it unless it is public", id)
		}
		uris, _ := client["redirectURIs"].([]any)
		used := map[*regexp.Regexp]bool{}
		for _, uri := range uris {
			address, _ := uri.(string)
			i := slices.IndexFunc(allowed, func(r *regexp.Regexp) bool { return r.MatchString(address) })
			if i < 0 {
				t.Errorf("client %q has the unexpected callback %q", id, address)
				continue
			}
			used[allowed[i]] = true
		}
		if len(used) != len(allowed) {
			t.Errorf("client %q is missing a callback, got %v", id, uris)
		}
	}
	if len(wantConnector) != 0 {
		t.Errorf("Dex does not register %v", wantConnector)
	}
}

// Both mail hosts reach their sign-on across namespaces, so the grant names the
// two mail namespaces and the dedicated proxy, and nothing else.
func TestOnlyTheTwoMailNamespacesReachTheMailBrowserProxy(t *testing.T) {
	controllers := render(t, "k8s/providers/hetzner/infrastructure/controllers")
	grant := mapping(t, objectIn(t, controllers, "ReferenceGrant", ssoNamespace, "allow-mail-browser-backends")["spec"])
	wantSources := []any{
		map[string]any{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute", "namespace": namespace},
		map[string]any{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute", "namespace": mailNamespace},
	}
	wantDestination := []any{map[string]any{"group": "", "kind": "Service", "name": "oauth2-proxy-mail"}}
	if !reflect.DeepEqual(grant["from"], wantSources) || !reflect.DeepEqual(grant["to"], wantDestination) {
		t.Fatalf("only the two mail namespaces may route to the mail browser proxy, got %v", grant)
	}
	platformGrant := mapping(t, objectIn(t, controllers, "ReferenceGrant", ssoNamespace, "allow-oauth2-proxy-backends")["spec"])
	for _, entry := range sequence(t, platformGrant["from"]) {
		switch mapping(t, entry)["namespace"] {
		case namespace, mailNamespace:
			t.Fatal("mail routes must use the dedicated grant")
		}
	}
}
