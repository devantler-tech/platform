package namespaceinventory

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func fixtureConfig(server *httptest.Server) *clientcmdapi.Config {
	raw := clientcmdapi.NewConfig()
	raw.Clusters["prod"] = &clientcmdapi.Cluster{Server: server.URL, CertificateAuthorityData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}
	raw.AuthInfos["fixture-admin"] = &clientcmdapi.AuthInfo{Token: "private-fixture-token"}
	raw.Contexts["admin@prod"] = &clientcmdapi.Context{Cluster: "prod", AuthInfo: "fixture-admin"}
	// The current context must never choose the credential or destination.
	raw.CurrentContext = "unselected"
	return raw
}

func TestNativeClientUsesInlineTokenOrCertificateWithVerifiedTLS(t *testing.T) {
	for _, mode := range []string{"token", "certificate"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode == "token" && r.Header.Get("Authorization") != "Bearer private-fixture-token" {
					t.Error("inline token did not reach the reviewed TLS peer")
				}
				if mode == "certificate" && (r.TLS == nil || len(r.TLS.PeerCertificates) == 0) {
					t.Error("inline client certificate was not used")
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequestClientCert}
			server.StartTLS()
			t.Cleanup(server.Close)
			raw := fixtureConfig(server)
			if mode == "certificate" {
				key, err := x509.MarshalPKCS8PrivateKey(server.TLS.Certificates[0].PrivateKey)
				if err != nil {
					t.Fatal(err)
				}
				auth := raw.AuthInfos["fixture-admin"]
				auth.Token = ""
				auth.ClientCertificateData = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
				auth.ClientKeyData = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})
			}
			client, endpoint, err := newProductionClient(raw)
			if err != nil {
				t.Fatal(err)
			}
			response, err := client.Get(endpoint.String() + "/api")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.Copy(io.Discard, response.Body); err != nil {
				t.Fatal(err)
			}
			if err := response.Body.Close(); err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != http.StatusNoContent {
				t.Fatal("native TLS request failed")
			}
		})
	}
}

func TestNativeClientRefusesDynamicExternalOrAmbiguousCredentials(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("credential validation issued an HTTP request") }))
	t.Cleanup(server.Close)
	for _, failure := range []string{"missing context", "external CA", "insecure TLS", "proxy override", "exec plugin", "auth provider", "token file", "certificate file", "key file", "impersonation", "basic auth", "no inline auth", "partial certificate", "mixed auth", "opaque API root"} {
		t.Run(failure, func(t *testing.T) {
			raw := fixtureConfig(server)
			cluster, auth := raw.Clusters["prod"], raw.AuthInfos["fixture-admin"]
			switch failure {
			case "missing context":
				delete(raw.Contexts, "admin@prod")
			case "external CA":
				cluster.CertificateAuthority = "/never/read"
			case "insecure TLS":
				cluster.InsecureSkipTLSVerify = true
			case "proxy override":
				cluster.ProxyURL = "http://unreviewed.invalid"
			case "exec plugin":
				auth.Exec = &clientcmdapi.ExecConfig{Command: "must-not-execute"}
			case "auth provider":
				auth.AuthProvider = &clientcmdapi.AuthProviderConfig{Name: "must-not-refresh"}
			case "token file":
				auth.TokenFile = "/never/read"
			case "certificate file":
				auth.ClientCertificate = "/never/read"
			case "key file":
				auth.ClientKey = "/never/read"
			case "impersonation":
				auth.Impersonate = "other-user"
			case "basic auth":
				auth.Username, auth.Password = "other-user", "private-fixture-password"
			case "no inline auth":
				auth.Token = ""
			case "partial certificate":
				auth.ClientCertificateData = []byte("partial")
			case "mixed auth":
				auth.ClientCertificateData, auth.ClientKeyData = []byte("certificate"), []byte("key")
			case "opaque API root":
				cluster.Server = "https:opaque-destination"
			}
			if _, _, err := newProductionClient(raw); err == nil {
				t.Fatal("unsupported credential profile accepted")
			} else if strings.Contains(err.Error(), "private-fixture") || strings.Contains(err.Error(), "/never/read") {
				t.Fatal("credential detail escaped through error")
			}
		})
	}
}

func emailRecoveryDispatch() map[string]string {
	return map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main",
		"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
		"GITHUB_ACTOR":                "devantler",
		"GITHUB_WORKFLOW_REF":         "devantler-tech/platform/.github/workflows/verify-email-data-recovery.yaml@refs/heads/main",
		"EMAIL_DATA_RECOVERY_CONFIRM": "verify-email-data-recovery",
		"GITHUB_SHA":                  "0123456789abcdef0123456789abcdef01234567", "GITHUB_RUN_ID": "45123456789",
		"KUBECONFIG": "/dev/shm/email-data-recovery.Ab12Cd34/kubeconfig",
	}
}

// The Email loader admits only its own confirmed dispatch and private path;
// every refusal happens before a credential file is read.
func TestEmailRecoveryLoaderRefusesOutsideItsConfirmedDispatch(t *testing.T) {
	for _, change := range []struct{ key, value string }{
		{"GITHUB_WORKFLOW_REF", "devantler-tech/platform/.github/workflows/observe-longhorn-migration-headroom.yaml@refs/heads/main"},
		{"GITHUB_ACTOR", "another"},
		{"GITHUB_RUN_ATTEMPT", "2"},
		{"EMAIL_DATA_RECOVERY_CONFIRM", "observe-email-data-recovery"},
		{"GITHUB_SHA", "main"},
		{"KUBECONFIG", "/dev/shm/longhorn-v2.Ab12Cd34/kubeconfig"},
		{"KUBECONFIG", "/dev/shm/email-data-recovery.Ab12Cd34/../kubeconfig"},
	} {
		env := emailRecoveryDispatch()
		env[change.key] = change.value
		if client, _, err := LoadEmailRecoveryClient(func(key string) string { return env[key] }); err == nil || client != nil {
			t.Fatalf("Email loader admitted %s=%s", change.key, change.value)
		}
	}
}

func TestEmailRecoveryLoaderBuildsTheFixedClient(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the protected credential directory is Linux memory-backed storage")
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("loader contacted an API") }))
	t.Cleanup(server.Close)
	directory, err := os.MkdirTemp("/dev/shm", "email-data-recovery.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(directory); err != nil {
			t.Error(err)
		}
	})
	raw, err := clientcmd.Write(*fixtureConfig(server))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "kubeconfig")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	env := emailRecoveryDispatch()
	env["KUBECONFIG"] = path
	client, endpoint, err := LoadEmailRecoveryClient(func(key string) string { return env[key] })
	if err != nil || client == nil || endpoint == nil || endpoint.String() != server.URL {
		t.Fatal("confirmed Email dispatch could not construct its fixed client:", err)
	}
}

func TestBenchmarkDirectClientPinsAddressAndNeverFollowsRedirect(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the old endpoint must not receive direct-client credentials")
	}))
	t.Cleanup(server.Close)
	raw := fixtureConfig(server)
	raw.Clusters["prod"].TLSServerName = "old-dns-name.invalid"
	direct := netip.MustParseAddr("203.0.113.10")
	client, endpoint, err := newProductionClientAt(raw, direct, "")
	if err != nil || endpoint.String() != "https://203.0.113.10:6443" {
		t.Fatalf("direct endpoint is not pinned: %v", err)
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/version", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(request)
	if response != nil {
		_ = response.Body.Close()
	}
	if err == nil {
		t.Fatal("direct client accepted a request for a different peer")
	}
	if !errors.Is(client.CheckRedirect(nil, nil), http.ErrUseLastResponse) {
		t.Fatal("direct client permits a redirect")
	}
	for _, test := range []struct{ method, query string }{
		{http.MethodPatch, ""},
		{http.MethodPatch, "?dryRun=All&dryRun="},
		{http.MethodDelete, "?dryRun=All"},
	} {
		req, err := http.NewRequestWithContext(t.Context(), test.method, endpoint.String()+"/api/v1/persistentvolumes/scratch"+test.query, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(req)
		if response != nil {
			_ = response.Body.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "only observations and server dry-runs") {
			t.Fatal("direct API client did not reject a write-capable request locally")
		}
	}
}

func TestDirectAPIAllowsOnlyScopedReclaimAliasDryRuns(t *testing.T) {
	const pv = "/api/v1/persistentvolumes"
	const pvc = "/api/v1/namespaces/longhorn-benchmark/persistentvolumeclaims"
	const dryRun = "?dryRun=All"
	for _, test := range []struct {
		name, path, query, contentType string
		granted, want                  bool
	}{
		{"PV alias", pv, dryRun, "application/json", true, true},
		{"PVC alias", pvc, dryRun, "application/json", true, true},
		{"other operation", pv, dryRun, "application/json", false, false},
		{"persisted create", pv, "", "application/json", true, false},
		{"ambiguous dry-run", pv, "?dryRun=All&dryRun=", "application/json", true, false},
		{"named PV", pv + "/alias", dryRun, "application/json", true, false},
		{"other PVC namespace", "/api/v1/namespaces/other/persistentvolumeclaims", dryRun, "application/json", true, false},
		{"encoded collection", "/api/v1/%70ersistentvolumes", dryRun, "application/json", true, false},
		{"non-JSON request", pvc, dryRun, "application/yaml", true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			const host = "203.0.113.10:6443"
			calls := 0
			var scope directCreateScope
			if test.granted {
				scope = directReclaimCreate
			}
			peer := directAPIPeer{host: host, createScope: scope, transport: transportFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: http.StatusForbidden}, nil
			})}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://"+host+test.path+test.query, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", test.contentType)
			_, err = peer.RoundTrip(req)
			if (err == nil) != test.want || (calls == 1) != test.want {
				t.Fatalf("transport calls=%d, error=%v", calls, err)
			}
		})
	}
}

func TestBenchmarkCredentialLoaderRefusesOutsideProtectedDispatch(t *testing.T) {
	if _, _, err := LoadBenchmarkAdmissionClient(func(string) string { return "" }, netip.MustParseAddr("203.0.113.10"), ""); err == nil {
		t.Fatal("direct credential loader admitted an unverified dispatch")
	}
}

func TestRustFSCopyAdmissionBindsTheExactCompletedStage(t *testing.T) {
	const ready = "fixed benchmark admission credentials and direct IPv4 peer are required"
	for _, trial := range []struct {
		stage, confirmation, node, operation string
		admitted                             bool
	}{
		{stage: "99", confirmation: "migrate-rustfs-v2:99", admitted: true},
		{stage: "98", confirmation: "migrate-rustfs-v2:99"},
		{stage: "100", confirmation: "migrate-rustfs-v2:100"},
		{stage: "99", confirmation: "observe-rustfs-v2"},
		{stage: "99", confirmation: "migrate-rustfs-v2:99", node: "prod-worker-1"},
		{stage: "99", confirmation: "resume-rustfs-v2:99:98", operation: "resume-rustfs-v2", admitted: true},
		{stage: "99", confirmation: "resume-rustfs-v2:99:100", operation: "resume-rustfs-v2"},
		{stage: "99", confirmation: "resume-rustfs-v2:99:99", operation: "resume-rustfs-v2"},
		{stage: "97", confirmation: "resume-rustfs-v2:99:98", operation: "resume-rustfs-v2"},
		{stage: "99", confirmation: "restore-rustfs-original:99:98", operation: "restore-rustfs-original", admitted: true},
		{stage: "99", confirmation: "resume-rustfs-v2:99:98", operation: "restore-rustfs-original"},
	} {
		env := nativeSeedAdmissionDispatch()
		env["GITHUB_RUN_ID"] = "100"
		env["LONGHORN_V2_OPERATION"] = "migrate-rustfs-v2"
		if trial.operation != "" {
			env["LONGHORN_V2_OPERATION"] = trial.operation
		}
		env["LONGHORN_V2_CONFIRM"], env["LONGHORN_V2_NODE"] = trial.confirmation, trial.node
		client, endpoint, err := LoadBenchmarkAdmissionClient(func(key string) string { return env[key] },
			netip.MustParseAddr("203.0.113.10"), trial.stage)
		if client != nil || endpoint != nil || err == nil || (err.Error() == ready) != trial.admitted {
			t.Fatalf("the exact protected RustFS stage binding was not enforced for %#v: %v", trial, err)
		}
	}
}

func nativeSeedAdmissionDispatch() map[string]string {
	return map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main",
		"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
		"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
		"GITHUB_SHA":          strings.Repeat("a", 40), "GITHUB_RUN_ID": "1234",
		"LONGHORN_V2_OPERATION": "prepare-native-v1-seed", "LONGHORN_V2_CONFIRM": "prepare-longhorn-native-v1-seed",
		// Deliberately invalid: no credential file may be opened by this test.
		"KUBECONFIG": "private-credential-path-canary",
	}
}

func TestCNPGStreamingAdmissionRequiresTheExactBackupScope(t *testing.T) {
	const op = "backup-v2-database-stream"
	for _, trial := range []struct {
		database, confirmationDatabase, node, original string
		want                                           bool
	}{
		{"substrate-db", "substrate-db", "prod-worker-1", "", true},
		{"kagent-db", "kagent-db", "prod-worker-3", "", true},
		{"substrate-db", "kagent-db", "prod-worker-1", "", false},
		{"portal-preview-db", "portal-preview-db", "prod-worker-1", "", false},
		{"substrate-db", "substrate-db", "prod-worker-4", "", false},
		{"substrate-db", "substrate-db", "prod-worker-1", "99", false},
	} {
		env := nativeSeedAdmissionDispatch()
		env["LONGHORN_V2_OPERATION"] = op
		env["LONGHORN_V2_DATABASE"] = trial.database
		env["LONGHORN_V2_CONFIRM"] = op + ":" + trial.confirmationDatabase + ":" + strings.Repeat("b", 64) + ":" + trial.node
		_, _, err := LoadBenchmarkAdmissionClient(func(key string) string { return env[key] }, netip.MustParseAddr("203.0.113.10"), trial.original)
		reached := err != nil && err.Error() == "fixed benchmark admission credentials and direct IPv4 peer are required"
		if reached != trial.want {
			t.Errorf("%+v reached credential validation = %t: %v", trial, reached, err)
		}
	}
}

func TestNativeSeedReachesTheExistingAdmissionCredentialBoundary(t *testing.T) {
	valid := nativeSeedAdmissionDispatch()
	getenv := func(key string) string { return valid[key] }
	client, endpoint, err := LoadBenchmarkAdmissionClient(getenv, netip.MustParseAddr("203.0.113.10"), "")
	if client != nil || endpoint != nil || err == nil || err.Error() != "fixed benchmark admission credentials and direct IPv4 peer are required" {
		t.Fatal("the confirmed seed did not reach the unchanged credential boundary:", err)
	}
	benchmark := func(key string) string {
		if key == "LONGHORN_V2_OPERATION" {
			return "benchmark-v1"
		}
		if key == "LONGHORN_V2_CONFIRM" {
			return "benchmark-longhorn-storage"
		}
		return valid[key]
	}
	if client, endpoint, err := LoadBenchmarkAdmissionClient(benchmark, netip.MustParseAddr("203.0.113.10"), ""); client != nil || endpoint != nil || err == nil || err.Error() != "fixed benchmark admission credentials and direct IPv4 peer are required" {
		t.Fatal("the original confirmed benchmark lost its credential boundary:", err)
	}
	for _, key := range []string{"GITHUB_ACTIONS", "GITHUB_EVENT_NAME", "GITHUB_REF", "GITHUB_REPOSITORY", "GITHUB_RUN_ATTEMPT", "RUNNER_ENVIRONMENT", "GITHUB_WORKFLOW_REF", "LONGHORN_V2_OPERATION", "LONGHORN_V2_CONFIRM", "LONGHORN_V2_NODE", "LONGHORN_V2_DATABASE"} {
		t.Run(key, func(t *testing.T) {
			changed := func(name string) string {
				if name == key {
					return "foreign"
				}
				return valid[name]
			}
			client, endpoint, err := LoadBenchmarkAdmissionClient(changed, netip.MustParseAddr("203.0.113.10"), "")
			if client != nil || endpoint != nil || err == nil || err.Error() != "protected benchmark admission dispatch is unverified" {
				t.Fatal("a foreign or targeted seed reached credential loading:", err)
			}
		})
	}
	for _, pair := range [][2]string{{"benchmark-v1", "prepare-longhorn-native-v1-seed"}, {"prepare-native-v1-seed", "benchmark-longhorn-storage"}, {"restore-native-v2-seed", "prepare-longhorn-native-v1-seed"}} {
		changed := func(key string) string {
			if key == "LONGHORN_V2_OPERATION" {
				return pair[0]
			}
			if key == "LONGHORN_V2_CONFIRM" {
				return pair[1]
			}
			return valid[key]
		}
		if _, _, err := LoadBenchmarkAdmissionClient(changed, netip.MustParseAddr("203.0.113.10"), ""); err == nil || err.Error() != "protected benchmark admission dispatch is unverified" {
			t.Fatal("mismatched operation/confirmation pair reached credentials:", err)
		}
	}
}

func TestProviderCNPGNameRecoveryBindsTheDatabaseAndOriginalRun(t *testing.T) {
	const operation = "recover-provider-cnpg-standby-name"
	for _, test := range []struct {
		database, target, originalRun string
		allowed                       bool
	}{
		{"customer-identity-db", "customer-identity-db-2", "99", true},
		{"business-site-portal-db", "business-site-portal-db-1", "99", true},
		{"business-site-portal-db", "customer-identity-db-2", "99", false},
		{"umami-db", "umami-db-1", "99", false},
		{"customer-identity-db", "customer-identity-db-2", "98", false},
		{"customer-identity-db", "customer-identity-db-2", "", false},
	} {
		env := nativeSeedAdmissionDispatch()
		env["LONGHORN_V2_OPERATION"], env["LONGHORN_V2_DATABASE"] = operation, test.database
		env["LONGHORN_V2_CONFIRM"] = operation + ":" + test.target + ":99:" + strings.Repeat("1", 40) +
			":b286e4f7-51db-4bc1-aa4d-000000000001:98:" + strings.Repeat("2", 40) + ":b286e4f7-51db-4bc1-aa4d-000000000002"
		_, _, err := LoadBenchmarkAdmissionClient(func(key string) string { return env[key] }, netip.MustParseAddr("203.0.113.10"), test.originalRun)
		if err == nil || (err.Error() == "fixed benchmark admission credentials and direct IPv4 peer are required") != test.allowed {
			t.Fatalf("%s with original run %q, expected allowed=%t: %v", test.target, test.originalRun, test.allowed, err)
		}
	}
}

func TestOpenBaoAdmissionDispatchReachesOnlyTheFixedCredentialBoundary(t *testing.T) {
	const first = "migrate-openbao-v2-pair"
	const resume = "resume-openbao-v2-pair"
	digest := strings.Repeat("b", 64)
	validFirst := first + ":openbao-2:" + digest
	validResume := resume + ":openbao-2:" + digest + ":99"
	for _, test := range []struct {
		name, operation, confirmation, originalRun, node, database string
		admitted                                                   bool
	}{
		{name: "first", operation: first, confirmation: validFirst, admitted: true},
		{name: "first using retained staging", operation: first, confirmation: validFirst + ":99", admitted: true},
		{name: "first reuses its own run", operation: first, confirmation: validFirst + ":100"},
		{name: "resume", operation: resume, confirmation: validResume, originalRun: "99", admitted: true},
		{name: "foreign member", operation: first, confirmation: first + ":openbao-3:" + digest},
		{name: "invalid digest", operation: first, confirmation: first + ":openbao-2:" + digest[:63]},
		{name: "foreign operation", operation: "read-only", confirmation: validFirst},
		{name: "first with prior run", operation: first, confirmation: validFirst, originalRun: "99"},
		{name: "resume without prior run", operation: resume, confirmation: validResume},
		{name: "wrong prior run", operation: resume, confirmation: validResume, originalRun: "98"},
		{name: "current run", operation: resume, confirmation: resume + ":openbao-2:" + digest + ":100", originalRun: "100"},
		{name: "node target", operation: first, confirmation: validFirst, node: "worker"},
		{name: "database target", operation: resume, confirmation: validResume, originalRun: "99", database: "openbao"},
	} {
		t.Run(test.name, func(t *testing.T) {
			env := nativeSeedAdmissionDispatch()
			env["LONGHORN_V2_OPERATION"], env["LONGHORN_V2_CONFIRM"] = test.operation, test.confirmation
			env["LONGHORN_V2_NODE"], env["LONGHORN_V2_DATABASE"] = test.node, test.database
			env["GITHUB_RUN_ID"] = "100"
			client, endpoint, err := LoadBenchmarkAdmissionClient(func(key string) string { return env[key] }, netip.MustParseAddr("203.0.113.10"), test.originalRun)
			if client != nil || endpoint != nil || err == nil || (err.Error() == "fixed benchmark admission credentials and direct IPv4 peer are required") != test.admitted {
				t.Fatalf("admitted=%t: %v", test.admitted, err)
			}
		})
	}
}

func TestCodexSignInAdmissionRequiresExactCopyConfirmation(t *testing.T) {
	const operation = "copy-codex-sign-in-v2"
	prefix := operation + ":" + strings.Repeat("b", 64) + ":"
	for _, trial := range []struct {
		name, confirmation, priorRun, extraNode string
		admitted                                bool
	}{
		{name: "authorized copy", confirmation: prefix + "prod-worker-1", admitted: true},
		{name: "different worker", confirmation: prefix + "prod-worker-4"},
		{name: "unfinished prior run", confirmation: prefix + "prod-worker-1", priorRun: "99"},
		{name: "extra node selector", confirmation: prefix + "prod-worker-1", extraNode: "prod-worker-1"},
		{name: "read-only operation", confirmation: operation},
	} {
		t.Run(trial.name, func(t *testing.T) {
			env := nativeSeedAdmissionDispatch()
			env["LONGHORN_V2_OPERATION"], env["LONGHORN_V2_CONFIRM"] = operation, trial.confirmation
			env["LONGHORN_V2_NODE"], env["GITHUB_RUN_ID"] = trial.extraNode, "100"
			client, endpoint, err := LoadBenchmarkAdmissionClient(func(key string) string { return env[key] },
				netip.MustParseAddr("203.0.113.10"), trial.priorRun)
			if client != nil || endpoint != nil || err == nil ||
				(err.Error() == "fixed benchmark admission credentials and direct IPv4 peer are required") != trial.admitted {
				t.Fatalf("admitted=%t: %v", trial.admitted, err)
			}
		})
	}
}

func TestClickHouseAdmissionRequiresTheConfirmedCutoverOrResume(t *testing.T) {
	const cutover = "migrate-coroot-clickhouse-v2"
	const resume = "resume-coroot-clickhouse-v2"
	digest := strings.Repeat("a", 64)
	for _, trial := range []struct {
		name, operation, confirmation, originalRun, node, database string
		admitted                                                   bool
	}{
		{name: "cutover", operation: cutover, confirmation: cutover + ":1:" + digest, admitted: true},
		{name: "resume", operation: resume, confirmation: resume + ":1:" + digest + ":99", admitted: true},
		{name: "wrong member", operation: cutover, confirmation: cutover + ":2:" + digest},
		{name: "noncanonical member", operation: cutover, confirmation: cutover + ":01:" + digest},
		{name: "invalid digest", operation: cutover, confirmation: cutover + ":1:" + digest[:63]},
		{name: "wrong operation", operation: cutover, confirmation: resume + ":1:" + digest + ":99"},
		{name: "same run", operation: resume, confirmation: resume + ":1:" + digest + ":100"},
		{name: "missing earlier run", operation: resume, confirmation: resume + ":1:" + digest},
		{name: "noncanonical run", operation: resume, confirmation: resume + ":1:" + digest + ":099"},
		{name: "unrelated benchmark scope", operation: resume, confirmation: resume + ":1:" + digest + ":99", originalRun: "99"},
		{name: "explicit node", operation: cutover, confirmation: cutover + ":1:" + digest, node: "prod-worker-1"},
		{name: "explicit database", operation: cutover, confirmation: cutover + ":1:" + digest, database: "coroot-db"},
		{name: "rollback", operation: "rollback-coroot-clickhouse-v2", confirmation: "rollback-coroot-clickhouse-v2:1:" + digest + ":99"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			env := nativeSeedAdmissionDispatch()
			env["LONGHORN_V2_OPERATION"], env["LONGHORN_V2_CONFIRM"] = trial.operation, trial.confirmation
			env["LONGHORN_V2_NODE"], env["LONGHORN_V2_DATABASE"] = trial.node, trial.database
			env["GITHUB_RUN_ID"] = "100"
			client, endpoint, err := LoadBenchmarkAdmissionClient(func(key string) string { return env[key] },
				netip.MustParseAddr("203.0.113.10"), trial.originalRun)
			if client != nil || endpoint != nil || err == nil ||
				(err.Error() == "fixed benchmark admission credentials and direct IPv4 peer are required") != trial.admitted {
				t.Fatalf("admitted=%t: %v", trial.admitted, err)
			}
		})
	}
}

func TestAdmissionLoaderBuildsConfirmedClientsFromPrivateMemoryCredentials(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the protected credential directory is Linux memory-backed storage")
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("loader contacted an API") }))
	t.Cleanup(server.Close)
	directory, err := os.MkdirTemp("/dev/shm", "longhorn-v2.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(directory); err != nil {
			t.Error(err)
		}
	})
	raw, err := clientcmd.Write(*fixtureConfig(server))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "kubeconfig")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	for _, dispatch := range []struct {
		operation    string
		confirmation string
		originalRun  string
		database     string
		createScope  directCreateScope
	}{
		{operation: "benchmark-v1", confirmation: "benchmark-longhorn-storage"},
		{operation: "prepare-native-v1-seed", confirmation: "prepare-longhorn-native-v1-seed"},
		{operation: "recover-bound-v1-benchmark", confirmation: "recover-bound-longhorn-v1-benchmark:99", originalRun: "99"},
		{operation: "reclaim-native-v2-seed", confirmation: "reclaim-longhorn-native-v2-seed:99", originalRun: "99"},
		{operation: "resume-native-v2-reclaim", confirmation: "resume-longhorn-native-v2-reclaim:99:98", originalRun: "99"},
		{operation: "recover-wedding-standby-name", confirmation: "recover-wedding-standby-name:wedding-db-1:99:" +
			strings.Repeat("1", 40) + ":b286e4f7-51db-4bc1-aa4d-000000000001:99:" +
			strings.Repeat("1", 40) + ":b286e4f7-51db-4bc1-aa4d-000000000002:98", originalRun: "99", database: "wedding-db", createScope: directWeddingCreate},
		{operation: "migrate-coroot-keeper-v2", confirmation: "migrate-coroot-keeper-v2:1:" + strings.Repeat("1", 64), createScope: directKeeperCreate},
		{operation: "migrate-coroot-clickhouse-v2", confirmation: "migrate-coroot-clickhouse-v2:1:" + strings.Repeat("1", 64), createScope: directClickHouseCreate},
		{operation: "resume-coroot-clickhouse-v2", confirmation: "resume-coroot-clickhouse-v2:1:" + strings.Repeat("1", 64) + ":99", createScope: directClickHouseCreate},
		{operation: "recover-provider-cnpg-standby-name", confirmation: "recover-provider-cnpg-standby-name:customer-identity-db-1:99:" +
			strings.Repeat("1", 40) + ":b286e4f7-51db-4bc1-aa4d-000000000001:98:" +
			strings.Repeat("2", 40) + ":b286e4f7-51db-4bc1-aa4d-000000000002", originalRun: "99", database: "customer-identity-db", createScope: directIdentityCreate},
		{operation: "recover-provider-cnpg-standby-name", confirmation: "recover-provider-cnpg-standby-name:business-site-portal-db-2:99:" +
			strings.Repeat("1", 40) + ":b286e4f7-51db-4bc1-aa4d-000000000001:98:" +
			strings.Repeat("2", 40) + ":b286e4f7-51db-4bc1-aa4d-000000000002", originalRun: "99", database: "business-site-portal-db", createScope: directPortalCreate},
		{operation: "migrate-openbao-v2-pair", confirmation: "migrate-openbao-v2-pair:openbao-1:" + strings.Repeat("1", 64), createScope: directOpenBaoCreate},
		{operation: "resume-openbao-v2-pair", confirmation: "resume-openbao-v2-pair:openbao-1:" + strings.Repeat("1", 64) + ":99", originalRun: "99", createScope: directOpenBaoCreate},
		{operation: "retire-openbao-stage", confirmation: "retire-openbao-stage:openbao-1:99:audit", originalRun: "99", createScope: directOpenBaoStageRetirement},
		{operation: "migrate-fleetdm-mysql-v2", confirmation: "migrate-fleetdm-mysql-v2:99:" +
			strings.Repeat("a", 40) + ":" + strings.Repeat("b", 64), createScope: directFleetDMCreate},
		{operation: "resume-fleetdm-mysql-v2", confirmation: "resume-fleetdm-mysql-v2:99", createScope: directFleetDMCreate},
		{operation: "migrate-rustfs-v2", confirmation: "migrate-rustfs-v2:99", originalRun: "99", createScope: directRustFSCopy},
		{operation: "resume-rustfs-v2", confirmation: "resume-rustfs-v2:99:98", originalRun: "99", createScope: directRustFSCopy},
		{operation: "restore-rustfs-original", confirmation: "restore-rustfs-original:99:98", originalRun: "99", createScope: directRustFSCopy},
		{operation: "adopt-rustfs-v2", confirmation: "adopt-rustfs-v2:98", originalRun: "99", createScope: directRustFSAdoption},
		{operation: "replay-rustfs-v2", confirmation: "replay-rustfs-v2:99:" + strings.Repeat("a", 64),
			createScope: directCreateScope(rustFSReplayScopePrefix + nativeSeedAdmissionDispatch()["GITHUB_RUN_ID"])},
		{operation: "recover-rustfs-v2-replay", confirmation: "recover-rustfs-v2-replay:99:" +
			strings.Repeat("a", 40) + ":" + strings.Repeat("b", 64), originalRun: "99",
			createScope: directCreateScope("rustfs-replay-recovery:99")},
	} {
		valid := nativeSeedAdmissionDispatch()
		valid["LONGHORN_V2_OPERATION"], valid["LONGHORN_V2_CONFIRM"] = dispatch.operation, dispatch.confirmation
		valid["LONGHORN_V2_DATABASE"] = dispatch.database
		valid["KUBECONFIG"], valid["LONGHORN_V2_CREDENTIAL_DIR"] = path, directory
		client, endpoint, err := LoadBenchmarkAdmissionClient(func(key string) string { return valid[key] }, netip.MustParseAddr("203.0.113.10"), dispatch.originalRun)
		if err != nil || client == nil || endpoint == nil || endpoint.String() != "https://203.0.113.10:6443" || client.Timeout != 20*time.Second {
			t.Fatal("confirmed operation could not construct its fixed client:", dispatch.operation, err)
		}
		if dispatch.createScope != "" && client.Transport.(directAPIPeer).createScope != dispatch.createScope {
			t.Fatal("confirmed recovery did not receive its dry-run scope:", dispatch.operation)
		}
		response, err := client.Get(server.URL + "/version")
		if response != nil {
			_ = response.Body.Close()
		}
		if err == nil {
			t.Fatal("loaded client addressed a different peer")
		}
		client.CloseIdleConnections()
	}
}

func TestRustFSReplayRecoveryAdmissionRejectsUnboundDispatch(t *testing.T) {
	confirmation := func(run string) string {
		return "recover-rustfs-v2-replay:" + run + ":" + strings.Repeat("a", 40) + ":" + strings.Repeat("b", 64)
	}
	for _, trial := range []struct {
		confirmation, originalRun string
	}{
		{confirmation("99"), ""},
		{confirmation("99"), "98"},
		{confirmation(nativeSeedAdmissionDispatch()["GITHUB_RUN_ID"]), nativeSeedAdmissionDispatch()["GITHUB_RUN_ID"]},
		{"recover-rustfs-v2-replay:99:invalid:" + strings.Repeat("b", 64), "99"},
	} {
		env := nativeSeedAdmissionDispatch()
		env["LONGHORN_V2_OPERATION"], env["LONGHORN_V2_CONFIRM"] = "recover-rustfs-v2-replay", trial.confirmation
		_, _, err := LoadBenchmarkAdmissionClient(func(key string) string { return env[key] }, netip.MustParseAddr("203.0.113.10"), trial.originalRun)
		if err == nil || !strings.Contains(err.Error(), "RustFS replay recovery inventory is unverified") {
			t.Fatalf("unbound RustFS replay recovery dispatch reached credential loading: %v", err)
		}
	}
}

func TestDirectReplayRecoveryOnlyInventoriesOriginalNamespace(t *testing.T) {
	for _, scope := range []struct{ name, prefix, namespace string }{
		{"RustFS", rustFSReplayRecoveryScopePrefix, RustFSReplayNamespacePrefix},
		{"Prometheus", corootPrometheusRecoveryScopePrefix, CorootPrometheusReplayNamespacePrefix},
		{"Actual Budget", actualBudgetOffsiteRecoveryScopePrefix, ActualBudgetOffsiteReplayNamespacePrefix},
	} {
		t.Run(scope.name, func(t *testing.T) {
			checkReplayRecoveryNamespace(t, directCreateScope(scope.prefix+"99"), scope.namespace+"99", scope.namespace+"98")
		})
	}
}

func checkReplayRecoveryNamespace(t *testing.T, scope directCreateScope, namespace, otherNamespace string) {
	t.Helper()
	const root = "https://203.0.113.10:6443"
	namespaced := "/api/v1/namespaces/" + namespace
	for _, trial := range []struct {
		method, path, accept string
		want                 bool
	}{
		{http.MethodGet, "/api", "application/json", true},
		{http.MethodGet, "/apis", "application/json", true},
		{http.MethodGet, "/api/v1", "application/json", true},
		{http.MethodGet, "/apis/apps/v1", "application/json", true},
		{http.MethodGet, "/apis/apiregistration.k8s.io/v1/apiservices", "application/json", true},
		{http.MethodGet, namespaced, metadataObjectAccept, true},
		{http.MethodGet, namespaced + "/secrets?limit=256", metadataListAccept, true},
		{http.MethodGet, "/apis/apps/v1/namespaces/" + namespace + "/deployments?limit=256", metadataListAccept, true},
		{http.MethodGet, namespaced + "/secrets?limit=256", "application/json", false},
		{http.MethodGet, namespaced + "/secrets", metadataListAccept, false},
		{http.MethodGet, namespaced + "/secrets?limit=256&watch=true", metadataListAccept, false},
		{http.MethodGet, namespaced + "/secrets/example?limit=256", metadataListAccept, false},
		{http.MethodGet, namespaced + "/pods/example/log?limit=256", metadataListAccept, false},
		{http.MethodGet, "/api/v1/namespaces/" + otherNamespace + "/pods?limit=256", metadataListAccept, false},
		{http.MethodGet, "/api/v1/secrets?limit=256", metadataListAccept, false},
		{http.MethodGet, "/apis/../v1", "application/json", false},
		{http.MethodPost, namespaced + "/pods?dryRun=All", "application/json", false},
		{http.MethodPatch, namespaced + "?dryRun=All", "application/json", false},
		{http.MethodDelete, namespaced + "?dryRun=All", "application/json", false},
	} {
		req, err := http.NewRequestWithContext(t.Context(), trial.method, root+trial.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", trial.accept)
		req.Header.Set("Content-Type", "application/json")
		peer := directAPIPeer{host: req.URL.Host, createScope: scope, transport: transportFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})}
		result, err := peer.RoundTrip(req)
		if result != nil {
			_ = result.Body.Close()
		}
		if (err == nil) != trial.want {
			t.Errorf("%s %s forwarded=%t, want %t", trial.method, trial.path, err == nil, trial.want)
		}
	}
}

func TestDirectAPIAllowsOnlyScopedCreateDryRuns(t *testing.T) {
	const rustFSPods = "/api/v1/namespaces/ate-system/pods"
	const rustFSWriter = rustFSPods + "/rustfs-6d55dbc5dc-8sntt"
	const volumes = "/api/v1/persistentvolumes"
	const dry = "?dryRun=All"
	const pods = "/api/v1/namespaces/umami/pods"
	const claims = "/api/v1/namespaces/umami/persistentvolumeclaims"
	const jobs = "/apis/batch/v1/namespaces/umami/jobs"
	const codexPods = "/api/v1/namespaces/codex-engineer/pods"
	const fleetPods = "/api/v1/namespaces/fleetdm/pods"
	const fleetClaims = "/api/v1/namespaces/fleetdm/persistentvolumeclaims"
	const auditScope = directCreateScope(openBaoAuditReplayScopePrefix + "71234567890")
	const auditNamespace = "/api/v1/namespaces/openbao-audit-restore-71234567890"
	const prometheusScope = directCreateScope(corootPrometheusReplayScopePrefix + "71234567890")
	const prometheusNamespace = "/api/v1/namespaces/" + CorootPrometheusReplayNamespacePrefix + "71234567890"
	const budgetScope = directCreateScope(actualBudgetOffsiteReplayScopePrefix + "71234567890")
	const budgetNamespace = "/api/v1/namespaces/" + ActualBudgetOffsiteReplayNamespacePrefix + "71234567890"
	const rustFSReplayInvocation = "71234567890"
	const rustFSReplayScope = directCreateScope(rustFSReplayScopePrefix + rustFSReplayInvocation)
	const rustFSReplayPods = "/api/v1/namespaces/" + RustFSReplayNamespacePrefix + rustFSReplayInvocation + "/pods"
	const historicalScope = directCreateScope(historicalRootReplayScopePrefix + "71234567890")
	const historicalNamespace = "/api/v1/namespaces/" + HistoricalRootReplayNamespacePrefix + "71234567890"
	for _, test := range []struct {
		method, path, query, contentType string
		scope                            directCreateScope
		want                             bool
	}{
		{http.MethodPost, historicalNamespace + "/pods", dry, "application/json", historicalScope, true},
		{http.MethodPost, historicalNamespace + "/pods", "", "application/json", historicalScope, false},
		{http.MethodPost, historicalNamespace + "/pods", "?dryRun=All&dryRun=", "application/json", historicalScope, false},
		{http.MethodPost, historicalNamespace + "/persistentvolumeclaims", dry, "application/json", historicalScope, false},
		{http.MethodPost, "/api/v1/namespaces/" + HistoricalRootReplayNamespacePrefix + "71234567891/pods", dry, "application/json", historicalScope, false},
		{http.MethodPost, historicalNamespace + "/pods", dry, "application/json", prometheusScope, false},
		{http.MethodPatch, volumes + "/probe", dry, "application/json-patch+json", historicalScope, false},
		{http.MethodDelete, historicalNamespace, dry, "application/json", historicalScope, false},
		{http.MethodPost, prometheusNamespace + "/pods", dry, "application/json", prometheusScope, true},
		{http.MethodPost, prometheusNamespace + "/pods", "", "application/json", prometheusScope, false},
		{http.MethodPost, prometheusNamespace + "/persistentvolumeclaims", dry, "application/json", prometheusScope, false},
		{http.MethodPost, "/api/v1/namespaces/observability/pods", dry, "application/json", prometheusScope, false},
		{http.MethodPost, auditNamespace + "/pods", dry, "application/json", prometheusScope, false},
		{http.MethodPost, "/api/v1/namespaces/" + CorootPrometheusReplayNamespacePrefix + "71234567891/pods", dry, "application/json", prometheusScope, false},
		{http.MethodPatch, volumes + "/probe", dry, "application/json-patch+json", prometheusScope, false},
		{http.MethodDelete, prometheusNamespace, dry, "application/json", prometheusScope, false},
		{http.MethodPost, budgetNamespace + "/pods", dry, "application/json", budgetScope, true},
		{http.MethodPost, budgetNamespace + "/pods", "", "application/json", budgetScope, false},
		{http.MethodPost, budgetNamespace + "/persistentvolumeclaims", dry, "application/json", budgetScope, false},
		{http.MethodPost, "/api/v1/namespaces/actual-budget/pods", dry, "application/json", budgetScope, false},
		{http.MethodPost, "/api/v1/namespaces/" + ActualBudgetOffsiteReplayNamespacePrefix + "71234567891/pods", dry, "application/json", budgetScope, false},
		{http.MethodPatch, volumes + "/probe", dry, "application/json-patch+json", budgetScope, false},
		{http.MethodDelete, budgetNamespace, dry, "application/json", budgetScope, false},
		{http.MethodPost, auditNamespace + "/pods", dry, "application/json", auditScope, true},
		{http.MethodPost, auditNamespace + "/pods", "", "application/json", auditScope, false},
		{http.MethodPost, auditNamespace + "/persistentvolumeclaims", dry, "application/json", auditScope, false},
		{http.MethodPost, "/api/v1/namespaces/openbao-audit-restore-71234567891/pods", dry, "application/json", auditScope, false},
		{http.MethodPost, "/api/v1/namespaces/openbao/pods", dry, "application/json", auditScope, false},
		{http.MethodPatch, "/api/v1/persistentvolumes/pvc-example", dry, "application/json-patch+json", auditScope, false},
		{http.MethodDelete, auditNamespace, dry, "application/json", auditScope, false},
		{http.MethodPost, auditNamespace + "/pods", dry, "application/json", directOpenBaoAuditRecoveryRead, false},
		{http.MethodPatch, "/api/v1/persistentvolumes/pvc-example", dry, "application/json-patch+json", directOpenBaoAuditRecoveryRead, false},
		{http.MethodPost, rustFSReplayPods, dry, "application/json", rustFSReplayScope, true},
		{http.MethodPost, rustFSReplayPods, "", "application/json", rustFSReplayScope, false},
		{http.MethodPost, rustFSPods, dry, "application/json", rustFSReplayScope, false},
		{http.MethodPost, "/api/v1/namespaces/" + RustFSReplayNamespacePrefix + "71234567891/pods", dry, "application/json", rustFSReplayScope, false},
		{http.MethodPost, volumes, dry, "application/json", rustFSReplayScope, false},
		{http.MethodPatch, rustFSReplayPods + "/another", dry, "application/json-patch+json", rustFSReplayScope, false},
		{http.MethodPost, codexPods, dry, "application/json", directCodexSignInCopy, true},
		{http.MethodPost, codexPods, "", "application/json", directCodexSignInCopy, false},
		{http.MethodPost, pods, dry, "application/json", directCodexSignInCopy, false},
		{http.MethodPost, "/api/v1/namespaces/codex-engineer/persistentvolumeclaims", dry, "application/json", directCodexSignInCopy, false},
		{http.MethodPatch, codexPods + "/copy", dry, "application/json-patch+json", directCodexSignInCopy, false},
		{http.MethodPost, fleetPods, dry, "application/json", directFleetDMCreate, true},
		{http.MethodPost, fleetClaims, dry, "application/json", directFleetDMCreate, true},
		{http.MethodPost, fleetPods, "", "application/json", directFleetDMCreate, false},
		{http.MethodPost, claims, dry, "application/json", directFleetDMCreate, false},
		{http.MethodPost, "/api/v1/persistentvolumes", dry, "application/json", directFleetDMCreate, false},
		{http.MethodPatch, fleetPods + "/database", dry, "application/json-patch+json", directFleetDMCreate, false},
		{http.MethodPost, rustFSPods, dry, "application/json", directRustFSCopy, true},
		{http.MethodPost, rustFSPods, "", "application/json", directRustFSCopy, false},
		{http.MethodPost, volumes, dry, "application/json", directRustFSCopy, true},
		{http.MethodPost, volumes, "", "application/json", directRustFSCopy, false},
		{http.MethodPost, volumes, dry, "text/plain", directRustFSCopy, false},
		{http.MethodPatch, volumes + "/probe", dry, "application/json-patch+json", directRustFSCopy, false},
		{http.MethodPatch, rustFSHelmStatusPath, dry, "application/json-patch+json", directRustFSCopy, true},
		{http.MethodPatch, rustFSHelmStatusPath, "", "application/json-patch+json", directRustFSCopy, false},
		{http.MethodPatch, rustFSHelmStatusPath, dry, "application/merge-patch+json", directRustFSCopy, false},
		{http.MethodPatch, strings.TrimSuffix(rustFSHelmStatusPath, "/status"), dry, "application/json-patch+json", directRustFSCopy, false},
		{http.MethodPatch, strings.Replace(rustFSHelmStatusPath, "/substrate/", "/another/", 1), dry, "application/json-patch+json", directRustFSCopy, false},
		{http.MethodDelete, rustFSWriter, dry, "application/json", directRustFSCopy, true},
		{http.MethodDelete, rustFSWriter, "", "application/json", directRustFSCopy, false},
		{http.MethodDelete, rustFSWriter, dry, "text/plain", directRustFSCopy, false},
		{http.MethodDelete, rustFSPods + "/unrelated", dry, "application/json", directRustFSCopy, false},
		{http.MethodDelete, "/api/v1/namespaces/fleetdm/pods/rustfs-6d55dbc5dc-8sntt", dry, "application/json", directRustFSCopy, false},
		{http.MethodPost, rustFSPods, dry, "application/json", directRustFSAdoption, true},
		{http.MethodPost, rustFSPods, "", "application/json", directRustFSAdoption, false},
		{http.MethodPost, volumes, dry, "application/json", directRustFSAdoption, false},
		{http.MethodPatch, rustFSHelmStatusPath, dry, "application/json-patch+json", directRustFSAdoption, false},
		{http.MethodDelete, rustFSWriter, dry, "application/json", directRustFSAdoption, false},
		{http.MethodPost, pods, dry, "application/json", directUmamiCreate, true},
		{http.MethodPost, "/api/v1/namespaces/customer-identity/pods", dry, "application/json", directIdentityCreate, true},
		{http.MethodPost, "/api/v1/namespaces/customer-identity/persistentvolumeclaims", dry, "application/json", directIdentityCreate, true},
		{http.MethodPost, "/apis/batch/v1/namespaces/customer-identity/jobs", dry, "application/json", directIdentityCreate, true},
		{http.MethodPost, "/api/v1/namespaces/business-site/pods", dry, "application/json", directPortalCreate, true},
		{http.MethodPost, "/api/v1/namespaces/business-site/persistentvolumeclaims", dry, "application/json", directPortalCreate, true},
		{http.MethodPost, "/apis/batch/v1/namespaces/business-site/jobs", dry, "application/json", directPortalCreate, true},
		{http.MethodPost, "/api/v1/namespaces/customer-identity/pods", dry, "application/json", directPortalCreate, false},
		{http.MethodPost, "/api/v1/namespaces/business-site/pods", dry, "application/json", directIdentityCreate, false},
		{http.MethodPost, "/api/v1/namespaces/customer-identity/persistentvolumeclaims", "", "application/json", directIdentityCreate, false},
		{http.MethodPatch, "/api/v1/namespaces/business-site/persistentvolumeclaims/portal", dry, "application/json-patch+json", directPortalCreate, false},
		{http.MethodPost, "/api/v1/namespaces/openbao/pods", dry, "application/json", directOpenBaoCreate, true},
		{http.MethodPost, "/api/v1/namespaces/openbao/persistentvolumeclaims", dry, "application/json", directOpenBaoCreate, true},
		{http.MethodPost, "/api/v1/namespaces/openbao/pods", "", "application/json", directOpenBaoCreate, false},
		{http.MethodPost, "/api/v1/namespaces/openbao/persistentvolumeclaims", "?dryRun=All&dryRun=", "application/json", directOpenBaoCreate, false},
		{http.MethodPost, "/apis/batch/v1/namespaces/openbao/jobs", dry, "application/json", directOpenBaoCreate, false},
		{http.MethodPost, pods, dry, "application/json", directOpenBaoCreate, false},
		{http.MethodPost, "/api/v1/persistentvolumes", dry, "application/json", directOpenBaoCreate, false},
		{http.MethodPatch, "/api/v1/namespaces/openbao/pods/openbao-1", dry, "application/json-patch+json", directOpenBaoCreate, false},
		{http.MethodPost, "/api/v1/namespaces/openbao/pods", dry, "application/json", directOpenBaoStageRetirement, true},
		{http.MethodPost, "/api/v1/namespaces/openbao/persistentvolumeclaims", dry, "application/json", directOpenBaoStageRetirement, true},
		{http.MethodPost, "/api/v1/persistentvolumes", dry, "application/json", directOpenBaoStageRetirement, true},
		{http.MethodPatch, "/api/v1/persistentvolumes/pvc-9816993b-de0e-4e29-9853-efdd1aef7971", dry, "application/json-patch+json", directOpenBaoStageRetirement, true},
		{http.MethodPatch, "/api/v1/persistentvolumes/pvc-9816993b-de0e-4e29-9853-efdd1aef7971", "", "application/json-patch+json", directOpenBaoStageRetirement, false},
		{http.MethodPatch, "/api/v1/persistentvolumes/other-volume", dry, "application/json-patch+json", directOpenBaoStageRetirement, false},
		{http.MethodPatch, "/api/v1/namespaces/openbao/pods/openbao-1", dry, "application/json-patch+json", directOpenBaoStageRetirement, false},
		{http.MethodPost, "/api/v1/namespaces/observability/pods", dry, "application/json", directKeeperCreate, true},
		{http.MethodPost, "/api/v1/namespaces/observability/persistentvolumeclaims", dry, "application/json", directKeeperCreate, true},
		{http.MethodPost, "/api/v1/namespaces/observability/pods", "", "application/json", directKeeperCreate, false},
		{http.MethodPost, pods, dry, "application/json", directKeeperCreate, false},
		{http.MethodPost, "/apis/batch/v1/namespaces/observability/jobs", dry, "application/json", directKeeperCreate, false},
		{http.MethodPatch, "/api/v1/namespaces/observability/pods/keeper", dry, "application/json-patch+json", directKeeperCreate, false},
		{http.MethodPost, claims, dry, "application/json", directUmamiCreate, true},
		{http.MethodPost, jobs, dry, "application/json", directUmamiCreate, true},
		{http.MethodPost, pods, "", "application/json", directUmamiCreate, false},
		{http.MethodPost, pods, "?dryRun=All&dryRun=", "application/json", directUmamiCreate, false},
		{http.MethodPost, pods, dry, "application/yaml", directUmamiCreate, false},
		{http.MethodPost, "/api/v1/namespaces/%75mami/pods", dry, "application/json", directUmamiCreate, false},
		{http.MethodPost, pods + "/named", dry, "application/json", directUmamiCreate, false},
		{http.MethodPost, "/api/v1/namespaces/other/pods", dry, "application/json", directUmamiCreate, false},
		{http.MethodPost, "/api/v1/persistentvolumes", dry, "application/json", directUmamiCreate, false},
		{http.MethodPost, pods, dry, "application/json", directReclaimCreate, false},
		{http.MethodPost, pods, dry, "application/json", "", false},
		{http.MethodPatch, pods + "/named", dry, "application/json-patch+json", directUmamiCreate, false},
		{http.MethodPost, "/api/v1/namespaces/wedding-app/pods", dry, "application/json", directWeddingCreate, true},
		{http.MethodPost, "/api/v1/namespaces/wedding-app/persistentvolumeclaims", dry, "application/json", directWeddingCreate, true},
		{http.MethodPost, "/apis/batch/v1/namespaces/wedding-app/jobs", dry, "application/json", directWeddingCreate, true},
		{http.MethodPost, "/api/v1/namespaces/wedding-app/pods", "", "application/json", directWeddingCreate, false},
		{http.MethodPost, "/api/v1/namespaces/wedding-app/pods", dry, "application/json", directUmamiCreate, false},
		{http.MethodPost, "/api/v1/namespaces/wedding-app/pods", dry, "application/json", directKeeperCreate, false},
		{http.MethodPost, "/api/v1/namespaces/observability/pods", dry, "application/json", directWeddingCreate, false},
		{http.MethodPost, pods, dry, "application/json", directWeddingCreate, false},
		{http.MethodPatch, "/api/v1/namespaces/wedding-app/pods/named", dry, "application/json-patch+json", directWeddingCreate, false},
		{http.MethodPost, rustFSPods, dry, "application/json", directSubstrateStream, true},
		{http.MethodPost, "/api/v1/namespaces/kagent/pods", dry, "application/json", directKagentStream, true},
		{http.MethodPost, rustFSPods, dry, "application/json", directKagentStream, false},
		{http.MethodPost, "/api/v1/namespaces/kagent/pods", dry, "application/json", directSubstrateStream, false},
		{http.MethodPost, "/api/v1/namespaces/kagent/pods", "", "application/json", directKagentStream, false},
		{http.MethodPost, "/api/v1/namespaces/kagent/persistentvolumeclaims", dry, "application/json", directKagentStream, false},
		{http.MethodPatch, volumes, dry, "application/json-patch+json", directKagentStream, false},
		{http.MethodPost, rustFSPods, "?dryRun=All&dryRun=", "application/json", directSubstrateStream, false},
	} {
		const host = "203.0.113.10:6443"
		calls := 0
		peer := directAPIPeer{host: host, createScope: test.scope, transport: transportFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: http.StatusForbidden}, nil
		})}
		var payload io.Reader
		if test.method == http.MethodDelete {
			payload = strings.NewReader(`{"apiVersion":"v1","kind":"DeleteOptions","dryRun":["All"]}`)
		}
		req, err := http.NewRequestWithContext(t.Context(), test.method, "https://"+host+test.path+test.query, payload)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", test.contentType)
		_, err = peer.RoundTrip(req)
		if (err == nil) != test.want || (calls == 1) != test.want {
			t.Errorf("%s %s %s: calls=%d, error=%v", test.method, test.path, test.query, calls, err)
		}
	}
}

func TestHistoricalRootRestoreAdmissionRequiresTheArchiveWorkflow(t *testing.T) {
	run, previous := "71234567890", "71234567891"
	source := strings.Repeat("a", 40)
	fixed := map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main",
		"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
		"GITHUB_WORKFLOW_REF": "devantler-tech/platform/" + HistoricalRootArchiveWorkflow + "@refs/heads/main",
		"GITHUB_SHA":          source, "GITHUB_RUN_ID": run, "LONGHORN_V2_OPERATION": HistoricalRootRestoreOperation,
		"LONGHORN_V2_CONFIRM": HistoricalRootRestoreOperation + ":" + previous + ":" + source,
	}
	for _, trial := range []struct {
		key, value, reject string
	}{
		{reject: "fixed benchmark admission credentials"},
		{key: "GITHUB_WORKFLOW_REF", value: "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
			reject: "protected benchmark admission dispatch"},
		{key: "GITHUB_RUN_ATTEMPT", value: "2", reject: "protected benchmark admission dispatch"},
		{key: "LONGHORN_V2_CONFIRM", value: HistoricalRootRestoreOperation + ":" + run + ":" + source,
			reject: "protected historical snapshot restore admission dispatch"},
	} {
		get := func(key string) string {
			if key == trial.key {
				return trial.value
			}
			return fixed[key]
		}
		_, _, err := LoadBenchmarkAdmissionClient(get, netip.MustParseAddr("203.0.113.10"), "")
		if err == nil || !strings.Contains(err.Error(), trial.reject) {
			t.Errorf("override %q: err = %v, want %q", trial.key, err, trial.reject)
		}
	}
}

func TestDirectRustFSDeletePermitsOnlyTheExactDryRunBody(t *testing.T) {
	const host = "203.0.113.10:6443"
	const path = "/api/v1/namespaces/ate-system/pods/rustfs-6d55dbc5dc-8sntt?dryRun=All"
	for _, tc := range []struct {
		name, body string
		want       bool
	}{
		{name: "dry run in the body", body: `{"kind":"DeleteOptions","apiVersion":"v1","dryRun":["All"]}`, want: true},
		{name: "query alone"},
		{name: "missing dry run", body: `{"kind":"DeleteOptions","apiVersion":"v1"}`},
		{name: "no dry run in options", body: `{"kind":"DeleteOptions","apiVersion":"v1","dryRun":[]}`},
		{name: "invalid field spelling", body: `{"kind":"DeleteOptions","apiVersion":"v1","DryRun":["All"]}`},
		{name: "ambiguous options", body: `{"kind":"DeleteOptions","apiVersion":"v1","dryRun":["All"],"dryRun":[]}`},
		{name: "over limit", body: `{"kind":"DeleteOptions","apiVersion":"v1","dryRun":["All"]}` + strings.Repeat(" ", 4096)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			peer := directAPIPeer{host: host, createScope: directRustFSCopy, transport: transportFunc(func(req *http.Request) (*http.Response, error) {
				raw, err := io.ReadAll(req.Body)
				if err != nil {
					t.Fatal(err)
				}
				got = string(raw)
				return &http.Response{StatusCode: http.StatusOK}, nil
			})}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, "https://"+host+path, strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			_, err = peer.RoundTrip(req)
			if tc.want && (err != nil || got != tc.body) || !tc.want && (err == nil || got != "") {
				t.Fatalf("direct dry-run body authorization: forwarded=%t, error=%v", got != "", err)
			}
		})
	}
}
