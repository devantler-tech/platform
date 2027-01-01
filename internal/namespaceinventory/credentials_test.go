package namespaceinventory

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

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
			if !errors.Is(client.CheckRedirect(nil, nil), http.ErrUseLastResponse) {
				t.Fatal("the client follows a redirect")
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
		{"GITHUB_WORKFLOW_REF", "devantler-tech/platform/.github/workflows/verify-email-storage-canary.yaml@refs/heads/main"},
		{"GITHUB_ACTOR", "another"},
		{"GITHUB_RUN_ATTEMPT", "2"},
		{"EMAIL_DATA_RECOVERY_CONFIRM", "observe-email-data-recovery"},
		{"GITHUB_SHA", "main"},
		{"KUBECONFIG", "/dev/shm/email-storage-canary.Ab12Cd34/kubeconfig"},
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
