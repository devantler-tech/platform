// verify-recovery-target reads the Kubernetes identity of an authorized cold target.
package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
)

const (
	maxConfig = 8192
	maxReply  = 64 << 10
)

var (
	targetPattern = regexp.MustCompile(`^dr-[a-z0-9][a-z0-9-]{0,62}$`)
	uidPattern    = regexp.MustCompile(`^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)
)

type targetConfig struct {
	CAPEM         []byte `json:"ca_pem"`
	Endpoint      string `json:"endpoint"`
	KubeSystemUID string `json:"kube_system_uid"`
	Schema        int    `json:"schema"`
	TargetID      string `json:"target_id"`
}

func main() {
	if len(os.Args) == 6 && (os.Args[1] == "--activator" || os.Args[1] == "--rollback") {
		role := os.Args[1][2:]
		if expiry, err := verifyPrivateCredential(role, os.Args[2], os.Args[3], os.Args[4], os.Args[5]); err == nil {
			fmt.Printf("RECOVERY_TARGET=VERIFIED_PRIVATE_API %s_expires=%d\n", role, expiry.Unix())
			return
		}
	}
	if len(os.Args) == 5 {
		if expiry, err := verifyTarget(os.Args[1], os.Args[2], os.Args[3], os.Args[4]); err == nil {
			fmt.Printf("RECOVERY_TARGET=VERIFIED_COLD_API worker_expires=%d\n", expiry.Unix())
			return
		}
	}
	fmt.Fprintln(os.Stderr, "RECOVERY_TARGET=REFUSED")
	os.Exit(1)
}

func verifyPrivateCredential(role, targetID, configFile, credentialDir, namespaceUID string) (time.Time, error) {
	if !uidPattern.MatchString(namespaceUID) {
		return time.Time{}, errors.New("invalid activation namespace identity")
	}
	file, err := os.Open(configFile)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = file.Close() }()
	config, err := readTarget(targetID, file)
	if err != nil {
		return time.Time{}, err
	}
	return verifyScopedCredential(config, credentialDir, targetID+"-"+role, func(client *http.Client, config targetConfig) error {
		return checkActivationTarget(client, config, namespaceUID)
	})
}

func checkActivationTarget(client *http.Client, config targetConfig, namespaceUID string) error {
	if err := checkNamespace(client, config, "kube-system", config.KubeSystemUID); err != nil {
		return err
	}
	return checkNamespace(client, config, "platform-recovery-workloads", namespaceUID)
}

func verifyTarget(targetID, configFile, readerDir, workerDir string) (time.Time, error) {
	f, err := os.Open(configFile)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = f.Close() }()
	config, err := readTarget(targetID, f)
	if err != nil {
		return time.Time{}, err
	}
	if _, err := verifyCredential(config, readerDir, targetID+"-reader"); err != nil {
		return time.Time{}, err
	}
	return verifyCredential(config, workerDir, targetID+"-worker")
}

func verifyCredential(config targetConfig, credentialDir, subject string) (time.Time, error) {
	return verifyScopedCredential(config, credentialDir, subject, checkTarget)
}

func verifyScopedCredential(config targetConfig, credentialDir, subject string, check func(*http.Client, targetConfig) error) (time.Time, error) {
	cert, err := tls.LoadX509KeyPair(filepath.Join(credentialDir, "client.crt"), filepath.Join(credentialDir, "client.key"))
	if err != nil {
		return time.Time{}, err
	}
	if err := verifySubject(cert.Leaf, subject); err != nil {
		return time.Time{}, err
	}
	client, err := newClient(config.CAPEM, cert, time.Now())
	if err != nil {
		return time.Time{}, err
	}
	defer client.CloseIdleConnections()
	if err := check(client, config); err != nil {
		return time.Time{}, err
	}
	return cert.Leaf.NotAfter, nil
}

func verifySubject(leaf *x509.Certificate, name string) error {
	if leaf == nil || leaf.Subject.CommonName != name || len(leaf.Subject.Names) != 1 ||
		len(leaf.DNSNames)+len(leaf.IPAddresses)+len(leaf.EmailAddresses)+len(leaf.URIs) != 0 ||
		len(leaf.ExtKeyUsage) != 1 || leaf.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth || leaf.IsCA {
		return errors.New("unexpected recovery certificate subject")
	}
	return nil
}

func readTarget(targetID string, src io.Reader) (targetConfig, error) {
	raw, err := io.ReadAll(io.LimitReader(src, maxConfig+1))
	if err != nil || len(raw) > maxConfig {
		return targetConfig{}, errors.New("invalid target file")
	}
	var config targetConfig
	if err := json.Unmarshal(raw, &config); err != nil {
		return targetConfig{}, errors.New("invalid target JSON")
	}
	canonical, err := json.Marshal(config)
	if err != nil || !bytes.Equal(raw, canonical) {
		return targetConfig{}, errors.New("target JSON must be canonical")
	}
	if config.Schema != 1 || config.TargetID != targetID || !targetPattern.MatchString(targetID) ||
		!uidPattern.MatchString(config.KubeSystemUID) || !privateAPI(config.Endpoint) {
		return targetConfig{}, errors.New("invalid target identity")
	}
	return config, nil
}

func privateAPI(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.User != nil || endpoint != "https://"+u.Host {
		return false
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil || ip.Zone() != "" || !ip.IsPrivate() {
		return false
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	return err == nil && port > 0
}

func newClient(caPEM []byte, cert tls.Certificate, now time.Time) (*http.Client, error) {
	block, remaining := pem.Decode(caPEM)
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(remaining)) != 0 {
		return nil, errors.New("expected one approved CA certificate")
	}
	ca, err := x509.ParseCertificate(block.Bytes)
	if err != nil || !ca.IsCA {
		return nil, errors.New("invalid approved CA")
	}
	leaf := cert.Leaf
	if leaf == nil || now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) ||
		leaf.NotAfter.Sub(leaf.NotBefore) > 4*time.Hour {
		return nil, errors.New("expected a valid short-lived client certificate")
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	return &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				MinVersion:   tls.VersionTLS12,
				RootCAs:      roots,
				Certificates: []tls.Certificate{cert},
			},
		},
	}, nil
}

type apiReply struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name string `json:"name"`
		UID  string `json:"uid"`
	} `json:"metadata"`
	Status struct {
		Phase string `json:"phase"`
	} `json:"status"`
}

type missingNamespace struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Status     string `json:"status"`
	Reason     string `json:"reason"`
	Code       int    `json:"code"`
	Details    struct {
		Name string `json:"name"`
		Kind string `json:"kind"`
	} `json:"details"`
}

func checkTarget(client *http.Client, config targetConfig) error {
	if err := checkNamespace(client, config, "kube-system", config.KubeSystemUID); err != nil {
		return err
	}

	var missing missingNamespace
	if err := fetchNamespace(client, config, "flux-system", http.StatusNotFound, &missing); err != nil {
		return err
	}
	if missing.APIVersion != "v1" || missing.Kind != "Status" || missing.Status != "Failure" ||
		missing.Reason != "NotFound" || missing.Code != http.StatusNotFound ||
		missing.Details.Name != "flux-system" || missing.Details.Kind != "namespaces" {
		return errors.New("absence of flux-system is unverified")
	}
	return nil
}

func checkNamespace(client *http.Client, config targetConfig, name, uid string) error {
	var namespace apiReply
	if err := fetchNamespace(client, config, name, http.StatusOK, &namespace); err != nil {
		return err
	}
	if namespace.APIVersion != "v1" || namespace.Kind != "Namespace" || namespace.Metadata.Name != name ||
		namespace.Metadata.UID != uid || namespace.Status.Phase != "Active" {
		return errors.New("unexpected Kubernetes namespace identity")
	}
	return nil
}

func fetchNamespace(client *http.Client, config targetConfig, name string, status int, out any) error {
	req, err := http.NewRequest(http.MethodGet, config.Endpoint+"/api/v1/namespaces/"+name, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	reply, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = reply.Body.Close() }()
	if reply.StatusCode != status {
		return errors.New("unexpected response status")
	}
	raw, err := io.ReadAll(io.LimitReader(reply.Body, maxReply+1))
	if err != nil || len(raw) > maxReply {
		return errors.New("invalid response size")
	}
	return json.Unmarshal(raw, out)
}
