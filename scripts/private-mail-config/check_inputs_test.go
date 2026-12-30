package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// checkInputs writes the four inputs the check is given, and nothing else.
func checkInputs(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"settings.json":          settingsWithoutAliases,
		"administrator-password": strings.Repeat("A", 40),
		"relay-username":         "AKIAEXAMPLE000000000",
		"maintainer-aliases":     "former-a@example.test",
	} {
		writeCheckInput(t, dir, name, value)
	}
	return dir
}

func writeCheckInput(t *testing.T, dir, name, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

// storedObjects are a server's objects by kind and ID.
type storedObjects map[string]map[string]map[string]any

// checkServer holds what the setup declares with its own credentials, which
// differ from the check's placeholders, and records what the check sends it.
type checkServer struct {
	*httptest.Server
	mu       sync.Mutex
	users    map[string]bool
	requests []string
	// live is set when the server answers only then, as one that a setup starts.
	live func() bool
	// recoveryCredential identifies the throwaway credential written by the test initializer.
	recoveryCredential string
	// tasks says whether it accepts a task.
	tasks bool
}

// others are the accounts it holds beside the three the setup declares.
func newCheckServer(t *testing.T, change func(storedObjects), others ...map[string]any) *checkServer {
	t.Helper()
	return newStoredServer(t, "", change, others...)
}

// newStoredServer is newCheckServer for the server of a runtime version.
func newStoredServer(t *testing.T, version string, change func(storedObjects), others ...map[string]any) *checkServer {
	t.Helper()
	v := fixture()
	v.RuntimeVersion = version
	return newStoredServerWithInputs(t, v, change, others...)
}

func newStoredServerWithInputs(t *testing.T, v inputs, change func(storedObjects), others ...map[string]any) *checkServer {
	t.Helper()
	request, err := inventoryRequestFor(v.RuntimeVersion)
	if err != nil {
		t.Fatal(err)
	}
	v.MaintainerAliases = []string{"former-a"}
	v.accountIDs = map[string]string{"operator": "administrator-id", "maintainer": "maintainer-id", "agents": "agent-id"}
	plan, err := render(v)
	if err != nil {
		t.Fatal(err)
	}
	ops, err := planOperations(plan)
	if err != nil {
		t.Fatal(err)
	}
	refs := map[string]string{"domain": "domain", "mail-tls": "mail-tls", "mail-oidc-directory": "mail-oidc-directory"}
	stored := storedObjects{}
	store := func(object, id string, value any) {
		if stored[object] == nil {
			stored[object] = map[string]map[string]any{}
		}
		if stored[object][id] == nil {
			stored[object][id] = map[string]any{"id": id}
		}
		for key, field := range resolved(value, refs).(map[string]any) {
			stored[object][id][key] = field
		}
	}
	for _, op := range ops {
		switch {
		case op.Type == "upsert":
			for ref, value := range op.Value {
				store(op.Object, ref, value)
			}
		case op.Type == "update" && op.ID != "":
			store(op.Object, op.ID, op.Value)
		case op.Type == "update":
			store(op.Object, "singleton", op.Value)
		}
	}
	if change != nil {
		change(stored)
	}
	inventory := receivingInventory(append([]map[string]any{
		receivingOwner("administrator-id", "operator", map[string]any{}),
		receivingOwner("maintainer-id", "maintainer", map[string]any{"0": nativeAlias("former-a")}),
		receivingOwner("agent-id", "agents", map[string]any{}),
	}, others...), nil)
	if v.oidcIssuer != "" {
		app := applicationInventoryFixture()
		app["resourceUrl"] = "https://github.com/stalwartlabs/webui/releases/download/v2/webui.zip"
		app["oauthClientId"] = nativeOIDCClientID
		apps := withApplicationInventory(inventoryFixture(), app)["methodResponses"].([]any)
		copy(inventory["methodResponses"].([]any)[7:9], apps[7:9])
	}
	census, err := json.Marshal(inventory)
	if err != nil {
		t.Fatal(err)
	}
	if v.RuntimeVersion == "1.2.1" {
		census = bytes.ReplaceAll(census, []byte(`"tlsImplicit"`), []byte(`"implicitTls"`))
		census = bytes.ReplaceAll(census, []byte(`"enabled"`), []byte(`"enable"`))
	}
	s := &checkServer{users: map[string]bool{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.live != nil && !s.live() {
			panic(http.ErrAbortHandler)
		}
		if r.URL.Path == "/healthz/ready" {
			return
		}
		body, _ := io.ReadAll(r.Body)
		user, password, _ := r.BasicAuth()
		s.mu.Lock()
		s.users[user] = true
		s.requests = append(s.requests, string(body))
		s.mu.Unlock()
		expectedPassword := v.administratorPassword
		if user == "bootstrap" && s.recoveryCredential != "" {
			credential, err := os.ReadFile(s.recoveryCredential)
			if err != nil || len(credential) < 20 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			expectedPassword = string(credential)
		}
		if password != expectedPassword {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if bytes.Equal(body, request) {
			_, _ = w.Write(census)
			return
		}
		var call struct {
			Methods [][]json.RawMessage `json:"methodCalls"`
		}
		var args struct {
			IDs        []string `json:"ids"`
			Properties []string `json:"properties"`
		}
		var method, tag string
		if json.Unmarshal(body, &call) != nil || len(call.Methods) != 1 || json.Unmarshal(call.Methods[0][0], &method) != nil ||
			json.Unmarshal(call.Methods[0][1], &args) != nil || json.Unmarshal(call.Methods[0][2], &tag) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		object, verb, _ := strings.Cut(strings.TrimPrefix(method, "x:"), "/")
		var result map[string]any
		switch verb {
		case "query":
			ids := []string{}
			for id := range stored[object] {
				ids = append(ids, id)
			}
			result = map[string]any{"ids": ids, "total": len(ids), "position": 0}
		case "get":
			list := []any{}
			for _, id := range args.IDs {
				item := map[string]any{}
				for _, property := range args.Properties {
					if value, ok := stored[object][id][property]; ok {
						item[property] = value
					}
				}
				list = append(list, item)
			}
			result = map[string]any{"list": list, "notFound": []string{}}
		case "set":
			result = map[string]any{"notCreated": map[string]any{"rules": map[string]any{}}}
			if s.tasks && object == "Task" {
				result = map[string]any{"created": map[string]any{"rules": map[string]any{"id": "b"}}}
			}
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": []any{[]any{method, result, tag}}})
	}))
	t.Cleanup(s.Close)
	return s
}

func runCheck(dir, url string) (int, string) {
	var log bytes.Buffer
	status := command([]string{"check", "--input-dir", dir, "--url", url}, &log)
	return status, log.String()
}

func TestHourlyCheckVerifiesServingOIDCDiscovery(t *testing.T) {
	const issuer = "https://dex.platform.example.test"
	v, err := nativeOIDCInputs(t, issuer)
	if err != nil {
		t.Fatal(err)
	}
	dir := checkInputs(t)
	stored := newStoredServerWithInputs(t, v, nil)
	for _, tc := range []struct {
		name, metadata string
		httpStatus     int
		want           int
	}{
		{"external directory loaded", `{"issuer":"https://dex.platform.example.test","authorization_endpoint":"https://dex.platform.example.test/auth"}`, 200, checkMatches},
		{"local directory after a cold start", `{"issuer":"","authorization_endpoint":"/login"}`, 200, checkDrift},
		{"foreign authorization endpoint", `{"issuer":"https://dex.platform.example.test","authorization_endpoint":"https://wrong.example.test/auth"}`, 200, checkDrift},
		{"unavailable discovery", `{"private":"canary"}`, 503, checkUnknown},
		{"unusable discovery", `{"private":"canary"}`, 200, checkUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var discoveries atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/jmap" {
					stored.Config.Handler.ServeHTTP(w, r)
					return
				}
				discoveries.Add(1)
				if r.Method != http.MethodGet || r.URL.Path != "/api/discover/mail-sso-probe@example.test" ||
					r.Header.Get("Authorization") != "" || r.ContentLength != 0 {
					t.Errorf("expected anonymous browser discovery for the synthetic identity")
				}
				w.WriteHeader(tc.httpStatus)
				_, _ = io.WriteString(w, tc.metadata)
			}))
			defer server.Close()
			var log bytes.Buffer
			status := command([]string{"check", "--input-dir", dir, "--url", server.URL,
				"--runtime-version=1.2.1", "--web-hostname=" + v.webHostname,
				"--webmail-hostname=" + v.webmailHostname, "--oidc-issuer=" + issuer}, &log)
			if status != tc.want || discoveries.Load() != 1 {
				t.Fatalf("status %d after %d discovery requests: %s", status, discoveries.Load(), log.String())
			}
			if strings.Contains(log.String(), "example.test") || strings.Contains(log.String(), "canary") {
				t.Fatalf("the check printed private metadata: %s", log.String())
			}
		})
	}
}

// TestCheckNeedsOnlyItsFourInputs runs the check with no other account's
// password and no relay password, against a server set up with real ones. The
// setup still needs all of them.
func TestCheckNeedsOnlyItsFourInputs(t *testing.T) {
	dir := checkInputs(t)
	server := newCheckServer(t, nil)
	if status, log := runCheck(dir, server.URL); status != checkMatches || log != "Email configuration matches the declared configuration.\n" {
		t.Fatalf("status %d: %s", status, log)
	}
	if len(server.users) != 1 || !server.users["operator@example.test"] {
		t.Fatalf("check signed in as %v", server.users)
	}
	for name, placeholder := range checkPlaceholders {
		for _, request := range server.requests {
			if strings.Contains(request, placeholder) {
				t.Fatalf("the %s placeholder was sent to the server", name)
			}
		}
	}
	if _, err := loadInputs(dir); err == nil {
		t.Fatal("the setup accepted the check's reduced inputs")
	}
}

func TestCheckUsesOnlyTheMountedAPIKey(t *testing.T) {
	dir := checkInputs(t)
	key := "API_" + strings.Repeat("a", 48)
	if err := os.Remove(filepath.Join(dir, "administrator-password")); err != nil {
		t.Fatal(err)
	}
	writeCheckInput(t, dir, "drift-api-key", key)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/jmap" || r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("inventory request did not use the mounted API key")
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	var log bytes.Buffer
	args := []string{"check", "--input-dir", dir, "--url", server.URL, "--api-key"}
	want := "Email configuration check could not run: inventory read (HTTP 503)\n"
	if status := command(args, &log); status != checkUnknown || log.String() != want || requests.Load() != 1 {
		t.Fatalf("status %d after %d requests: %s", status, requests.Load(), log.String())
	}

	// A stale password on the mount is no fallback for a missing or invalid key.
	writeCheckInput(t, dir, "administrator-password", strings.Repeat("A", 40))
	for _, invalid := range []string{"", "API_a\nInjected: header"} {
		if invalid == "" {
			if err := os.Remove(filepath.Join(dir, "drift-api-key")); err != nil {
				t.Fatal(err)
			}
		} else {
			writeCheckInput(t, dir, "drift-api-key", invalid)
		}
		log.Reset()
		if status := command(args, &log); status != checkUnknown ||
			log.String() != "Email configuration check could not run: private inputs\n" || requests.Load() != 1 {
			t.Fatalf("status %d after %d requests: %s", status, requests.Load(), log.String())
		}
	}
}

// TestCheckNeverReadsTheOtherCredentials mounts them anyway: malformed,
// unreadable, or not even a file, none of them may be opened.
func TestCheckNeverReadsTheOtherCredentials(t *testing.T) {
	if len(checkPlaceholders) != 3 {
		t.Fatalf("want the three credentials the check must not read, got %d", len(checkPlaceholders))
	}
	for name := range checkPlaceholders {
		for kind, mount := range map[string]func(path string) error{
			"malformed":   func(path string) error { return os.WriteFile(path, []byte("private-canary !"), 0600) },
			"unreadable":  func(path string) error { return os.WriteFile(path, []byte("private-canary !"), 0) },
			"a directory": func(path string) error { return os.Mkdir(path, 0700) },
		} {
			t.Run(name+" "+kind, func(t *testing.T) {
				dir := checkInputs(t)
				if err := mount(filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
				v, err := loadCheckInputs(dir, false)
				if err != nil {
					t.Fatal("the check read a credential it does not need")
				}
				loaded := map[string]string{"maintainer-password": v.maintainerPassword, "agent-password": v.agentPassword, "relay-password": v.relayPassword}
				if loaded[name] != checkPlaceholders[name] {
					t.Fatal("the check took a credential it does not need from its mount")
				}
			})
		}
	}
}

// TestCheckReportsDrift covers the two inputs the check compares, the relay
// user name and the aliases, and a setting that comes from neither.
func TestCheckReportsDrift(t *testing.T) {
	for name, tc := range map[string]struct {
		change      func(storedObjects)
		input, list string
		object      string
	}{
		"setting changed by hand": {change: func(s storedObjects) { s["SpamPyzor"]["singleton"]["enable"] = true }, object: "SpamPyzor"},
		"stored relay user":       {change: func(s storedObjects) { s["MtaRoute"]["ses"]["authUsername"] = "AKIAEXAMPLE000000001" }, object: "MtaRoute"},
		"declared relay user":     {input: "relay-username", list: "AKIAEXAMPLE000000001", object: "MtaRoute"},
		"declared alias added":    {input: "maintainer-aliases", list: "former-a@example.test,later@example.test", object: "Account"},
		"filters may redirect":    {change: func(s storedObjects) { s["SieveUserInterpreter"]["singleton"]["maxRedirects"] = float64(1) }, object: "SieveUserInterpreter"},
		"domain makes keys again": {change: func(s storedObjects) {
			s["Domain"]["domain"]["dkimManagement"] = map[string]any{"@type": "Automatic"}
		}, object: "Domain"},
		"signing key made by hand": {change: func(s storedObjects) {
			s["DkimSignature"] = map[string]map[string]any{"key": {"id": "key", "domainId": "domain"}}
		}, object: "DkimSignature"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := checkInputs(t)
			if tc.input != "" {
				writeCheckInput(t, dir, tc.input, tc.list)
			}
			status, log := runCheck(dir, newCheckServer(t, tc.change).URL)
			if status != checkDrift || !strings.HasPrefix(log, "Email configuration drift in "+tc.object+":") {
				t.Fatalf("status %d: %s", status, log)
			}
			if strings.Contains(log, "AKIA") || strings.Contains(log, "@") {
				t.Fatal("drift report names a value")
			}
		})
	}
}

func TestCheckDetectsOnlyTheDisposableDriftRegistration(t *testing.T) {
	const hostname = "webmail.example.test"
	v := fixture()
	v.RuntimeVersion = "1.2.1"
	v.webmailHostname = hostname
	settings, err := json.Marshal(v.settings)
	if err != nil {
		t.Fatal(err)
	}
	dir := checkInputs(t)
	writeCheckInput(t, dir, "settings.json", string(settings))

	for _, test := range []struct {
		name, clientID, log string
		status              int
	}{
		{
			name: "unrelated registration", clientID: "another-service",
			log:    "The hourly mail check verified that no exercise registration is present.\nEmail configuration matches the declared configuration.\n",
			status: checkMatches,
		},
		{
			name: "disposable registration", clientID: "mail-drift-exercise-12345-12abcd3456abcd78",
			log:    "Email configuration drift: the disposable mail exercise registration is present.\n",
			status: checkDrift,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newStoredServerWithInputs(t, v, func(stored storedObjects) {
				stored["OAuthClient"]["fixture"] = map[string]any{"id": "fixture", "clientId": test.clientID}
			})
			var log bytes.Buffer
			status := command([]string{"check", "--input-dir", dir, "--url", server.URL, "--webmail-hostname", hostname}, &log)
			if status != test.status || !strings.Contains(log.String(), test.log) || strings.Contains(log.String(), test.clientID) {
				t.Fatalf("status %d: %s", status, log.String())
			}
		})
	}
}

// TestCheckReportsAnUndeclaredAccount covers what the setup itself accepts: an
// account beside the three it declares, such as a person's second mailbox. Its
// name is never printed, and it hides no other drift.
func TestCheckReportsAnUndeclaredAccount(t *testing.T) {
	account := func(kind string, domain any) map[string]any {
		owner := receivingOwner("second-id", "private-canary", map[string]any{})
		owner["@type"], owner["domainId"] = kind, domain
		return owner
	}
	for name, second := range map[string]map[string]any{
		"a person": account("User", "domain"), "a group": account("Group", "domain"), "without a domain": account("User", nil),
	} {
		t.Run(name, func(t *testing.T) {
			status, log := runCheck(checkInputs(t), newCheckServer(t, nil, second).URL)
			if status != checkDrift || log != "Email configuration drift: the server holds an account that is not declared.\n" {
				t.Fatalf("status %d: %s", status, log)
			}
		})
	}
	change := func(s storedObjects) { s["SpamPyzor"]["singleton"]["enable"] = true }
	status, log := runCheck(checkInputs(t), newCheckServer(t, change, account("User", "domain")).URL)
	if status != checkDrift || !strings.HasPrefix(log, "Email configuration drift in SpamPyzor:") {
		t.Fatalf("an undeclared account hid another drift: status %d: %s", status, log)
	}
}

// shortConnectWait keeps a test of an unreachable server short.
func shortConnectWait(t *testing.T, wait time.Duration) {
	t.Helper()
	previous := checkConnectWait
	checkConnectWait = wait
	t.Cleanup(func() { checkConnectWait = previous })
}

// closedPort holds a port that refuses connections until listen is called. Giving
// the port back in between would let another program take it.
func closedPort(t *testing.T) (address string, listen func() (net.Listener, error)) {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	held := os.NewFile(uintptr(fd), "held port")
	t.Cleanup(func() { _ = held.Close() })
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	name, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatal(err)
	}
	bound, ok := name.(*syscall.SockaddrInet4)
	if !ok {
		t.Fatalf("unexpected address %T", name)
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(bound.Port)), func() (net.Listener, error) {
		if err := syscall.Listen(fd, 16); err != nil {
			return nil, err
		}
		return net.FileListener(held)
	}
}

// TestCheckWaitsUntilTheServerAcceptsAConnection covers a server whose node does
// not admit the new pod yet. The connection is tried again; a refusal is not.
func TestCheckWaitsUntilTheServerAcceptsAConnection(t *testing.T) {
	address, listen := closedPort(t)
	var answers atomic.Int32
	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		answers.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	})}
	late := time.AfterFunc(700*time.Millisecond, func() {
		listener, err := listen()
		if err != nil {
			t.Error(err)
			return
		}
		_ = server.Serve(listener)
	})
	t.Cleanup(func() { late.Stop(); _ = server.Close() })
	status, log := runCheck(checkInputs(t), "http://"+address)
	if status != checkUnknown || log != "Email configuration check could not run: inventory read (HTTP 401)\n" || answers.Load() != 1 {
		t.Fatalf("status %d after %d answers: %s", status, answers.Load(), log)
	}
	shortConnectWait(t, 50*time.Millisecond)
	status, log = runCheck(checkInputs(t), "http://127.0.0.1:9")
	if status != checkUnknown || log != "Email configuration check could not run: server unreachable\n" {
		t.Fatalf("status %d: %s", status, log)
	}
}

func TestCheckReportsSanitizedInventoryReadFailure(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		handler      http.HandlerFunc
	}{
		{"HTTP failure", "HTTP 503", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "private response details", http.StatusServiceUnavailable)
		}},
		{"request failure", "request failed", func(http.ResponseWriter, *http.Request) {
			panic(http.ErrAbortHandler)
		}},
		{"invalid response", "invalid response body", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, strings.Repeat("x", 262145))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(tc.handler)
			defer server.Close()
			status, log := runCheck(checkInputs(t), server.URL)
			want := "Email configuration check could not run: inventory read (" + tc.reason + ")\n"
			if status != checkUnknown || log != want {
				t.Fatalf("status %d: %s", status, log)
			}
		})
	}
}

// TestCheckCannotRunWithoutItsInputs keeps a missing or malformed input from
// looking like a match or a drift, and from reaching the server at all.
func TestCheckCannotRunWithoutItsInputs(t *testing.T) {
	server := newCheckServer(t, nil)
	for name, malformed := range map[string]string{
		"settings.json":          `{"domain":"private-canary.test"`,
		"administrator-password": "private-canary",
		"relay-username":         "private-canary",
		"maintainer-aliases":     "private-canary@other.test",
	} {
		for kind, spoil := range map[string]func(t *testing.T, dir string){
			"missing": func(t *testing.T, dir string) {
				t.Helper()
				if err := os.Remove(filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
			},
			"malformed": func(t *testing.T, dir string) {
				t.Helper()
				writeCheckInput(t, dir, name, malformed)
			},
		} {
			t.Run(name+" "+kind, func(t *testing.T) {
				dir := checkInputs(t)
				spoil(t, dir)
				status, log := runCheck(dir, server.URL)
				if status != checkUnknown || log != "Email configuration check could not run: private inputs\n" {
					t.Fatalf("status %d: %s", status, log)
				}
			})
		}
	}
	if len(server.requests) != 0 {
		t.Fatal("an unusable input still reached the server")
	}
}
