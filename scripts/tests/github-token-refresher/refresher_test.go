// Package githubtokenrefresher runs the shipped refresh script (platform#6606) against a fake token broker and a
// fake Kubernetes API, and pins the manifests around it.
package githubtokenrefresher

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

const (
	k8s      = "../../../k8s/"
	apps     = k8s + "providers/hetzner/apps/"
	leaf     = k8s + "providers/hetzner/github-tokens"
	token    = "ghs_ExampleInstallationToken0123456789"
	identity = "header.broker-identity.signature"
	apiToken = "header.api-identity.signature"
)

func read(t *testing.T, name string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(apps + name)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(name, err)
	}
	return doc
}

func at(t *testing.T, v any, path ...any) any {
	t.Helper()
	for _, p := range path {
		switch key := p.(type) {
		case string:
			v = v.(map[string]any)[key]
		case int:
			v = v.([]any)[key]
		}
	}
	return v
}

// workload is one deployment of the refresher: how it is rendered, who it is and what it must write.
type workload struct {
	// refresher is applied by the leaf that nothing waits for, and destination, which it fills, by apps.
	refresher, destination, identity, namespace, accountNamespace, secret, data string
	interval, staleAfter                                                        int64
	fields                                                                      func(string) map[string]string
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

var workloads = []workload{
	{
		leaf + "/agentic-engineer", apps + "agentic-engineer/github-token", "agentic-engineer", "agentic-engineer", "kagent-credentials",
		"brokered-github-token", `{token: .token, basic: ("x-access-token:" + .token | @base64)}`, 1200, 2700,
		// The gateway sends `Bearer <token>` and `Basic <base64 of user:token>`; a Secret adds its own base64.
		func(t string) map[string]string {
			return map[string]string{"token": b64(t), "basic": b64(b64("x-access-token:" + t))}
		},
	},
}

// build renders one directory as Flux does.
func build(t *testing.T, dir string) []map[string]any {
	t.Helper()
	out, err := exec.Command("kubectl", "kustomize", dir).Output()
	if err != nil {
		t.Fatal("kubectl kustomize", dir, err)
	}
	var docs []map[string]any
	for _, raw := range strings.Split(string(out), "\n---\n") {
		var doc map[string]any
		if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
			t.Fatal(err)
		}
		docs = append(docs, doc)
	}
	return docs
}

// render builds a workload's two halves and returns their documents by kind.
func render(t *testing.T, w workload) map[string]map[string]any {
	t.Helper()
	docs := map[string]map[string]any{}
	for dir, kinds := range map[string]string{w.refresher: "CiliumNetworkPolicy ConfigMap Deployment ServiceAccount", w.destination: "Role RoleBinding Secret"} {
		var got []string
		for _, doc := range build(t, dir) {
			got = append(got, doc["kind"].(string))
			docs[doc["kind"].(string)] = doc
		}
		sort.Strings(got)
		if strings.Join(got, " ") != kinds {
			t.Fatalf("%s holds %v", dir, got)
		}
	}
	return docs
}

type request struct{ method, uri, auth, contentType, body string }

type world struct {
	workload
	dir, work   string
	broker, api []request
	answer      func(http.ResponseWriter, *http.Request)
	apiStatus   int
	apiCA       []byte
	out         string
	args        string
	err         error
}

func pemOf(cert []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert})
}

// run executes refresh.sh once against the fakes. A wrapper around curl records every argument it is given.
func run(t *testing.T, w *world) *world {
	t.Helper()
	if w.identity == "" {
		w.workload = workloads[0]
	}
	docs := render(t, w.workload)
	w.dir = t.TempDir()
	w.work = filepath.Join(w.dir, "work")
	note := func(r *http.Request, list *[]request) {
		body, _ := io.ReadAll(r.Body)
		*list = append(*list, request{r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), r.Header.Get("Content-Type"), string(body)})
	}
	broker := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		note(r, &w.broker)
		w.answer(rw, r)
	}))
	defer broker.Close()
	api := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		note(r, &w.api)
		rw.WriteHeader(w.apiStatus)
	}))
	defer api.Close()
	if w.apiCA == nil {
		w.apiCA = pemOf(api.Certificate().Raw)
	}
	data := at(t, docs["ConfigMap"], "data").(map[string]any)
	realCurl, err := exec.LookPath("curl")
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"refresh.sh": data["refresh.sh"].(string), "fresh.sh": data["fresh.sh"].(string), "alive.sh": data["alive.sh"].(string),
		"identity": identity, "access/token": apiToken, "access/ca.crt": string(w.apiCA),
		"broker-ca.crt": string(pemOf(broker.Certificate().Raw)),
		"bin/curl":      "#!/bin/sh\nprintf '%s\\n' \"$@\" >>'" + w.dir + "/args'\nexec '" + realCurl + "' \"$@\"\n",
		"work/keep":     "",
	} {
		path := filepath.Join(w.dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(filepath.Join(w.work, "keep")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", filepath.Join(w.dir, "refresh.sh"), "once")
	cmd.Env = []string{
		"PATH=" + filepath.Join(w.dir, "bin") + ":" + os.Getenv("PATH"), "CURL_CA_BUNDLE=" + filepath.Join(w.dir, "broker-ca.crt"),
		"BROKER=" + broker.URL, "API=" + api.URL, "WORK=" + w.work, "IDENTITY_TOKEN=" + filepath.Join(w.dir, "identity"),
		"API_ACCESS=" + filepath.Join(w.dir, "access"),
	}
	for _, env := range container(t, docs)["env"].([]any) {
		if name := at(t, env, "name").(string); name != "BROKER" {
			cmd.Env = append(cmd.Env, name+"="+at(t, env, "value").(string))
		}
	}
	out, err := cmd.CombinedOutput()
	w.out, w.err = string(out), err
	raw, _ := os.ReadFile(filepath.Join(w.dir, "args"))
	w.args = string(raw)
	left, err := os.ReadDir(w.work)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range left {
		if f.Name() != "refreshed" && f.Name() != "alive" {
			t.Errorf("left %s behind", f.Name())
		}
	}
	for _, secret := range []string{token, identity, apiToken, base64.StdEncoding.EncodeToString([]byte(token))} {
		if strings.Contains(w.out, secret) || strings.Contains(w.args, secret) {
			t.Error("a token reached the log or a command line")
		}
	}
	return w
}

func give(body string) func(http.ResponseWriter, *http.Request) {
	return func(rw http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(rw, body) }
}

func container(t *testing.T, docs map[string]map[string]any) map[string]any {
	return at(t, docs["Deployment"], "spec", "template", "spec", "containers", 0).(map[string]any)
}

func TestWritesTheToken(t *testing.T) {
	for _, each := range workloads {
		t.Run(each.identity, func(t *testing.T) {
			w := run(t, &world{workload: each, answer: give(`{"token":"` + token + `"}`), apiStatus: 200})
			if w.err != nil {
				t.Fatalf("%v: %s", w.err, w.out)
			}
			want := []request{{"GET", "/sts/exchange?scope=devantler-tech&identity=" + each.identity, "Bearer " + identity, "", ""}}
			if !reflect.DeepEqual(w.broker, want) {
				t.Fatalf("broker got %+v", w.broker)
			}
			if len(w.api) != 1 {
				t.Fatalf("API got %+v", w.api)
			}
			got := w.api[0]
			if got.method != "PATCH" || got.uri != "/api/v1/namespaces/"+each.namespace+"/secrets/"+each.secret+"?fieldManager=github-token-refresher" ||
				got.auth != "Bearer "+apiToken || got.contentType != "application/merge-patch+json" {
				t.Fatalf("API got %+v", got)
			}
			var patch map[string]map[string]string
			if err := json.Unmarshal([]byte(got.body), &patch); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(patch, map[string]map[string]string{"data": each.fields(token)}) {
				t.Fatalf("patched %s", got.body)
			}
			if !strings.Contains(w.out, "refreshed the GitHub token") {
				t.Fatal(w.out)
			}
		})
	}
}

func TestWritesNothingElse(t *testing.T) {
	elsewhere := 0
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere++ }))
	defer other.Close()
	status := func(code int, body string) func(http.ResponseWriter, *http.Request) {
		return func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(code); _, _ = io.WriteString(rw, body) }
	}
	for name, answer := range map[string]func(http.ResponseWriter, *http.Request){
		"the gate's refusal":               status(403, "RBAC: access denied"),
		"an unauthenticated answer":        status(401, "Jwt is missing"),
		"a rate limit":                     status(429, ""),
		"a broker error":                   status(500, `{"token":"`+token+`"}`),
		"a created answer":                 status(201, `{"token":"`+token+`"}`),
		"a page instead of JSON":           give("<html>ghs_"),
		"no token":                         give(`{}`),
		"an empty answer":                  give(``),
		"an empty token":                   give(`{"token":""}`),
		"a token that is not a string":     give(`{"token":["` + token + `"]}`),
		"a personal token":                 give(`{"token":"ghp_0123456789012345678901234567890123456789"}`),
		"a token with a line break":        give(`{"token":"` + token + `\nX-Injected: 1"}`),
		"a token with a trailing newline":  give(`{"token":"` + token + `\n"}`),
		"a short token":                    give(`{"token":"ghs_short"}`),
		"a good answer after a bad one":    give(`{"token":"bad"}{"token":"` + token + `"}`),
		"a bad answer after a good one":    give(`{"token":"` + token + `"}{"token":"bad"}`),
		"two good answers":                 give(`{"token":"` + token + `"}{"token":"` + token + `"}`),
		"a redirect":                       func(rw http.ResponseWriter, r *http.Request) { http.Redirect(rw, r, other.URL, http.StatusFound) },
		"a redirect that keeps the method": func(rw http.ResponseWriter, r *http.Request) { http.Redirect(rw, r, other.URL, 307) },
	} {
		t.Run(name, func(t *testing.T) {
			w := run(t, &world{answer: answer, apiStatus: 200})
			if w.err == nil || len(w.api) != 0 || len(w.broker) != 1 {
				t.Fatalf("err=%v api=%+v broker=%d: %s", w.err, w.api, len(w.broker), w.out)
			}
			if _, err := os.Stat(filepath.Join(w.work, "refreshed")); err == nil {
				t.Fatal("counted as refreshed")
			}
		})
	}
	if elsewhere != 0 {
		t.Fatal("followed a redirect")
	}
}

func TestReportsAnUnwrittenSecret(t *testing.T) {
	for _, code := range []int{201, 302, 401, 403, 404, 409, 500} {
		w := run(t, &world{answer: give(`{"token":"` + token + `"}`), apiStatus: code})
		if _, err := os.Stat(filepath.Join(w.work, "refreshed")); w.err == nil || err == nil {
			t.Fatalf("HTTP %d from the API counted as written: %s", code, w.out)
		}
	}
}

func TestSendsNothingToAnUntrustedAPI(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "another CA"}, NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	raw, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	w := run(t, &world{answer: give(`{"token":"` + token + `"}`), apiStatus: 200, apiCA: pemOf(raw)})
	if w.err == nil || len(w.api) != 0 {
		t.Fatalf("err=%v api=%+v", w.err, w.api)
	}
}

func TestReadiness(t *testing.T) {
	for _, each := range workloads {
		t.Run(each.identity, func(t *testing.T) {
			w := run(t, &world{workload: each, answer: give(`{"token":"` + token + `"}`), apiStatus: 200})
			fresh := func() error {
				cmd := exec.Command("/bin/sh", filepath.Join(w.dir, "fresh.sh"))
				cmd.Env = []string{"WORK=" + w.work, "PATH=" + os.Getenv("PATH"), "STALE_AFTER=" + strconv.FormatInt(each.staleAfter, 10)}
				return cmd.Run()
			}
			if err := fresh(); err != nil {
				t.Fatal("not ready right after a refresh:", err)
			}
			for age, ready := range map[int64]bool{each.interval: true, each.staleAfter - 60: true, each.staleAfter + 60: false, 7200: false} {
				stamp := strconv.FormatInt(time.Now().Unix()-age, 10)
				if err := os.WriteFile(filepath.Join(w.work, "refreshed"), []byte(stamp), 0o600); err != nil {
					t.Fatal(err)
				}
				if got := fresh() == nil; got != ready {
					t.Errorf("a token written %d s ago: ready=%v", age, got)
				}
			}
			if err := os.Remove(filepath.Join(w.work, "refreshed")); err != nil {
				t.Fatal(err)
			}
			if fresh() == nil {
				t.Fatal("ready before any token was written")
			}
		})
	}
}

// A hung loop is restarted, and a loop that only waits or fails to get a token is not.
func TestLiveness(t *testing.T) {
	for _, each := range workloads {
		t.Run(each.identity, func(t *testing.T) {
			w := run(t, &world{workload: each, answer: func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(500) }, apiStatus: 200})
			alive := func() bool {
				cmd := exec.Command("/bin/sh", filepath.Join(w.dir, "alive.sh"))
				cmd.Env = []string{"WORK=" + w.work, "PATH=" + os.Getenv("PATH"), "INTERVAL=" + strconv.FormatInt(each.interval, 10)}
				return cmd.Run() == nil
			}
			if !alive() {
				t.Fatal("not alive right after a refused attempt")
			}
			// An attempt takes at most a minute: two requests of 30 seconds each.
			for age, want := range map[int64]bool{each.interval + 60: true, each.interval + 240: true, each.interval + 360: false} {
				stamp := strconv.FormatInt(time.Now().Unix()-age, 10)
				if err := os.WriteFile(filepath.Join(w.work, "alive"), []byte(stamp), 0o600); err != nil {
					t.Fatal(err)
				}
				if got := alive(); got != want {
					t.Errorf("a round %d s ago: alive=%v", age, got)
				}
			}
		})
	}
}

// Whoever reads the Secret may use its token for a while after reading it. Even one read just before it counts as
// stale must still be valid then: GitHub installation tokens live one hour.
func TestTokensOutliveTheirUse(t *testing.T) {
	const lifetime = 3600
	use := map[string]int64{
		"agentic-engineer": 0, // the gateway reads the Secret for every request
	}
	for _, w := range workloads {
		if w.staleAfter+use[w.identity] >= lifetime || w.interval+300 > w.staleAfter {
			t.Errorf("%s: a token may be used after it expires, or one failed refresh makes it stale", w.identity)
		}
	}
}

func TestManifests(t *testing.T) {
	eq := func(what string, got any, want string) {
		t.Helper()
		var w any
		if err := yaml.Unmarshal([]byte(want), &w); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, w) {
			raw, _ := json.Marshal(got)
			t.Errorf("%s: %s", what, raw)
		}
	}
	for _, w := range workloads {
		docs := render(t, w)
		for kind, ns := range map[string]string{"ServiceAccount": w.accountNamespace, "ConfigMap": w.accountNamespace, "Deployment": w.accountNamespace,
			"CiliumNetworkPolicy": w.accountNamespace, "Secret": w.namespace, "Role": w.namespace, "RoleBinding": w.namespace} {
			eq(w.identity+" "+kind+" namespace", at(t, docs[kind], "metadata", "namespace"), ns)
		}
		eq("the refresher may only write its one Secret", at(t, docs["Role"], "rules"),
			`[{apiGroups: [""], resources: [secrets], resourceNames: [`+w.secret+`], verbs: [patch]}]`)
		eq("only the refresher is bound", docs["RoleBinding"]["subjects"], `[{kind: ServiceAccount, name: github-token-refresher, namespace: `+w.accountNamespace+`}]`)
		eq("to that role", docs["RoleBinding"]["roleRef"], `{apiGroup: rbac.authorization.k8s.io, kind: Role, name: github-token-writer}`)
		eq("the admitted identity", at(t, docs["ServiceAccount"], "metadata", "name"), `github-token-refresher`)
		eq("no token on every pod", docs["ServiceAccount"]["automountServiceAccountToken"], `false`)
		secret := docs["Secret"]
		eq("its name", at(t, secret, "metadata", "name"), w.secret)
		if secret["data"] != nil || secret["stringData"] != nil || at(t, secret, "metadata", "annotations", "kustomize.toolkit.fluxcd.io/ssa") != "IfNotPresent" {
			t.Error("Flux must create the Secret empty, once, and never reset it")
		}
		if at(t, docs["ConfigMap"], "metadata", "annotations", "kustomize.toolkit.fluxcd.io/substitute") != "disabled" {
			t.Error("Flux would fill in the scripts' shell expansions")
		}
		pod := at(t, docs["Deployment"], "spec", "template", "spec").(map[string]any)
		eq("its account", pod["serviceAccountName"], `github-token-refresher`)
		eq("no automatic token", pod["automountServiceAccountToken"], `false`)
		eq("its volumes", pod["volumes"], `
- {name: script, configMap: {name: github-token-refresher}}
- {name: work, emptyDir: {medium: Memory, sizeLimit: 1Mi}}
- {name: broker-identity, projected: {sources: [{serviceAccountToken: {path: token, audience: "sts.${domain}", expirationSeconds: 600}}]}}
- {name: api-access, projected: {sources: [{serviceAccountToken: {path: token, expirationSeconds: 3600}}, {configMap: {name: kube-root-ca.crt, items: [{key: ca.crt, path: ca.crt}]}}]}}`)
		eq("where they are mounted", container(t, docs)["volumeMounts"], `
- {name: script, mountPath: /etc/github-token-refresher, readOnly: true}
- {name: broker-identity, mountPath: /var/run/secrets/broker, readOnly: true}
- {name: api-access, mountPath: /var/run/secrets/kube-api, readOnly: true}
- {name: work, mountPath: /work}`)
		for _, path := range []string{"/var/run/secrets/broker/token", "/var/run/secrets/kube-api", "/work"} {
			if !strings.Contains(at(t, docs["ConfigMap"], "data", "refresh.sh").(string), ":="+path+"}") {
				t.Error("the script does not look for", path)
			}
		}
		if pod["initContainers"] != nil || len(pod["containers"].([]any)) != 1 {
			t.Error("only the refresher may hold its tokens")
		}
		c := container(t, docs)
		eq("locked down", c["securityContext"], `{allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, runAsNonRoot: true, capabilities: {drop: [ALL]}}`)
		env, err := json.Marshal([]map[string]string{
			{"name": "BROKER", "value": "https://sts.${domain}"}, {"name": "SCOPE", "value": "devantler-tech"}, {"name": "IDENTITY", "value": w.identity},
			{"name": "NAMESPACE", "value": w.namespace}, {"name": "SECRET", "value": w.secret}, {"name": "DATA", "value": w.data},
			{"name": "INTERVAL", "value": strconv.FormatInt(w.interval, 10)}, {"name": "STALE_AFTER", "value": strconv.FormatInt(w.staleAfter, 10)},
		})
		if err != nil {
			t.Fatal(err)
		}
		eq("its settings", c["env"], string(env))
		eq("ready while its token is fresh", at(t, c, "readinessProbe", "exec", "command"), `[/bin/sh, /etc/github-token-refresher/fresh.sh]`)
		eq("alive while its loop comes round", at(t, c, "livenessProbe", "exec", "command"), `[/bin/sh, /etc/github-token-refresher/alive.sh]`)
		if c["envFrom"] != nil || !strings.Contains(c["image"].(string), "@sha256:") {
			t.Error("the image must be digest-pinned, with no environment from elsewhere")
		}
		policy := at(t, docs["CiliumNetworkPolicy"], "spec").(map[string]any)
		eq("closed both ways", policy["enableDefaultDeny"], `{ingress: true, egress: true}`)
		eq("for this pod", at(t, policy, "endpointSelector", "matchLabels"), `{app.kubernetes.io/name: github-token-refresher}`)
		if policy["ingress"] != nil || len(policy["egress"].([]any)) != 3 {
			t.Error("nothing may reach the refresher, and it has exactly three ways out")
		}
		eq("the broker", at(t, policy, "egress", 0, "toFQDNs"), `[{matchName: "sts.${domain}"}]`)
		eq("the API server", at(t, policy, "egress", 1, "toEntities"), `[kube-apiserver]`)
		eq("DNS for those", at(t, policy, "egress", 2, "toPorts", 0, "rules", "dns"), `[{matchName: "sts.${domain}"}, {matchPattern: "*.cluster.local"}]`)
	}
	for _, d := range at(t, read(t, "agentic-engineer/egress-policy-github.yaml"), "spec", "destinations").([]any) {
		if auth, ok := d.(map[string]any)["authentication"]; ok && at(t, auth, "secretKeyRef", "name") != "github-token" {
			t.Error("the gateway must not inject the broker's token before it is seen to be refreshed in production")
		}
	}
	// The refreshers wait for the broker, whose pods wait for apps. In a layer the platform waits for, they would
	// keep a rebuild, and the repair of a broken broker, waiting forever.
	for _, doc := range append(build(t, strings.TrimSuffix(apps, "/")), build(t, k8s+"providers/hetzner/infrastructure")...) {
		if at(t, doc, "metadata", "name") == "github-token-refresher" {
			t.Errorf("a layer the platform waits for applies the refresher's %s", doc["kind"])
		}
	}
	layers := map[string]map[string]any{}
	for _, doc := range build(t, k8s+"clusters/prod") {
		if doc["kind"] == "Kustomization" {
			layers[at(t, doc, "metadata", "name").(string)] = doc
		}
	}
	own := layers["github-tokens"]
	if own == nil || len(layers) < 8 {
		t.Fatal("did not read the layers", len(layers))
	}
	eq("the leaf's path", at(t, own, "spec", "path"), "providers/hetzner/github-tokens")
	eq("it waits for apps", at(t, own, "spec", "dependsOn"), "[{name: apps}]")
	eq("it reports a refresher without a token", at(t, own, "spec", "wait"), "true")
	eq("no deploy waits for it", at(t, own, "metadata", "annotations", "ksail.devantler.tech/reconcile-exclude"), "'true'")
	for name, layer := range layers {
		raw, err := json.Marshal(layer["spec"].(map[string]any)["dependsOn"])
		if err != nil || bytes.Contains(raw, []byte("github-tokens")) {
			t.Errorf("%s waits for the refreshers (%v)", name, err)
		}
	}
	// What the leaf applies is exactly one refresher per workload.
	if got := len(build(t, leaf)); got != 4*len(workloads) {
		t.Errorf("the leaf applies %d objects for %d workloads", got, len(workloads))
	}
	if raw, err := os.ReadFile(apps + "agentic-engineer/kustomization.yaml"); err != nil || !bytes.Contains(raw, []byte("\n  - github-token\n")) {
		t.Error("the app does not deploy github-token", err)
	}
	// Dark: until the token is seen to be refreshed in production, only the refresher's own files may name its Secret.
	named := 0
	err := filepath.WalkDir(k8s, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil || !bytes.Contains(raw, []byte("brokered-github-token")) {
			return err
		}
		named++
		if !strings.Contains(path, "/agentic-engineer/github-token/") && !strings.Contains(path, "/github-tokens/agentic-engineer/") {
			t.Errorf("%s names the refresher's Secret", path)
		}
		return nil
	})
	if err != nil || named != 3 {
		t.Errorf("%d files name the Secret, not the three of the refresher (%v)", named, err)
	}
}
