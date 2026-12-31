// Package bulwark_test pins the security-critical settings of the Bulwark
// webmail (#6662) in what Flux applies in production: how users sign in, what
// the server may reach, the session limits, and that only the GitHub SSO chain
// reaches it. mail_pages_test.go pins that same chain in front of the mail
// server's own pages.
package bulwark_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

const (
	namespace = "bulwark"
	// ssoNamespace holds oauth2-proxy and the auth-proxy behind it.
	ssoNamespace = "oauth2-proxy"
)

// layer is one directory Flux applies in production, with what it renders to.
type layer struct {
	path    string
	objects []map[string]any
}

// productionLayers renders everything Flux applies in production from this
// repository: the cluster's entry point and every Flux Kustomization reached
// from it. A layer that cannot be read in full fails the test, because a route
// or a policy could be in it.
func productionLayers(t *testing.T) []layer {
	t.Helper()
	paths := []string{"clusters/prod"}
	var layers []layer
	for i := 0; i < len(paths); i++ {
		objects := render(t, "k8s/"+paths[i])
		if len(objects) == 0 {
			switch paths[i] {
			case "clusters/prod/bootstrap/tests", "providers/hetzner/infrastructure/controllers/tests", "providers/hetzner/infrastructure/tests":
				// These test layers are valid empty inventories until a suite is added.
			default:
				t.Fatalf("layer %s renders nothing", paths[i])
			}
		}
		layers = append(layers, layer{paths[i], objects})
		for _, item := range objects {
			group, _ := item["apiVersion"].(string)
			if item["kind"] != "Kustomization" || !strings.HasPrefix(group, "kustomize.toolkit.fluxcd.io/") {
				continue
			}
			if dir := layerPath(t, item); dir != "" && !slices.Contains(paths, dir) {
				paths = append(paths, dir)
			}
		}
	}
	if len(layers) == 1 {
		t.Fatal("no Flux Kustomization was found, so no layer was read")
	}
	return layers
}

// layerPath returns the directory of this repository that a Flux Kustomization
// applies, or nothing for one that applies another repository's artifact. The
// latter cannot be rendered here, so it must be held to its own namespace, and
// that may not be one of the sign-in chain's.
func layerPath(t *testing.T, kustomization map[string]any) string {
	t.Helper()
	metadata, spec := mapping(t, kustomization["metadata"]), mapping(t, kustomization["spec"])
	source := mapping(t, spec["sourceRef"])
	home, _ := metadata["namespace"].(string)
	sourceHome, _ := source["namespace"].(string)
	if sourceHome == "" {
		sourceHome = home
	}
	if source["kind"] == "OCIRepository" && source["name"] == "flux-system" && sourceHome == "flux-system" {
		for _, field := range []string{"components", "images", "kubeConfig", "namePrefix", "nameSuffix", "patches", "targetNamespace"} {
			if spec[field] != nil {
				t.Fatalf("Flux Kustomization %s/%v sets %s, so it applies something other than what its directory renders to", home, metadata["name"], field)
			}
		}
		dir, _ := spec["path"].(string)
		if dir == "" {
			t.Fatalf("Flux Kustomization %s/%v names no path", home, metadata["name"])
		}
		return path.Clean(dir)
	}
	account, _ := spec["serviceAccountName"].(string)
	if home == "" || account == "" || spec["targetNamespace"] != home || home == namespace || home == ssoNamespace {
		t.Fatalf("Flux Kustomization %s/%v applies %v %s/%v, which cannot be rendered here, and is not held to a namespace outside the sign-in chain", home, metadata["name"], source["kind"], sourceHome, source["name"])
	}
	return ""
}

// webmailHosts are the names that answer the webmail: its hostname under its
// Flux variable and as it is in production, and the wildcards that cover it.
var webmailHosts = map[string]bool{
	"mail.${domain}": true, "mail.platform.devantler.tech": true,
	"*.${domain}": true, "*.platform.devantler.tech": true, "*.devantler.tech": true,
}

// hostKeys are the Helm value keys that name hosts, in lower case.
var hostKeys = map[string]bool{"host": true, "hosts": true, "hostname": true, "hostnames": true}

// hostIn returns the first of the given hostnames in a Helm value tree that is
// a map's key or is set anywhere below a key that names hosts. A callback URL
// that only contains the name (Dex's redirect list) is not one.
func hostIn(value any, names map[string]bool, underHostKey bool) string {
	switch v := value.(type) {
	case map[string]any:
		for key, nested := range v {
			if names[key] {
				return key
			}
			if host := hostIn(nested, names, underHostKey || hostKeys[strings.ToLower(key)]); host != "" {
				return host
			}
		}
	case []any:
		for _, nested := range v {
			if host := hostIn(nested, names, underHostKey); host != "" {
				return host
			}
		}
	case string:
		if underHostKey && names[v] {
			return v
		}
	}
	return ""
}

// openRoutesIn returns the chart routes in a Helm value tree that are switched on
// without naming a host. Such a route answers every host on its listener, the
// webmail's included. A route is a map under a key that ends like one, or inside
// a map of them.
func openRoutesIn(value any, at string, isRoute bool) []string {
	var open []string
	switch v := value.(type) {
	case map[string]any:
		on, decided := routeIsOn(v)
		if isRoute && on && !namesHost(v) {
			open = append(open, at)
		}
		for key, nested := range v {
			name := strings.ToLower(key)
			named := slices.ContainsFunc([]string{"route", "routes", "ingress", "ingresses", "gateway", "gatewayapi"}, func(end string) bool { return strings.HasSuffix(name, end) })
			if named && nested == true {
				open = append(open, at+"."+key)
			}
			open = append(open, openRoutesIn(nested, at+"."+key, named || (isRoute && !decided))...)
		}
	case []any:
		for _, nested := range v {
			open = append(open, openRoutesIn(nested, at, isRoute)...)
		}
	}
	return open
}

// routeIsOn reports whether a chart route is switched on, and whether the map
// says so either way. Templates take any value but false, zero and nothing as
// true; a route that only names its parent is on by default.
func routeIsOn(route map[string]any) (on, decided bool) {
	for _, key := range []string{"enabled", "create"} {
		if flag, set := route[key]; set {
			on = on || (flag != nil && flag != false && flag != 0 && flag != "")
			decided = true
		}
	}
	if !decided && (route["parentRefs"] != nil || route["parentRef"] != nil) {
		return true, true
	}
	return on, decided
}

// namesHost reports whether a chart route names every host it answers: under its
// own host keys when it has any, else in a map below it.
func namesHost(value any) bool {
	route, _ := value.(map[string]any)
	own, named, below := false, false, false
	for key, nested := range route {
		if !hostKeys[strings.ToLower(key)] {
			below = below || namesHost(nested)
			continue
		}
		own = true
		hosts, isList := nested.([]any)
		if !isList {
			hosts = []any{nested}
		}
		complete := len(hosts) > 0
		for _, entry := range hosts {
			host, _ := entry.(string)
			complete = complete && ((host != "" && host != "*") || namesHost(entry))
		}
		named = named || complete
	}
	return named || (!own && below)
}

// policyRules returns a policy's rules: its spec, or each of its specs.
func policyRules(policy map[string]any) []map[string]any {
	var rules []map[string]any
	if spec, ok := policy["spec"].(map[string]any); ok {
		rules = append(rules, spec)
	}
	specs, _ := policy["specs"].([]any)
	for _, item := range specs {
		if rule, ok := item.(map[string]any); ok {
			rules = append(rules, rule)
		}
	}
	return rules
}

func root() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "../../.."))
}

// rendered keeps each render, because several tests read every layer.
var rendered = map[string][]map[string]any{}

func render(t *testing.T, dir string) []map[string]any {
	t.Helper()
	if objects, done := rendered[dir]; done {
		return objects
	}
	out, err := exec.Command("kubectl", "kustomize", filepath.Join(root(), dir)).CombinedOutput()
	if err != nil {
		t.Fatalf("render %s: %v: %s", dir, err, out)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(out))
	var objects []map[string]any
	for {
		var object map[string]any
		if err := decoder.Decode(&object); errors.Is(err, io.EOF) {
			rendered[dir] = objects
			return objects
		} else if err != nil {
			t.Fatal(err)
		}
		if object != nil {
			objects = append(objects, object)
		}
	}
}

// production returns the objects of every production layer.
func production(t *testing.T) []map[string]any {
	t.Helper()
	var objects []map[string]any
	for _, layer := range productionLayers(t) {
		objects = append(objects, layer.objects...)
	}
	return objects
}

func mapping(t *testing.T, value any) map[string]any {
	t.Helper()
	result, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("expected a mapping, got %T", value)
	}
	return result
}

func sequence(t *testing.T, value any) []any {
	t.Helper()
	result, ok := value.([]any)
	if !ok || len(result) == 0 {
		t.Fatalf("expected a nonempty sequence, got %T", value)
	}
	return result
}

func object(t *testing.T, objects []map[string]any, kind, name string) map[string]any {
	t.Helper()
	return objectIn(t, objects, kind, namespace, name)
}

func objectIn(t *testing.T, objects []map[string]any, kind, namespace, name string) map[string]any {
	t.Helper()
	var found map[string]any
	for _, item := range objects {
		metadata, _ := item["metadata"].(map[string]any)
		if item["kind"] != kind || metadata["name"] != name {
			continue
		}
		if kind != "Namespace" && metadata["namespace"] != namespace {
			continue
		}
		if found != nil {
			t.Fatalf("duplicate %s %s", kind, name)
		}
		found = item
	}
	if found == nil {
		t.Fatalf("missing %s %s in the production render", kind, name)
	}
	return found
}

func podSpec(t *testing.T, objects []map[string]any) map[string]any {
	t.Helper()
	deployment := object(t, objects, "Deployment", "bulwark")
	return mapping(t, mapping(t, mapping(t, deployment["spec"])["template"])["spec"])
}

func container(t *testing.T, pod map[string]any) map[string]any {
	t.Helper()
	containers := sequence(t, pod["containers"])
	if len(containers) != 1 || pod["initContainers"] != nil {
		t.Fatal("Bulwark must run as its one container")
	}
	return mapping(t, containers[0])
}

// The sign-in, admin and outside-traffic settings decide who can reach the
// mailbox and what leaves the cluster, so the whole environment is pinned: a
// changed value, a dropped setting or an added one (a custom JMAP endpoint, a
// password fallback, an admin password, a plaintext secret) all fail here.
func TestBulwarkUsesOnlyTheDeclaredMailAndSignInSettings(t *testing.T) {
	objects := production(t)
	c := container(t, podSpec(t, objects))
	if c["image"] != "ghcr.io/bulwarkmail/webmail:1.26.4@sha256:10d73a087b6bb1843372854cc3906f77c7b167d31dbba9bdb0dd8f0c27b1f632" {
		t.Fatalf("Bulwark must run the reviewed, digest-pinned release, got %v", c["image"])
	}
	if c["envFrom"] != nil || c["command"] != nil || c["args"] != nil {
		t.Fatal("Bulwark must run the image's own server with only the pinned environment")
	}
	got := map[string]string{}
	for _, item := range sequence(t, c["env"]) {
		variable := mapping(t, item)
		name, _ := variable["name"].(string)
		value, ok := variable["value"].(string)
		if !ok || variable["valueFrom"] != nil {
			t.Fatalf("%s must be a literal setting; secrets are read from files", name)
		}
		if _, seen := got[name]; seen {
			t.Fatalf("%s is set twice", name)
		}
		got[name] = value
	}
	want := map[string]string{
		"HOSTNAME":                "0.0.0.0",
		"JMAP_SERVER_URL":         "https://stalwart.${domain}",
		"OAUTH_ENABLED":           "true",
		"OAUTH_ONLY":              "true",
		"OAUTH_CLIENT_ID":         "company-mail-webmail",
		"OAUTH_ISSUER_URL":        "https://dex.${domain}",
		"OAUTH_SCOPES":            "openid email profile offline_access urn:ietf:params:oauth:scope:mail urn:ietf:params:oauth:scope:contacts urn:ietf:params:oauth:scope:calendars urn:ietf:params:oauth:scope:files",
		"NO_THIRD_PARTY_TRAFFIC":  "true",
		"STALWART_FEATURES":       "false",
		"STALWART_ADMIN_ACCESS":   "off",
		"ADMIN_CONFIG_READONLY":   "true",
		"ADMIN_CONFIG_DIR":        "/app/data/admin",
		"ADMIN_STATE_DIR":         "/app/data/admin-state",
		"LOGIN_SHOW_REMEMBER_ME":  "true",
		"BROWSER_SESSION_SIGN_IN": "true",
		"TRUSTED_PROXY_DEPTH":     "3",
		"SESSION_SECRET_FILE":     "/etc/bulwark/session/session-secret",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Bulwark's environment must be exactly the reviewed settings\n got: %v\nwant: %v", got, want)
	}
}

// The session secret reaches the container only as a read-only file from the
// generated Secret, which is created once and never rotated under a running
// session. The admin config is a read-only mount; the state directory, which
// Bulwark writes, is on the scratch volume and outside that mount.
func TestBulwarkSecretAndConfigAreReadOnlyFiles(t *testing.T) {
	objects := production(t)
	pod := podSpec(t, objects)
	c := container(t, pod)
	volumes := map[string]map[string]any{}
	for _, item := range sequence(t, pod["volumes"]) {
		volume := mapping(t, item)
		name, _ := volume["name"].(string)
		volumes[name] = volume
		if volume["hostPath"] != nil || volume["persistentVolumeClaim"] != nil {
			t.Fatalf("volume %s: Bulwark keeps nothing on the host or on a claim", name)
		}
	}
	mounts := map[string]map[string]any{}
	for _, item := range sequence(t, c["volumeMounts"]) {
		mount := mapping(t, item)
		path, _ := mount["mountPath"].(string)
		mounts[path] = mount
	}
	session := mounts["/etc/bulwark/session"]
	if session == nil || session["readOnly"] != true {
		t.Fatal("the session secret must be mounted read-only where SESSION_SECRET_FILE points")
	}
	secret := mapping(t, volumes[session["name"].(string)]["secret"])
	if secret["secretName"] != "bulwark" || secret["defaultMode"] != 0o440 || !reflect.DeepEqual(secret["items"], []any{map[string]any{"key": "session-secret", "path": "session-secret"}}) {
		t.Fatalf("the session file must be exactly the generated Secret's session-secret key, readable by the pod's group only, got %v", secret)
	}
	external := mapping(t, object(t, objects, "ExternalSecret", "bulwark")["spec"])
	target := mapping(t, external["target"])
	data := mapping(t, mapping(t, target["template"])["data"])
	generator := mapping(t, mapping(t, mapping(t, sequence(t, external["dataFrom"])[0])["sourceRef"])["generatorRef"])
	if external["refreshInterval"] != "0" || target["name"] != "bulwark" || len(sequence(t, external["dataFrom"])) != 1 ||
		!reflect.DeepEqual(data, map[string]any{"session-secret": "{{ .password }}"}) ||
		generator["kind"] != "Password" || generator["name"] != "bulwark" {
		t.Fatal("the session secret must be generated once by the namespace's Password generator, and nothing else put in that Secret")
	}
	password := mapping(t, object(t, objects, "Password", "bulwark")["spec"])
	if length, _ := password["length"].(int); length < 32 {
		t.Fatal("Bulwark needs a session secret of at least 32 characters")
	}
	config := mounts["/app/data/admin"]
	if config == nil || config["readOnly"] != true || mapping(t, volumes[config["name"].(string)]["configMap"])["name"] != "bulwark-admin-config" {
		t.Fatal("the admin config directory must be the reviewed ConfigMap, mounted read-only")
	}
	for path, volume := range map[string]string{"/app/data": "data", "/app/.next/cache": "next-cache", "/tmp": "tmp"} {
		mount := mounts[path]
		if mount == nil || mount["name"] != volume || volumes[volume]["emptyDir"] == nil {
			t.Fatalf("%s must be a scratch volume", path)
		}
	}
	if len(mounts) != 5 {
		t.Fatalf("unexpected mounts: %v", mounts)
	}
}

// Bulwark ignores unknown policy keys. Pin the global session limits and the
// unlocked signature for the exact company domain on the rendered policy.
func TestBulwarkCompanyPolicy(t *testing.T) {
	data := mapping(t, object(t, production(t), "ConfigMap", "bulwark-admin-config")["data"])
	if len(data) != 2 {
		t.Fatalf("the admin config must hold exactly config.json and policy.json, got %d keys", len(data))
	}
	var policy, config map[string]any
	if err := json.Unmarshal([]byte(data["policy.json"].(string)), &policy); err != nil {
		t.Fatalf("policy.json: %v", err)
	}
	if err := json.Unmarshal([]byte(data["config.json"].(string)), &config); err != nil {
		t.Fatalf("config.json: %v", err)
	}
	signature := map[string]any{
		"html":   `<p><strong>Devantler Tech</strong><br>Websites &amp; useful software<br><a href="mailto:{email}">{email}</a> · <a href="https://devantler.tech/">devantler.tech</a><br>CVR 46830385</p>`,
		"text":   "Devantler Tech\nWebsites & useful software\n{email} · https://devantler.tech/\nCVR 46830385",
		"fields": []any{},
	}
	want := map[string]any{
		"organisation": map[string]any{
			"session": map[string]any{"idleMinutes": 15.0, "maxHours": 12.0, "warnSeconds": 60.0},
		},
		"scopes": []any{map[string]any{
			"id":    "devantler-tech",
			"label": "Devantler Tech",
			"match": map[string]any{"domains": []any{"devantler.tech"}},
			"policy": map[string]any{
				"organisation": map[string]any{"signature": signature},
			},
		}},
	}
	if !reflect.DeepEqual(policy, want) {
		t.Fatalf("policy.json must match the reviewed session limits and company signature scope, got %v", policy)
	}
	if !reflect.DeepEqual(config, map[string]any{"setupComplete": true}) {
		t.Fatalf("config.json must only close the setup wizard, got %v", config)
	}
}

// Restricted pod security with no Kubernetes API access.
func TestBulwarkRunsRestricted(t *testing.T) {
	objects := production(t)
	labels := mapping(t, mapping(t, object(t, objects, "Namespace", namespace)["metadata"])["labels"])
	if labels["pod-security.kubernetes.io/enforce"] != "restricted" {
		t.Fatal("the namespace must enforce restricted pod security")
	}
	if object(t, objects, "ServiceAccount", "bulwark")["automountServiceAccountToken"] != false {
		t.Fatal("Bulwark's service account must not mount a token")
	}
	deployment := object(t, objects, "Deployment", "bulwark")
	if mapping(t, deployment["spec"])["replicas"] != 1 {
		t.Fatal("Bulwark keeps sessions per pod without a shared store, so it runs one replica")
	}
	pod := podSpec(t, objects)
	if pod["serviceAccountName"] != "bulwark" || pod["automountServiceAccountToken"] != false ||
		pod["hostNetwork"] == true || pod["hostPID"] == true || pod["hostIPC"] == true {
		t.Fatal("Bulwark must not gain host or Kubernetes API access")
	}
	podContext := mapping(t, pod["securityContext"])
	if podContext["runAsNonRoot"] != true || !reflect.DeepEqual(podContext["seccompProfile"], map[string]any{"type": "RuntimeDefault"}) {
		t.Fatal("the pod must run as non-root with the runtime's seccomp profile")
	}
	c := container(t, pod)
	context := mapping(t, c["securityContext"])
	if context["runAsNonRoot"] != true || context["readOnlyRootFilesystem"] != true || context["allowPrivilegeEscalation"] != false ||
		context["privileged"] != false || !reflect.DeepEqual(context["capabilities"], map[string]any{"drop": []any{"ALL"}}) {
		t.Fatal("the container must run restricted with a read-only root filesystem and no capabilities")
	}
	readiness := mapping(t, mapping(t, c["readinessProbe"])["httpGet"])
	timeout, _ := mapping(t, c["readinessProbe"])["timeoutSeconds"].(int)
	if readiness["path"] != "/api/health/ready" || timeout <= 2 {
		t.Fatal("readiness must include Stalwart's answer, which Bulwark waits up to 2 seconds for")
	}
	if mapping(t, mapping(t, c["livenessProbe"])["httpGet"])["path"] != "/api/health/live" {
		t.Fatal("liveness must not depend on Stalwart, or a mail outage would restart Bulwark")
	}
}

// Bulwark's server may reach Stalwart and Dex on port 443, and resolve their
// names. Only the auth-proxy's pods may reach Bulwark, on the
// port it serves: oauth2-proxy is the one thing in front of them, so a request
// that did not pass the GitHub SSO gate has no path to it.
func TestBulwarkReachesOnlyStalwartAndDexAndAdmitsOnlyTheAuthProxy(t *testing.T) {
	objects := production(t)
	deny := mapping(t, object(t, objects, "NetworkPolicy", "default-deny")["spec"])
	if !reflect.DeepEqual(deny, map[string]any{"podSelector": map[string]any{}, "policyTypes": []any{"Ingress", "Egress"}}) {
		t.Fatal("the namespace must deny all ingress and egress by default")
	}
	// Allow policies add up, so one permissive policy anywhere undoes the rest.
	// The namespace holds exactly the default deny and the one Cilium policy.
	var policies, native []map[string]any
	for _, item := range objects {
		metadata, _ := item["metadata"].(map[string]any)
		kind := item["kind"].(string)
		if metadata["namespace"] != namespace || !strings.HasSuffix(kind, "NetworkPolicy") {
			continue
		}
		if kind == "NetworkPolicy" {
			native = append(native, item)
		} else {
			policies = append(policies, item)
		}
	}
	if len(native) != 1 {
		t.Fatalf("the default deny must be the only NetworkPolicy in the namespace, got %d", len(native))
	}
	if len(policies) != 1 || policies[0]["kind"] != "CiliumNetworkPolicy" {
		t.Fatalf("Bulwark must have exactly one Cilium allow policy, got %d", len(policies))
	}
	// No cluster-wide policy may admit anything to Bulwark: one that allows
	// ingress must be limited to another namespace.
	for _, layer := range productionLayers(t) {
		for _, item := range layer.objects {
			kind, _ := item["kind"].(string)
			if !strings.HasSuffix(kind, "ClusterwideNetworkPolicy") && !strings.HasSuffix(kind, "AdminNetworkPolicy") {
				continue
			}
			for _, rule := range policyRules(item) {
				if rule["ingress"] == nil {
					continue
				}
				selector, _ := rule["endpointSelector"].(map[string]any)
				labels, _ := selector["matchLabels"].(map[string]any)
				target, _ := labels["k8s:io.kubernetes.pod.namespace"].(string)
				if target == "" || target == namespace {
					t.Fatalf("%s %s in %s admits ingress and may select Bulwark", kind, mapping(t, item["metadata"])["name"], layer.path)
				}
			}
		}
	}
	spec := mapping(t, policies[0]["spec"])
	if !reflect.DeepEqual(spec["endpointSelector"], map[string]any{"matchLabels": map[string]any{"k8s:app.kubernetes.io/name": "bulwark", "k8s:app.kubernetes.io/instance": "bulwark"}}) {
		t.Fatal("the allow policy must select Bulwark's pods")
	}
	wantIngress := []any{map[string]any{
		"fromEndpoints": []any{map[string]any{"matchLabels": map[string]any{"app": "auth-proxy", "k8s:io.kubernetes.pod.namespace": "oauth2-proxy"}}},
		"toPorts":       []any{map[string]any{"ports": []any{map[string]any{"port": "3000", "protocol": "TCP"}}}},
	}}
	if !reflect.DeepEqual(spec["ingress"], wantIngress) {
		t.Fatalf("ingress must be exactly the auth-proxy's pods on 3000, so SSO cannot be bypassed, got %v", spec["ingress"])
	}
	for _, key := range []string{"ingressDeny", "egressDeny"} {
		if _, present := spec[key]; present {
			t.Fatalf("no %s rule is part of the reviewed policy", key)
		}
	}
	stalwart := "stalwart.${domain}"
	dex := "dex.${domain}"
	wantEgress := []any{
		map[string]any{
			"toFQDNs": []any{map[string]any{"matchName": stalwart}, map[string]any{"matchName": dex}},
			"toPorts": []any{map[string]any{
				"ports": []any{map[string]any{"port": "443", "protocol": "TCP"}},
			}},
		},
		map[string]any{
			"toEndpoints": []any{map[string]any{"matchLabels": map[string]any{"k8s:io.kubernetes.pod.namespace": "kube-system", "k8s-app": "kube-dns"}}},
			"toPorts": []any{map[string]any{
				"ports": []any{map[string]any{"port": "53", "protocol": "UDP"}, map[string]any{"port": "53", "protocol": "TCP"}},
				"rules": map[string]any{"dns": []any{map[string]any{"matchName": stalwart}, map[string]any{"matchName": dex}, map[string]any{"matchPattern": "*.cluster.local"}}},
			}},
		},
	}
	if !reflect.DeepEqual(spec["egress"], wantEgress) {
		t.Fatalf("egress must be limited to Stalwart and Dex on 443 and the declared DNS lookups, got %v", spec["egress"])
	}
}

// The public route ends at the mail OAuth2 Proxy. It names no Bulwark
// backend, adds no request header (a forwarded identity header would be the
// client's word), serves one hostname and is DNS-only. Nothing else routes to
// the namespace, and no other route serves the webmail's hostname.
func TestBulwarkIsRoutedOnlyThroughTheSSOGate(t *testing.T) {
	objects := production(t)
	route := object(t, objects, "HTTPRoute", "bulwark")
	metadata := mapping(t, route["metadata"])
	if mapping(t, metadata["annotations"])["external-dns.kubernetes.io/cloudflare-proxied"] != "false" {
		t.Fatal("the webmail's hostname must be published DNS-only, like every company Email host")
	}
	spec := mapping(t, route["spec"])
	if !reflect.DeepEqual(spec["hostnames"], []any{"mail.${domain}"}) {
		t.Fatalf("the route must serve the webmail's one hostname, got %v", spec["hostnames"])
	}
	wantRules := []any{map[string]any{
		"filters": []any{map[string]any{
			"type": "ResponseHeaderModifier",
			"responseHeaderModifier": map[string]any{"set": []any{
				map[string]any{"name": "Strict-Transport-Security", "value": "max-age=63072000; includeSubDomains; preload"},
			}},
		}},
		"backendRefs": []any{map[string]any{"name": "oauth2-proxy-mail", "namespace": "oauth2-proxy", "port": 80}},
	}}
	if !reflect.DeepEqual(spec["rules"], wantRules) {
		t.Fatalf("the route must send everything to the mail proxy and change only the HSTS header, got %v", spec["rules"])
	}
	for _, item := range objects {
		kind, _ := item["kind"].(string)
		if !strings.HasSuffix(kind, "Route") && kind != "Ingress" && kind != "ReferenceGrant" {
			continue
		}
		meta, _ := item["metadata"].(map[string]any)
		if meta["namespace"] == namespace && (kind != "HTTPRoute" || meta["name"] != "bulwark") {
			t.Fatalf("%s %s: only the SSO route may exist in the bulwark namespace", kind, meta["name"])
		}
		// Keep the previous grant until both mail route changes have been verified.
		transitionGrant := kind == "ReferenceGrant" && meta["namespace"] == ssoNamespace &&
			(meta["name"] == "allow-mail-browser-backends" || meta["name"] == "allow-oauth2-proxy-backends")
		if meta["namespace"] == namespace || transitionGrant {
			continue
		}
		encoded, err := json.Marshal(item["spec"])
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), `"namespace":"bulwark"`) {
			t.Fatalf("%s %s/%s refers to the bulwark namespace", kind, meta["namespace"], meta["name"])
		}
	}
	onlyRouteAnswering(t, webmailHosts, namespace, "bulwark")
}

// onlyRouteAnswering fails when another route, in any layer production applies,
// may answer one of the names: under its Flux variable or its literal name, by a
// wildcard that covers it, or by naming no hostname on the TLS listener, which
// matches every host.
func onlyRouteAnswering(t *testing.T, names map[string]bool, home, route string) {
	t.Helper()
	for _, layer := range productionLayers(t) {
		for _, item := range layer.objects {
			kind, _ := item["kind"].(string)
			// A chart can render a route from its values, which this render does
			// not execute, so the hostnames in them are read instead.
			if kind == "HelmRelease" {
				release, values := mapping(t, item["metadata"]), mapping(t, item["spec"])["values"]
				if host := hostIn(values, names, false); host != "" {
					t.Fatalf("HelmRelease %s in %s configures %q as a hostname, so a chart could serve %s/%s's host without the SSO gate", release["name"], layer.path, host, home, route)
				}
				for _, open := range openRoutesIn(values, "values", false) {
					// Cilium's gatewayAPI switches on its controller, which is no route.
					if release["namespace"] == "kube-system" && release["name"] == "cilium" && open == "values.gatewayAPI" {
						continue
					}
					// cert-manager's gatewayAPI lets it answer a certificate challenge on one
					// exact path. Its other gateway controller stays off.
					if release["namespace"] == "cert-manager" && release["name"] == "cert-manager" && open == "values.config.gatewayAPI" {
						config := mapping(t, mapping(t, values)["config"])
						if reflect.DeepEqual(config["controllers"], []any{"*", "-gateway-shim"}) {
							continue
						}
					}
					t.Fatalf("HelmRelease %s in %s switches on %s without naming its hosts, so a chart could serve %s/%s's host without the SSO gate", release["name"], layer.path, open, home, route)
				}
			}
			if !strings.HasSuffix(kind, "Route") || kind == "TCPRoute" || kind == "UDPRoute" {
				continue
			}
			meta, _ := item["metadata"].(map[string]any)
			if meta["namespace"] == home && meta["name"] == route {
				continue
			}
			spec := mapping(t, item["spec"])
			hostnames, _ := spec["hostnames"].([]any)
			for _, hostname := range hostnames {
				if name, _ := hostname.(string); names[name] {
					t.Fatalf("%s %s/%s in %s answers %v, so %s/%s's host could be reached without the SSO gate", kind, meta["namespace"], meta["name"], layer.path, hostname, home, route)
				}
			}
			if len(hostnames) == 0 {
				for _, parent := range sequence(t, spec["parentRefs"]) {
					if mapping(t, parent)["sectionName"] != "http" {
						t.Fatalf("%s %s/%s in %s names no hostname on a listener other than plain HTTP, which would match %s/%s's", kind, meta["namespace"], meta["name"], layer.path, home, route)
					}
				}
			}
		}
	}
}

// authProxyConfig returns the auth-proxy's static and dynamic configuration, and
// the dynamic one's text.
func authProxyConfig(t *testing.T, objects []map[string]any) (static, dynamic map[string]any, text string) {
	t.Helper()
	data := mapping(t, objectIn(t, objects, "ConfigMap", ssoNamespace, "auth-proxy-config")["data"])
	staticText, _ := data["traefik.yaml"].(string)
	text, _ = data["dynamic.yaml"].(string)
	if err := yaml.Unmarshal([]byte(staticText), &static); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal([]byte(text), &dynamic); err != nil {
		t.Fatal(err)
	}
	return static, dynamic, text
}

// The SSO chain in front of Bulwark: oauth2-proxy may be named by Bulwark's
// route, the auth-proxy forwards mail.${domain} to the Bulwark Service only,
// and is allowed to reach it, with the scheme the client used.
func TestBulwarkSitsBehindTheSSOChain(t *testing.T) {
	objects := production(t)
	static, dynamic, _ := authProxyConfig(t, objects)
	grants := sequence(t, mapping(t, objectIn(t, objects, "ReferenceGrant", ssoNamespace, "allow-mail-browser-backends")["spec"])["from"])
	authProxyEgress := sequence(t, mapping(t, objectIn(t, objects, "CiliumNetworkPolicy", ssoNamespace, "allow-auth-proxy")["spec"])["egress"])
	granted := 0
	for _, entry := range grants {
		if reflect.DeepEqual(entry, map[string]any{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute", "namespace": namespace}) {
			granted++
		}
	}
	if granted != 1 {
		t.Fatalf("oauth2-proxy's ReferenceGrant must admit Bulwark's route exactly once, got %d", granted)
	}
	// Only the mail listener may keep the X-Forwarded-For it receives, because only
	// the mail sign-on reaches it. Every other app sees the auth-proxy's own peer.
	wantEntryPoints := map[string]any{
		"web":  map[string]any{"address": ":8080"},
		"mail": map[string]any{"address": ":8081", "forwardedHeaders": map[string]any{"insecure": true}},
	}
	if !reflect.DeepEqual(mapping(t, static["entryPoints"]), wantEntryPoints) {
		t.Fatalf("only the auth-proxy's mail entry point may keep forwarded headers, got %v", static["entryPoints"])
	}
	root := mapping(t, dynamic["http"])
	routers := mapping(t, root["routers"])
	router := mapping(t, routers["bulwark"])
	wantRouter := map[string]any{"rule": "Host(`mail.${domain}`)", "entryPoints": []any{"web", "mail"}, "middlewares": []any{"mail-forwarded-headers"}, "service": "bulwark"}
	if !reflect.DeepEqual(router, wantRouter) {
		t.Fatalf("the auth-proxy must route mail.${domain} to Bulwark with the client's scheme restored, got %v", router)
	}
	for name, router := range routers {
		want := []any{"web"}
		if name == "bulwark" || name == "stalwart" {
			want = append(want, "mail")
		}
		if got := mapping(t, router)["entryPoints"]; !reflect.DeepEqual(got, want) {
			t.Fatalf("auth-proxy route %s has entry points %v, want %v", name, got, want)
		}
	}
	// A client can send any forwarding header, and the webmail builds addresses from
	// some of them. X-Forwarded-For passes, the scheme is stated, and these are dropped.
	headers := map[string]any{"X-Forwarded-Proto": "https"}
	for _, name := range []string{"X-Forwarded-Host", "X-Forwarded-Method", "X-Forwarded-Port", "X-Forwarded-Prefix", "X-Forwarded-Server",
		"X-Forwarded-Tls-Client-Cert", "X-Forwarded-Tls-Client-Cert-Info", "X-Forwarded-Uri", "X-Real-Ip"} {
		headers[name] = ""
	}
	forwarded := mapping(t, mapping(t, root["middlewares"])["mail-forwarded-headers"])
	if !reflect.DeepEqual(forwarded, map[string]any{"headers": map[string]any{"customRequestHeaders": headers}}) {
		t.Fatalf("the mail middleware must state the scheme and drop the other forwarding headers, got %v", forwarded)
	}
	service := mapping(t, mapping(t, mapping(t, root["services"])["bulwark"])["loadBalancer"])
	if !reflect.DeepEqual(service["servers"], []any{map[string]any{"url": "http://bulwark.bulwark.svc.cluster.local:80"}}) {
		t.Fatalf("the auth-proxy must forward only to the Bulwark Service, got %v", service["servers"])
	}
	wantEgress := map[string]any{
		"toEndpoints": []any{map[string]any{"matchLabels": map[string]any{"k8s:io.kubernetes.pod.namespace": namespace, "k8s:app.kubernetes.io/name": "bulwark", "k8s:app.kubernetes.io/instance": "bulwark"}}},
		"toPorts":     []any{map[string]any{"ports": []any{map[string]any{"port": "3000", "protocol": "TCP"}}}},
	}
	found := 0
	for _, rule := range authProxyEgress {
		if reflect.DeepEqual(rule, wantEgress) {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("the auth-proxy must have exactly one egress rule to Bulwark's pods on 3000, got %d", found)
	}
}

// plainHost matches one host written out in full, on the platform's domain or
// elsewhere.
var plainHost = regexp.MustCompile(`^([a-z0-9-]+\.)*(\$\{domain\}|[a-z0-9-]+)$`)

// servesOtherHosts reports whether a Traefik rule matches only hosts other than
// the given ones. Only Host with one written-out host proves that: HostRegexp, a
// negation, or an alternative without a host may all match them.
func servesOtherHosts(rule ast.Expr, names map[string]bool) bool {
	switch e := rule.(type) {
	case *ast.ParenExpr:
		return servesOtherHosts(e.X, names)
	case *ast.BinaryExpr:
		if e.Op == token.LAND {
			return servesOtherHosts(e.X, names) || servesOtherHosts(e.Y, names)
		}
		return e.Op == token.LOR && servesOtherHosts(e.X, names) && servesOtherHosts(e.Y, names)
	case *ast.CallExpr:
		matcher, _ := e.Fun.(*ast.Ident)
		if matcher == nil || matcher.Name != "Host" || len(e.Args) != 1 {
			return false
		}
		argument, _ := e.Args[0].(*ast.BasicLit)
		if argument == nil {
			return false
		}
		host, err := strconv.Unquote(argument.Value)
		return err == nil && plainHost.MatchString(host) && !names[host]
	}
	return false
}

// Nothing in the auth-proxy's configuration but Bulwark's own router and service
// may lead to Bulwark or answer its hostname: a second way in could skip what
// the reviewed router sets, or send the webmail's visitors elsewhere.
func TestNothingElseInTheAuthProxyLeadsToBulwark(t *testing.T) {
	static, dynamic, text := authProxyConfig(t, production(t))
	// Another provider would add routers, and CNAME flattening (hostResolver) lets
	// a router match a host it does not name. The entry points are pinned above.
	wantStatic := map[string]any{"entryPoints": static["entryPoints"], "log": static["log"], "providers": map[string]any{"file": map[string]any{"filename": "/etc/traefik/dynamic.yaml"}}}
	if !reflect.DeepEqual(static, wantStatic) {
		t.Fatalf("the auth-proxy must take its routing from the reviewed file only and change nothing about how it is read, got %v", static)
	}
	// Flux fills in variables and Traefik templates, both out of this test's sight.
	if rest := strings.ReplaceAll(text, "${domain}", ""); strings.Contains(rest, "${") || strings.Contains(rest, "{{") {
		t.Fatal("the auth-proxy's routing may hold no variable but ${domain} and no template")
	}
	for protocol := range dynamic {
		// A TCP router is matched before any HTTP router.
		if protocol != "http" {
			t.Fatalf("the auth-proxy must route HTTP only, got %q", protocol)
		}
	}
	for section, value := range mapping(t, dynamic["http"]) {
		if section != "routers" && section != "middlewares" && section != "services" {
			t.Fatalf("the auth-proxy's %q is not part of the reviewed configuration", section)
		}
		for name, entry := range mapping(t, value) {
			if name == "bulwark" && section != "middlewares" {
				continue
			}
			encoded, err := json.Marshal(map[string]any{name: entry})
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(strings.ToLower(string(encoded)), "bulwark") {
				t.Fatalf("%q in the auth-proxy's %s names Bulwark, which only its own router and service may", name, section)
			}
			if section != "routers" {
				continue
			}
			rule, _ := mapping(t, entry)["rule"].(string)
			// Traefik reads a rule as a Go expression.
			if parsed, err := parser.ParseExpr(rule); err != nil || !servesOtherHosts(parsed, webmailHosts) {
				t.Fatalf("the auth-proxy's router %q may answer the webmail's host, because its rule does not limit it to other hosts: %s", name, rule)
			}
		}
	}
}

// networkPoliciesIn returns every network policy in an object: the object
// itself, or one that a Kyverno rule, a KRO graph or chart values would create.
func networkPoliciesIn(value any) []map[string]any {
	var found []map[string]any
	switch v := value.(type) {
	case map[string]any:
		if kind, _ := v["kind"].(string); strings.HasSuffix(kind, "NetworkPolicy") {
			found = append(found, v)
		}
		for _, nested := range v {
			found = append(found, networkPoliciesIn(nested)...)
		}
	case []any:
		for _, nested := range v {
			found = append(found, networkPoliciesIn(nested)...)
		}
	}
	return found
}

// admitsIngress reports whether a rule lets anything in. Cilium reads an empty
// rule as "nothing", Kubernetes as "everything".
func admitsIngress(kind string, rule map[string]any) bool {
	if rule["ingress"] == nil {
		return false
	}
	entries, ok := rule["ingress"].([]any)
	if !ok {
		return true
	}
	for _, entry := range entries {
		fields, _ := entry.(map[string]any)
		if fields == nil || len(fields) > 0 || !strings.HasPrefix(kind, "Cilium") {
			return true
		}
	}
	return false
}

// maySelectAuthProxy reports whether a policy's selector may match the
// auth-proxy's pods. Kyverno and the scheduler label pods as they start, so only
// the labels known here rule a selector out: the pods' app and namespace, and
// CloudNativePG's label, which only database pods carry.
func maySelectAuthProxy(selector any) bool {
	encoded, err := json.Marshal(selector)
	if err != nil || selector == nil {
		return true
	}
	var parsed metav1.LabelSelector
	plain := strings.NewReplacer(`"k8s:`, `"`, `"any:`, `"`).Replace(string(encoded))
	if err := json.Unmarshal([]byte(plain), &parsed); err != nil {
		return true
	}
	compiled, err := metav1.LabelSelectorAsSelector(&parsed)
	if err != nil {
		return true
	}
	known := []string{"app", "io.kubernetes.pod.namespace", "cnpg.io/cluster"}
	pod := labels.Set{"app": "auth-proxy", "io.kubernetes.pod.namespace": ssoNamespace}
	requirements, _ := compiled.Requirements()
	for _, requirement := range requirements {
		if slices.Contains(known, requirement.Key()) && !requirement.Matches(pod) {
			return false
		}
	}
	return true
}

// The auth-proxy is the only barrier in front of Bulwark and checks nothing
// itself, so only oauth2-proxy's pods may reach it. Allow policies add up, so
// every policy any layer applies, or would generate, is read.
func TestAuthProxyAdmitsOnlyOAuth2Proxy(t *testing.T) {
	objects := production(t)
	pods := mapping(t, mapping(t, mapping(t, objectIn(t, objects, "Deployment", ssoNamespace, "auth-proxy")["spec"])["template"])["metadata"])
	if app := mapping(t, pods["labels"])["app"]; app != "auth-proxy" {
		t.Fatalf("the policies are read for pods labelled app=auth-proxy, but the auth-proxy's are labelled %v", app)
	}
	allow := objectIn(t, objects, "CiliumNetworkPolicy", ssoNamespace, "allow-auth-proxy")
	spec := mapping(t, allow["spec"])
	wantSpec := map[string]any{
		"endpointSelector": map[string]any{"matchLabels": map[string]any{"app": "auth-proxy"}},
		"ingress": []any{
			map[string]any{
				"fromEndpoints": []any{map[string]any{"matchLabels": map[string]any{
					"app": "oauth2-proxy", "k8s:app.kubernetes.io/instance": "oauth2-proxy", "k8s:io.kubernetes.pod.namespace": ssoNamespace,
				}}},
				"toPorts": []any{map[string]any{"ports": []any{map[string]any{"port": "8080", "protocol": "TCP"}}}},
			},
			map[string]any{
				"fromEndpoints": []any{map[string]any{"matchLabels": map[string]any{
					"app": "oauth2-proxy-mail", "k8s:app.kubernetes.io/instance": "oauth2-proxy-mail", "k8s:io.kubernetes.pod.namespace": ssoNamespace,
				}}},
				"toPorts": []any{map[string]any{"ports": []any{map[string]any{"port": "8081", "protocol": "TCP"}}}},
			},
		},
		"egress": spec["egress"],
	}
	if allow["specs"] != nil || !reflect.DeepEqual(spec, wantSpec) {
		t.Fatalf("allow-auth-proxy must admit the platform and mail proxies only on their own ports, got selector %v, ingress %v and specs %v", spec["endpointSelector"], spec["ingress"], allow["specs"])
	}
	for _, layer := range productionLayers(t) {
		for _, item := range layer.objects {
			metadata, _ := item["metadata"].(map[string]any)
			home, _ := metadata["namespace"].(string)
			if home == ssoNamespace && item["kind"] == "CiliumNetworkPolicy" && metadata["name"] == "allow-auth-proxy" {
				continue
			}
			for _, policy := range networkPoliciesIn(item) {
				// A policy acts in the namespace it names, else in its object's, and a
				// template may become any. A cluster-wide one acts in all of them,
				// whatever it names.
				kind, _ := policy["kind"].(string)
				target, _ := policy["namespace"].(string)
				if own, _ := policy["metadata"].(map[string]any); own["namespace"] != nil {
					target, _ = own["namespace"].(string)
				}
				if target == "" {
					target = home
				}
				namespaced := kind == "NetworkPolicy" || kind == "CiliumNetworkPolicy"
				if namespaced && target != "" && target != ssoNamespace && !strings.ContainsAny(target, "{$") {
					continue
				}
				generated, _ := policy["data"].(map[string]any)
				rules := append(policyRules(policy), policyRules(generated)...)
				// A bare kind and name only refers to a policy. A body without a
				// readable rule (a template, a Kyverno clone) cannot be judged.
				if len(rules) == 0 && (policy["spec"] != nil || policy["specs"] != nil || policy["data"] != nil || policy["clone"] != nil) {
					t.Fatalf("%v %v in %s holds a %s whose rules cannot be read, so it may admit ingress to the auth-proxy", item["kind"], metadata["name"], layer.path, kind)
				}
				for _, rule := range rules {
					selector := rule["endpointSelector"]
					if kind == "NetworkPolicy" {
						selector = rule["podSelector"]
					}
					if admitsIngress(kind, rule) && maySelectAuthProxy(selector) {
						t.Fatalf("%v %v in %s holds a %s that admits ingress to the auth-proxy beside allow-auth-proxy", item["kind"], metadata["name"], layer.path, kind)
					}
				}
			}
			// A chart can render a policy from its values, which this render does
			// not execute, so a chart beside the auth-proxy may not mention one.
			if item["kind"] != "HelmRelease" {
				continue
			}
			release := mapping(t, item["spec"])
			if home != ssoNamespace && release["targetNamespace"] != ssoNamespace {
				continue
			}
			encoded, err := json.Marshal(release)
			if err != nil {
				t.Fatal(err)
			}
			if release["valuesFrom"] != nil || strings.Contains(strings.ToLower(string(encoded)), "networkpolicy") {
				t.Fatalf("HelmRelease %v in %s may render a network policy beside the auth-proxy's", metadata["name"], layer.path)
			}
		}
	}
}

// A third-party app runs in production only (ADR 0016).
func TestBulwarkIsProductionOnly(t *testing.T) {
	for _, item := range render(t, "k8s/providers/docker/apps") {
		metadata, _ := item["metadata"].(map[string]any)
		if metadata["namespace"] == namespace || (item["kind"] == "Namespace" && metadata["name"] == namespace) {
			t.Fatal("Bulwark must not deploy to the local cluster")
		}
	}
}
