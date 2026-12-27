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
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

const (
	k8s                   = "../../../k8s/"
	apps                  = k8s + "providers/hetzner/apps/"
	infraTenants          = k8s + "providers/hetzner/infrastructure/tenants"
	crossplaneCredentials = k8s + "bases/infrastructure/github-credentials/crossplane"
	agents                = k8s + "providers/hetzner/infrastructure/agents/"
	infra                 = k8s + "providers/hetzner/infrastructure/"
	leaf                  = k8s + "bases/infrastructure/github-credentials/runtime/tokens"
	credentialStage       = "infrastructure-operations"
	token                 = "ghs_ExampleInstallationToken0123456789"
	identity              = "header.broker-identity.ABCXYZ019_-z"
	apiToken              = "header.api-identity.ABCXYZ019_-z"
	// Both are the same for every workload, in the base.
	interval, staleAfter = 300, 1500
)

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
	// The leaf runs the refresher. An earlier stage applies its destination.
	refresher, destination, identity, namespace, accountNamespace, secret, data string
	fields                                                                      func(string) map[string]string
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

var workloads = []workload{
	{
		leaf + "/agentic-engineer", agents + "shared/github-token", "agentic-engineer", "agentic-engineer", "kagent-credentials",
		"brokered-github-token", `{token: .token, basic: ("x-access-token:" + .token | @base64)}`,
		// The gateway sends `Bearer <token>` and `Basic <base64 of user:token>`; a Secret adds its own base64.
		func(t string) map[string]string {
			return map[string]string{"token": b64(t), "basic": b64(b64("x-access-token:" + t))}
		},
	},
	{
		leaf + "/crossplane-github", crossplaneCredentials, "crossplane-github", "github-config", "github-config",
		"brokered-github-credentials", `{credentials: ({token: .token, owner: "devantler-tech"} | tojson)}`,
		func(t string) map[string]string {
			return map[string]string{"credentials": b64(`{"token":"` + t + `","owner":"devantler-tech"}`)}
		},
	},
	{
		leaf + "/kturbine", k8s + "bases/infrastructure/kturbine/github-token", "kturbine", "kturbine", "kturbine",
		"brokered-kturbine-token", `{token: .token}`,
		func(t string) map[string]string { return map[string]string{"token": b64(t)} },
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
		if doc != nil {
			docs = append(docs, doc)
		}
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

// A refresh that cannot be recorded is tried again after the short wait, instead of being ready or unready by an old record.
func TestReportsAnUnrecordedRefresh(t *testing.T) {
	for name, before := range map[string]func(*world){
		"cannot be opened": func(w *world) {
			if err := os.Mkdir(filepath.Join(w.work, "refreshed"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
		// As on a full volume: BusyBox's date writes nothing there and reports success.
		"stays empty": func(w *world) {
			if err := os.WriteFile(filepath.Join(w.dir, "bin", "date"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
	} {
		w := run(t, &world{answer: give(`{"token":"` + token + `"}`), apiStatus: 200, before: before})
		if w.err == nil || len(w.api) != 1 || !strings.Contains(w.out, "the refresh was not recorded") || strings.Contains(w.out, "refreshed the GitHub token") {
			t.Fatalf("%s: err=%v api=%d: %s", name, w.err, len(w.api), w.out)
		}
	}
}

// A token file that holds anything but a token is used for nothing: each line of curl's file is an option.
func TestRefusesAnythingButAToken(t *testing.T) {
	for name, content := range map[string]string{
		"nothing": "", "a space": "a.b c", "a quote": `a.b"c`, "a backslash": `a.b\c`, "a line break": "a.b\nc",
		"another option": "a.b.c\"\nproxy = \"http://127.0.0.1:1", "a carriage return": "a.b\rc", "a letter beyond ASCII": "a.b.\u00e9",
	} {
		for _, file := range []string{"identity", "access/token"} {
			w := run(t, &world{answer: give(`{"token":"` + token + `"}`), apiStatus: 200, files: map[string]string{file: content}})
			asked := 0
			if file != "identity" {
				asked = 1
			}
			if w.err == nil || len(w.broker) != asked || len(w.api) != 0 || !strings.Contains(w.out, "no usable token in") || (content != "" && strings.Contains(w.out, content)) {
				t.Errorf("%s in %s: err=%v broker=%d api=%d: %s", name, file, w.err, len(w.broker), len(w.api), w.out)
			}
		}
	}
}

type request struct{ method, uri, auth, contentType, body string }

type world struct {
	workload
	dir, work   string
	broker, api []request
	answer      func(http.ResponseWriter, *http.Request)
	apiStatus   int
	apiCA       []byte
	brokerCA    []byte
	loop        func(*world, *exec.Cmd)
	files       map[string]string
	before      func(*world)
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
	if w.brokerCA == nil {
		w.brokerCA = pemOf(broker.Certificate().Raw)
	}
	if w.apiCA == nil {
		w.apiCA = pemOf(api.Certificate().Raw)
	}
	data := at(t, docs["ConfigMap"], "data").(map[string]any)
	realCurl, err := exec.LookPath("curl")
	if err != nil {
		t.Fatal(err)
	}
	realJQ, err := exec.LookPath("jq")
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"refresh.sh": data["refresh.sh"].(string), "fresh.sh": data["fresh.sh"].(string), "alive.sh": data["alive.sh"].(string),
		"identity": identity, "access/token": apiToken, "access/ca.crt": string(w.apiCA),
		"broker-ca.crt": string(w.brokerCA),
		"bin/curl":      "#!/bin/sh\nprintf '%s\\n' \"$@\" >>'" + w.dir + "/args'\nexec '" + realCurl + "' \"$@\"\n",
		"bin/jq":        "#!/bin/sh\nprintf '%s\\n' \"$@\" >>'" + w.dir + "/args'\nexec '" + realJQ + "' \"$@\"\n",
		"work/keep":     "",
	} {
		if other, ok := w.files[name]; ok {
			content = other
		}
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
	if w.before != nil {
		w.before(w)
	}
	if w.loop != nil {
		// A group of its own, so that nothing the script started outlives the test.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		t.Cleanup(func() {
			if cmd.Process != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
		})
		w.loop(w, cmd)
		return w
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

// Today's installation tokens carry the App's ID and a signed document.
func TestWritesTheTokensGitHubIssues(t *testing.T) {
	for _, each := range []string{token, "ghs_1025824_" + strings.Repeat("eyJ", 60) + "." + strings.Repeat("aZ09-_", 60) + "." + strings.Repeat("b", 340)} {
		w := run(t, &world{answer: give(`{"token":"` + each + `","expires_at":"2026-11-30T00:00:00Z"}`), apiStatus: 200})
		if w.err != nil || len(w.api) != 1 || !strings.Contains(w.api[0].body, b64(each)) {
			t.Errorf("%v: %s: %+v", w.err, w.out, w.api)
		}
	}
}

// stop ends the script as the pod's end does, and fails the test if it does not obey.
func stop(t *testing.T, cmd *exec.Cmd, within time.Duration) {
	t.Helper()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	select {
	case err := <-ended:
		if err != nil {
			t.Error("stopped with", err)
		}
	case <-time.After(within):
		_ = cmd.Process.Kill()
		t.Error("did not stop within", within)
	}
}

// Waiting for the next round, which is almost all it does, it ends at once when the pod is stopped.
func TestStopsWhileItWaits(t *testing.T) {
	run(t, &world{apiStatus: 200, answer: give(`{"token":"` + token + `"}`), loop: func(w *world, cmd *exec.Cmd) {
		cmd.Args = cmd.Args[:2]
		cmd.Env = append(cmd.Env, "INTERVAL=600")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		is := func(name string) bool { _, err := os.Stat(filepath.Join(w.work, name)); return err == nil }
		// The round has ended once the token is written and its files are gone.
		for end := time.Now().Add(30 * time.Second); !is("refreshed") || is("response") || is("patch"); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				_ = cmd.Process.Kill()
				t.Fatal("the round did not end")
			}
		}
		time.Sleep(300 * time.Millisecond)
		stop(t, cmd, 10*time.Second)
	}})
}

// The loop tries again after a refusal, waits between attempts, and shows that it lives on each of them.
func TestLoop(t *testing.T) {
	var mu sync.Mutex
	asked := 0
	count := func() int { mu.Lock(); defer mu.Unlock(); return asked }
	run(t, &world{apiStatus: 200, answer: func(rw http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		asked++
		if asked%2 == 1 {
			rw.WriteHeader(500)
			return
		}
		_, _ = io.WriteString(rw, `{"token":"`+token+`"}`)
	}, loop: func(w *world, cmd *exec.Cmd) {
		cmd.Args = cmd.Args[:2] // without "once"
		cmd.Env = append(cmd.Env, "INTERVAL=1", "RETRY=1")
		began := time.Now()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		waitFor := func(what string, done func() bool) {
			t.Helper()
			for end := time.Now().Add(30 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
				if time.Now().After(end) {
					_ = cmd.Process.Kill()
					t.Fatal("waited in vain for", what)
				}
			}
		}
		exists := func() bool { _, err := os.Stat(filepath.Join(w.work, "alive")); return err == nil }
		waitFor("two attempts", func() bool { return count() >= 2 && exists() })
		if err := os.Remove(filepath.Join(w.work, "alive")); err != nil {
			t.Fatal(err)
		}
		waitFor("the next sign of life", exists)
		waitFor("four attempts", func() bool { return count() >= 4 })
		// Four attempts have three waits of a second between them.
		if took := time.Since(began); took < 3*time.Second {
			t.Errorf("four attempts in %s: the loop does not wait", took)
		}
		stop(t, cmd, 10*time.Second)
	}})
}

func TestWritesNothingElse(t *testing.T) {
	elsewhere := 0
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere++ }))
	defer other.Close()
	status := func(code int, body string) func(http.ResponseWriter, *http.Request) {
		return func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(code); _, _ = io.WriteString(rw, body) }
	}
	for name, answer := range map[string]func(http.ResponseWriter, *http.Request){
		"the gate's refusal":              status(403, "RBAC: access denied"),
		"an unauthenticated answer":       status(401, "Jwt is missing"),
		"a rate limit":                    status(429, ""),
		"a broker error":                  status(500, `{"token":"`+token+`"}`),
		"a created answer":                status(201, `{"token":"`+token+`"}`),
		"a page instead of JSON":          give("<html>ghs_"),
		"no token":                        give(`{}`),
		"an empty answer":                 give(``),
		"an empty token":                  give(`{"token":""}`),
		"a token that is not a string":    give(`{"token":["` + token + `"]}`),
		"a personal token":                give(`{"token":"` + strings.Replace(token, "s", "p", 1) + `"}`),
		"a token with a line break":       give(`{"token":"` + token + `\nX-Injected: 1"}`),
		"a token with a trailing newline": give(`{"token":"` + token + `\n"}`),
		"a short token":                   give(`{"token":"ghs_short"}`),
		"something before the token":      give(`{"token":"x` + token + `"}`),
		"something after the token":       give(`{"token":"` + token + ` x"}`),
		"a good answer after a bad one":   give(`{"token":"bad"}{"token":"` + token + `"}`),
		"a bad answer after a good one":   give(`{"token":"` + token + `"}{"token":"bad"}`),
		"two good answers":                give(`{"token":"` + token + `"}{"token":"` + token + `"}`),
		"a redirect":                      func(rw http.ResponseWriter, r *http.Request) { http.Redirect(rw, r, other.URL, http.StatusFound) },
		"a redirect that keeps the method": func(rw http.ResponseWriter, r *http.Request) {
			http.Redirect(rw, r, other.URL, http.StatusTemporaryRedirect)
		},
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

func TestSendsNothingToAnUntrustedServer(t *testing.T) {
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
		t.Fatalf("API server: err=%v api=%+v", w.err, w.api)
	}
	w = run(t, &world{answer: give(`{"token":"` + token + `"}`), apiStatus: 200, brokerCA: pemOf(raw)})
	if w.err == nil || len(w.broker) != 0 || len(w.api) != 0 {
		t.Fatalf("broker: err=%v broker=%+v api=%+v", w.err, w.broker, w.api)
	}
}

func TestReadiness(t *testing.T) {
	for _, each := range workloads {
		t.Run(each.identity, func(t *testing.T) {
			w := run(t, &world{workload: each, answer: give(`{"token":"` + token + `"}`), apiStatus: 200})
			fresh := func() error {
				cmd := exec.Command("/bin/sh", filepath.Join(w.dir, "fresh.sh"))
				cmd.Env = []string{"WORK=" + w.work, "PATH=" + os.Getenv("PATH"), "STALE_AFTER=" + strconv.FormatInt(staleAfter, 10)}
				return cmd.Run()
			}
			if err := fresh(); err != nil {
				t.Fatal("not ready right after a refresh:", err)
			}
			for age, ready := range map[int64]bool{interval: true, staleAfter - 60: true, staleAfter + 60: false, 7200: false} {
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
				cmd.Env = []string{"WORK=" + w.work, "PATH=" + os.Getenv("PATH"), "INTERVAL=" + strconv.FormatInt(interval, 10)}
				return cmd.Run() == nil
			}
			if !alive() {
				t.Fatal("not alive right after a refused attempt")
			}
			// An attempt takes at most a minute: two requests of 30 seconds each.
			for age, want := range map[int64]bool{interval + 60: true, interval + 240: true, interval + 360: false} {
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
		"agentic-engineer": 300, // the gateway keeps a credential for five minutes (agentgateway v1.7.0)
		// provider-upjet-github v0.24.0 keeps a client for 30 minutes (tfSetupCacheTTL).
		"crossplane-github": 1800,
		// The engine reads the mounted file before every call, and the kubelet renews that within two minutes.
		"kturbine": 600,
	}
	for _, w := range workloads {
		if use, known := use[w.identity]; !known || staleAfter+use >= lifetime || interval+300 > staleAfter {
			t.Errorf("%s: unknown use, a token may be used after it expires, or one failed refresh makes it stale", w.identity)
		}
	}
	provider, err := os.ReadFile(k8s + "bases/infrastructure/crossplane/provider.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(provider, []byte("provider-upjet-github:v0.24.0@sha256:")) {
		t.Error("the provider moved: read its client cache (internal/clients/github.go, tfSetupCacheTTL) again before changing this")
	}
}

// reviewed is everything a refresher is made of, as it is rendered: the Flux layer that applies it, its pod, identity
// and way out, and the Secret it fills with the right to fill it. The scripts are run by the tests above, so only
// their names are kept. Of an image its repository is kept, and whether it has a digest: its version moves on its own.
func reviewed(t *testing.T) map[string]any {
	t.Helper()
	plain := func(docs []map[string]any) []any {
		out := []any{}
		for _, doc := range docs {
			switch doc["kind"] {
			case "ConfigMap":
				names := []string{}
				for name := range at(t, doc, "data").(map[string]any) {
					names = append(names, name)
				}
				sort.Strings(names)
				doc["data"] = names
			case "Deployment":
				c := at(t, doc, "spec", "template", "spec", "containers", 0).(map[string]any)
				c["image"] = regexp.MustCompile(`:[\w.-]+@sha256:[0-9a-f]{64}$`).ReplaceAllString(c["image"].(string), " by digest")
			}
			out = append(out, doc)
		}
		return out
	}
	var layer []map[string]any
	for _, doc := range build(t, k8s+"clusters/prod") {
		if doc["kind"] == "Kustomization" && at(t, doc, "metadata", "name") == credentialStage {
			layer = append(layer, doc)
		}
	}
	var refreshers, operations []map[string]any
	if len(layer) == 1 {
		operations = build(t, k8s+at(t, layer[0], "spec", "path").(string))
		for _, doc := range operations {
			// KTurbine's own objects are kturbine-place's to review.
			engine := at(t, doc, "metadata", "namespace") == "kturbine" && strings.HasPrefix(at(t, doc, "metadata", "name").(string), "kturbine-")
			if at(t, doc, "metadata", "namespace") != "github-broker" && !engine {
				refreshers = append(refreshers, doc)
			}
		}
	}
	all := map[string]any{"layer": plain(layer), "applied by the layer": plain(refreshers)}
	appObjects := build(t, apps)
	resourceKey := func(doc map[string]any) string {
		return fmt.Sprint(doc["apiVersion"], "/", doc["kind"], "/", at(t, doc, "metadata", "namespace"), "/", at(t, doc, "metadata", "name"))
	}
	operationResources := make(map[string]map[string]any, len(operations))
	for _, doc := range operations {
		operationResources[resourceKey(doc)] = doc
	}
	for _, w := range workloads {
		destination := build(t, w.destination)
		if w.destination == crossplaneCredentials {
			// Review the effective production objects while preserving their existing Flux owner.
			for i, doc := range destination {
				key := resourceKey(doc)
				effective, ok := operationResources[key]
				if !ok {
					t.Fatalf("the production operations stage does not render %s", key)
				}
				destination[i] = effective
			}
		}
		all["filled for "+w.identity] = plain(destination)
	}
	// Where the gateway puts the tokens of the agents and of the Claude lane: which servers get one, and in which form.
	var gateway []map[string]any
	for _, docs := range [][]map[string]any{appObjects, build(t, infra), build(t, infraTenants)} {
		for _, doc := range docs {
			if raw, err := json.Marshal(doc); err != nil || doc["kind"] == "EgressPolicy" && bytes.Contains(raw, []byte(`"brokered-`)) {
				gateway = append(gateway, doc)
			}
		}
	}
	all["given by the gateway"] = plain(gateway)
	return all
}

func TestManifests(t *testing.T) {
	raw, err := json.MarshalIndent(reviewed(t), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	golden, err := os.ReadFile("reviewed.json")
	if err != nil {
		t.Fatal(err)
	}
	var now, want any
	if json.Unmarshal(raw, &now) != nil || json.Unmarshal(golden, &want) != nil {
		t.Fatal("the reviewed document cannot be read")
	}
	if !reflect.DeepEqual(now, want) {
		t.Errorf("what is rendered is not what was reviewed. Review each change, then write this to reviewed.json:\n%s", raw)
	}
	for _, w := range workloads {
		docs := render(t, w)
		script := at(t, docs["ConfigMap"], "data", "refresh.sh").(string)
		for _, path := range []string{"/var/run/secrets/broker/token", "/var/run/secrets/kube-api", "/work", "https://kubernetes.default.svc"} {
			if !strings.Contains(script, ":="+path+"}") {
				t.Error("the script does not look for", path)
			}
		}
		// A broker or API server that does not answer must not hold the loop, and neither must be asked in a tight one.
		if strings.Count(script, "--max-time 30 ") != 2 || !strings.Contains(script, `"${RETRY:=60}"`) || !strings.Contains(script, "\numask 077\n") {
			t.Error("the script's limits changed")
		}
		env := container(t, docs)["env"].([]any)
		for name, want := range map[string]int64{"INTERVAL": interval, "STALE_AFTER": staleAfter} {
			if !slices.ContainsFunc(env, func(e any) bool {
				return at(t, e, "name") == name && at(t, e, "value") == strconv.FormatInt(want, 10)
			}) {
				t.Errorf("%s is not the %d these tests prove", name, want)
			}
		}
	}
	// What is applied is every workload's refresher exactly as it is built alone, and nothing else: built together,
	// kustomize can change one for the other's sake.
	applied := map[string]any{}
	for _, doc := range build(t, leaf) {
		applied[fmt.Sprint(doc["apiVersion"], " ", doc["kind"], " ", at(t, doc, "metadata", "namespace"), "/", at(t, doc, "metadata", "name"))] = doc
	}
	alone := map[string]any{}
	for _, w := range workloads {
		for _, doc := range build(t, w.refresher) {
			alone[fmt.Sprint(doc["apiVersion"], " ", doc["kind"], " ", at(t, doc, "metadata", "namespace"), "/", at(t, doc, "metadata", "name"))] = doc
			if at(t, doc, "metadata", "namespace") != w.accountNamespace {
				t.Errorf("%s has a %s in another namespace than %s", w.identity, doc["kind"], w.accountNamespace)
			}
		}
	}
	if len(alone) != 4*len(workloads) || !reflect.DeepEqual(applied, alone) {
		for name := range alone {
			if !reflect.DeepEqual(applied[name], alone[name]) {
				t.Error("is applied otherwise than it is built alone:", name)
			}
		}
		t.Errorf("%d objects are applied, %d built alone", len(applied), len(alone))
	}
	// Credential recovery starts after infrastructure services. Serving stages
	// cannot wait on the broker or refreshers during a rebuild or repair.
	identity := func(doc map[string]any) string {
		meta := doc["metadata"].(map[string]any)
		return fmt.Sprint(doc["apiVersion"], " ", doc["kind"], " ", meta["namespace"], "/", meta["name"])
	}
	own := map[string]bool{}
	for _, doc := range build(t, leaf) {
		own[identity(doc)] = true
	}
	crossplaneDestination := map[string]bool{}
	for _, doc := range build(t, crossplaneCredentials) {
		crossplaneDestination[identity(doc)] = true
	}
	layers := 0
	for _, doc := range build(t, k8s+"clusters/prod") {
		if doc["kind"] != "Kustomization" {
			continue
		}
		layers++
		name := at(t, doc, "metadata", "name").(string)
		depends, err := json.Marshal(doc["spec"].(map[string]any)["dependsOn"])
		if err != nil || bytes.Contains(depends, []byte(credentialStage)) {
			t.Errorf("%s waits for the refreshers (%v)", name, err)
		}
		if name == credentialStage {
			if !reflect.DeepEqual(
				doc["spec"].(map[string]any)["dependsOn"],
				[]any{map[string]any{"name": "infrastructure-services"}},
			) || at(t, doc, "spec", "wait") != false {
				t.Error("credential operations must wait for infrastructure-services independently of apps")
			}
			continue
		}
		for _, applied := range build(t, k8s+at(t, doc, "spec", "path").(string)) {
			raw, err := json.Marshal(applied)
			key := identity(applied)
			if err != nil || own[key] || bytes.Contains(raw, []byte("/etc/github-token-refresher/refresh.sh")) {
				t.Errorf("%s also applies %s", name, key)
			}
			if crossplaneDestination[key] {
				t.Errorf("%s competes with infrastructure operations for the credential bundle %s", name, key)
			}
		}
	}
	if layers < 8 || len(own) != 4*len(workloads) {
		t.Error("did not read the layers", layers)
	}
	for file, entry := range map[string]string{
		agents + "shared/kustomization.yaml":                    "\n  - github-token\n",
		infraTenants + "/kustomization.yaml":                    "\n  - ../../../../bases/infrastructure/tenants/\n",
		k8s + "bases/infrastructure/tenants/kustomization.yaml": "\n  - github-config/\n",
	} {
		if raw, err := os.ReadFile(file); err != nil || !bytes.Contains(raw, []byte(entry)) {
			t.Errorf("%s does not deploy %s (%v)", file, strings.TrimSpace(entry), err)
		}
	}
	// Crossplane's provider would work anonymously with a missing key or a document without a token.
	for _, doc := range build(t, crossplaneCredentials) {
		if doc["kind"] == "Secret" {
			data, _ := doc["stringData"].(map[string]any)
			first, ok := data["credentials"].(string)
			if !ok || first == "" || json.Valid([]byte(first)) {
				t.Errorf("the Secret starts with %q, which the provider does not refuse", first)
			}
		}
	}
	// Only the refresher's own files, and the gateway's policy for its lane, may name its Secret. What names Crossplane's
	// is a ProviderConfig of devantler-tech/.github.
	for _, w := range workloads {
		allowed := map[string]int{filepath.Clean(w.destination): 2, filepath.Clean(w.refresher): 1}
		switch w.identity {
		case "kturbine":
			// The engine's own Pods mount it.
			allowed[filepath.Clean(k8s+"bases/infrastructure/kturbine/run")] = 1
			allowed[filepath.Clean(k8s+"bases/infrastructure/kturbine/run/compare")] = 1
		case "agentic-engineer":
			allowed[filepath.Join(filepath.Dir(w.destination), "egress-policy-github.yaml")] = 1
		}
		named := map[string]int{}
		err = filepath.WalkDir(k8s, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			raw, err := os.ReadFile(path)
			if err != nil || !bytes.Contains(raw, []byte(w.secret)) {
				return err
			}
			if allowed[path] > 0 {
				named[path]++
			} else {
				named[filepath.Dir(path)]++
			}
			return nil
		})
		if err != nil || !reflect.DeepEqual(named, allowed) {
			t.Errorf("the Secret %s is named in %v, not in %v (%v)", w.secret, named, allowed, err)
		}
	}
}
