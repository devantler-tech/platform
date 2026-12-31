package namespaceinventory

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

var sourcePattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
var runPattern = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
var emailRecoveryCredentialPath = regexp.MustCompile(`^/dev/shm/email-data-recovery\.[A-Za-z0-9]+/kubeconfig$`)

// LoadEmailRecoveryClient reads only the private memory-backed credential of
// the confirmed first-attempt Email recovery dispatch. It validates the
// dispatch before loading its explicitly scoped client configuration.
func LoadEmailRecoveryClient(getenv func(string) string) (*http.Client, *url.URL, error) {
	for key, want := range map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main",
		"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
		"GITHUB_ACTOR":        "devantler",
		"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/verify-email-data-recovery.yaml@refs/heads/main",
	} {
		if getenv(key) != want {
			return nil, nil, errors.New("protected Email recovery dispatch is unverified")
		}
	}
	confirm := getenv("EMAIL_DATA_RECOVERY_CONFIRM")
	if confirm != "verify-email-data-recovery" && confirm != "verify-email-data-recovery-preflight" && confirm != "rehearse-email-store-migration" && confirm != "verify-email-nightly-copy" {
		return nil, nil, errors.New("protected Email recovery dispatch is unverified")
	}
	if !sourcePattern.MatchString(getenv("GITHUB_SHA")) || !runPattern.MatchString(getenv("GITHUB_RUN_ID")) {
		return nil, nil, errors.New("email recovery source and run are required")
	}
	path := getenv("KUBECONFIG")
	if !emailRecoveryCredentialPath.MatchString(path) || filepath.Clean(path) != path {
		return nil, nil, errors.New("fixed private Email recovery kubeconfig is required")
	}
	raw, err := readPrivateKubeconfig(path)
	if err != nil {
		return nil, nil, err
	}
	config, err := clientcmd.Load(raw)
	if err != nil {
		return nil, nil, errors.New("protected Email recovery kubeconfig could not be decoded")
	}
	return newProductionClient(config)
}

func readPrivateKubeconfig(path string) (raw []byte, err error) {
	directory := filepath.Dir(path)
	info, err := os.Lstat(directory)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, errors.New("credential directory is not private")
	}
	info, err = os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return nil, errors.New("credential file is not private and regular")
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, errors.New("credential directory could not be opened")
	}
	defer func() {
		if root.Close() != nil {
			raw = nil
			err = errors.New("credential directory cleanup failed")
		}
	}()
	file, err := root.Open("kubeconfig")
	if err != nil {
		return nil, errors.New("credential file could not be opened within its private directory")
	}
	defer func() {
		if file.Close() != nil {
			raw = nil
			err = errors.New("credential file cleanup failed")
		}
	}()
	raw, err = io.ReadAll(io.LimitReader(file, 1024*1024+1))
	if err != nil || len(raw) == 0 || len(raw) > 1024*1024 {
		return nil, errors.New("credential file is incomplete or oversized")
	}
	return raw, nil
}

func newProductionClient(raw *clientcmdapi.Config) (*http.Client, *url.URL, error) {
	if raw == nil || raw.Contexts["admin@prod"] == nil {
		return nil, nil, errors.New("fixed production context is missing")
	}
	selected := raw.Contexts["admin@prod"]
	cluster, auth := raw.Clusters[selected.Cluster], raw.AuthInfos[selected.AuthInfo]
	if cluster == nil || auth == nil || selected.Cluster == "" || selected.AuthInfo == "" {
		return nil, nil, errors.New("production credential binding is incomplete")
	}
	if cluster.InsecureSkipTLSVerify || cluster.ProxyURL != "" || cluster.CertificateAuthority != "" || len(cluster.CertificateAuthorityData) == 0 {
		return nil, nil, errors.New("production TLS trust must be inline and verified without proxy overrides")
	}
	if auth.Exec != nil || auth.AuthProvider != nil || auth.TokenFile != "" || auth.ClientCertificate != "" || auth.ClientKey != "" || auth.Impersonate != "" || auth.ImpersonateUID != "" || len(auth.ImpersonateGroups) != 0 || len(auth.ImpersonateUserExtra) != 0 || auth.Username != "" || auth.Password != "" {
		return nil, nil, errors.New("dynamic, external or impersonated credentials are forbidden")
	}
	hasToken, hasCertificate := auth.Token != "", len(auth.ClientCertificateData) > 0 && len(auth.ClientKeyData) > 0
	if hasToken == hasCertificate || (len(auth.ClientCertificateData) > 0) != (len(auth.ClientKeyData) > 0) {
		return nil, nil, errors.New("exactly one complete inline production credential is required")
	}
	endpoint, err := url.Parse(cluster.Server)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.Opaque != "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") {
		return nil, nil, errors.New("production API must be a fixed HTTPS root")
	}
	endpoint.Path, endpoint.RawPath = "", ""
	config, err := clientcmd.NewNonInteractiveClientConfig(*raw, "admin@prod", &clientcmd.ConfigOverrides{}, nil).ClientConfig()
	if err != nil {
		return nil, nil, errors.New("production REST credential could not be constructed")
	}
	config.Host = endpoint.String()
	config.Timeout = 20 * time.Second
	config.DisableCompression = true
	config.Proxy = func(*http.Request) (*url.URL, error) { return nil, nil }
	client, err := rest.HTTPClientFor(config)
	if err != nil {
		return nil, nil, errors.New("verified production HTTP transport could not be constructed")
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client, endpoint, nil
}
