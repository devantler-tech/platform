package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/transport/spdy"
)

const (
	targetNamespace = "openbao-recovery"
	targetPod       = "openbao"
	forwardProtocol = "portforward.k8s.io"
)

var targetUID = regexp.MustCompile(`^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)
var targetID = regexp.MustCompile(`^dr-[a-z0-9][a-z0-9-]{0,62}$`)

type recoveryTarget struct {
	Schema        int    `json:"schema"`
	TargetID      string `json:"target_id"`
	Endpoint      string `json:"endpoint"`
	CA            []byte `json:"ca_pem"`
	KubeSystemUID string `json:"kube_system_uid"`
}

func restoreToTarget(descriptor, workerConfig, podUID, proof, archive, output string) error {
	if !targetUID.MatchString(podUID) {
		return stageError("target")
	}
	raw, err := privateInput(descriptor, 8192)
	var target recoveryTarget
	if err != nil || json.Unmarshal(raw, &target) != nil || target.Schema != 1 ||
		!targetUID.MatchString(target.KubeSystemUID) || !targetID.MatchString(target.TargetID) {
		return stageError("target")
	}
	endpoint, err := url.Parse(target.Endpoint)
	if err != nil || endpoint.Scheme != "https" || target.Endpoint != "https://"+endpoint.Host ||
		endpoint.User != nil || endpoint.Port() == "" || len(target.CA) == 0 {
		return stageError("target")
	}
	addr, err := netip.ParseAddr(endpoint.Hostname())
	if err != nil || !addr.IsPrivate() || addr.Zone() != "" {
		return stageError("target")
	}
	credentials := filepath.Dir(workerConfig)
	cert, err := privateInput(filepath.Join(credentials, "client.crt"), 16384)
	if err != nil {
		return stageError("target")
	}
	key, err := privateInput(filepath.Join(credentials, "client.key"), 16384)
	if err != nil {
		return stageError("target")
	}
	defer clear(key)
	pair, err := tls.X509KeyPair(cert, key)
	now := time.Now()
	if err != nil || pair.Leaf == nil || pair.Leaf.Subject.CommonName != target.TargetID+"-worker" ||
		len(pair.Leaf.Subject.Names) != 1 || pair.Leaf.NotAfter.Sub(pair.Leaf.NotBefore) > 4*time.Hour ||
		now.Before(pair.Leaf.NotBefore) || !now.Before(pair.Leaf.NotAfter) ||
		len(pair.Leaf.ExtKeyUsage) != 1 || pair.Leaf.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth {
		return stageError("target")
	}
	config := &rest.Config{
		Host: target.Endpoint,
		TLSClientConfig: rest.TLSClientConfig{
			CAData: target.CA, CertData: cert, KeyData: key,
		},
		Proxy: func(*http.Request) (*url.URL, error) { return nil, nil },
	}
	api, err := targetOpenBaoAPI(config, target.KubeSystemUID, podUID)
	if err != nil {
		return stageError("target")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()
	return api.recoverKopiaPassword(ctx, "", proof, archive, output)
}

// The HTTP client speaks OpenBao over an authenticated Kubernetes stream. The
// loopback URL is logical only. No local or remotely reachable listener is opened.
func targetOpenBaoAPI(config *rest.Config, clusterUID, podUID string) (*baoAPI, error) {
	control, err := rest.TransportFor(config)
	if err != nil {
		return nil, err
	}
	upgrade, upgrader, err := spdy.RoundTripperFor(config)
	if err != nil {
		return nil, err
	}
	refuseRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	controlClient := &http.Client{Transport: control, Timeout: 10 * time.Second, CheckRedirect: refuseRedirect}
	upgradeClient := &http.Client{Transport: upgrade, Timeout: 10 * time.Second, CheckRedirect: refuseRedirect}
	podPath := config.Host + "/api/v1/namespaces/" + targetNamespace + "/pods/" + targetPod
	api, err := newAPI(localAPI)
	if err != nil {
		return nil, err
	}
	client := api.client.Transport.(*http.Transport)
	client.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != "tcp" || address != "127.0.0.1:8200" ||
			!matchAPIObject(ctx, controlClient, config.Host+"/api/v1/namespaces/kube-system", "Namespace", "kube-system", clusterUID) ||
			!matchAPIObject(ctx, controlClient, podPath, "Pod", targetPod, podUID) {
			return nil, errEvidence
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, podPath+"/portforward", nil)
		if err != nil {
			return nil, errEvidence
		}
		session, protocol, err := spdy.Negotiate(upgrader, upgradeClient, request, forwardProtocol)
		if err != nil {
			return nil, errEvidence
		}
		if protocol != forwardProtocol || !matchAPIObject(ctx, controlClient, podPath, "Pod", targetPod, podUID) {
			_ = session.Close()
			return nil, errEvidence
		}
		header := http.Header{}
		header.Set("port", "8200")
		header.Set("requestID", "0")
		header.Set("streamType", "error")
		failures, err := session.CreateStream(header)
		if err != nil {
			_ = session.Close()
			return nil, errEvidence
		}
		_ = failures.Close() // Client never writes on the error stream.
		header.Set("streamType", "data")
		stream, err := session.CreateStream(header)
		if err != nil {
			_ = session.Close()
			return nil, errEvidence
		}
		return bridgeOpenBaoStream(stream, failures, session), nil
	}
	return api, nil
}

func bridgeOpenBaoStream(stream io.ReadWriter, failures io.Reader, session io.Closer) net.Conn {
	client, relay := net.Pipe()
	var once sync.Once
	stop := func() { once.Do(func() { _ = relay.Close(); _ = session.Close() }) }
	go func() {
		defer stop()
		_, _ = io.Copy(relay, stream)
	}()
	go func() {
		defer stop()
		_, _ = io.Copy(stream, relay)
	}()
	go func() {
		var failure [1]byte
		if n, _ := failures.Read(failure[:]); n > 0 {
			stop()
		}
	}()
	return client
}

func matchAPIObject(ctx context.Context, client *http.Client, endpoint, kind, name, uid string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false
	}
	response, err := client.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = response.Body.Close() }()
	var obj struct {
		Kind     string `json:"kind"`
		Metadata struct {
			Name     string `json:"name"`
			UID      string `json:"uid"`
			Deleting string `json:"deletionTimestamp"`
		} `json:"metadata"`
	}
	return response.StatusCode == http.StatusOK &&
		json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&obj) == nil &&
		obj.Kind == kind && obj.Metadata.Name == name && obj.Metadata.UID == uid && obj.Metadata.Deleting == ""
}
