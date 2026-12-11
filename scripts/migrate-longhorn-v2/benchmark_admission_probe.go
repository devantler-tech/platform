package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"reflect"
	"slices"

	"github.com/devantler-tech/platform/internal/namespaceinventory"
	"github.com/devantler-tech/platform/internal/strictjson"
)

const benchmarkReferenceFenceMessage = "Benchmark backend references are fenced for retirement"

type benchmarkAdmissionEpoch struct {
	PolicyUID, PolicyVersion, BindingUID, BindingVersion string
}

// Prove the fence for the supplied original reference. Instance and namespace
// fences and the journal still require separate evidence before any delete.
func proveBenchmarkReferenceFenceOnServingAPIs(ctx context.Context, c client, record benchmarkRecord, observed object) error {
	if !activeBenchmarkV1FenceOwner(c, record) {
		return errors.New("the active V1 benchmark does not own this proof")
	}
	policies, err := benchmarkRetirementFences(record)
	if err != nil || record.Phase != "v1" {
		return errors.New("original V1 benchmark reference fence is unverified")
	}
	var policy object
	var probe func(context.Context, *http.Client, *url.URL, benchmarkRecord, object) error
	switch text(observed, "kind") {
	case "PersistentVolume":
		policy, probe = policies[0], probeBenchmarkRetainedPVAdmission
	case "Volume":
		policy, probe = policies[1], probeBenchmarkDetachedBackendAdmission
	default:
		return errors.New("benchmark reference fence received an unsupported resource")
	}
	receipt := record.Fences[text(policy, "metadata", "name")]
	return proveBenchmarkFenceOnServingAPIs(ctx, c, record, policy, receipt, func(ctx context.Context, direct *http.Client, address *url.URL) error {
		return probe(ctx, direct, address, record, observed)
	})
}

func proveBenchmarkFenceOnServingAPIs(ctx context.Context, c client, record benchmarkRecord, policy object, receipt benchmarkFenceReceipt, probe func(context.Context, *http.Client, *url.URL) error) error {
	originalRun := ""
	if record.Recovery != nil {
		originalRun = record.Run
	}
	return proveReferenceFenceOnServingAPIs(ctx, c, record.mutationSource(), originalRun, policy, receipt, probe)
}

func proveReferenceFenceOnServingAPIs(ctx context.Context, c client, source, originalRun string, policy object, receipt benchmarkFenceReceipt, probe func(context.Context, *http.Client, *url.URL) error) error {
	_, err := proveReferenceFenceForRoster(ctx, c, source, originalRun, policy, receipt, nil, probe)
	return err
}

func proveReferenceFenceForRoster(ctx context.Context, c client, source, originalRun string, policy object, receipt benchmarkFenceReceipt, expected []benchmarkAPIServer, probe func(context.Context, *http.Client, *url.URL) error) (benchmarkAdmissionEpoch, error) {
	load := func(ip netip.Addr) (*http.Client, *url.URL, error) {
		return namespaceinventory.LoadBenchmarkAdmissionClient(os.Getenv, ip, originalRun)
	}
	return proveReferenceFenceWithClient(ctx, c, source, policy, receipt, expected, load, probe)
}

func proveReferenceFenceWithClient(ctx context.Context, c client, source string, policy object, receipt benchmarkFenceReceipt, expected []benchmarkAPIServer,
	load func(netip.Addr) (*http.Client, *url.URL, error), probe func(context.Context, *http.Client, *url.URL) error,
) (benchmarkAdmissionEpoch, error) {
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return benchmarkAdmissionEpoch{}, err
	}
	before, err := observeBenchmarkReferenceFence(ctx, c, policy, receipt)
	if err != nil {
		return benchmarkAdmissionEpoch{}, err
	}
	roster, err := observeBenchmarkAPIServers(ctx, c)
	if err != nil {
		return benchmarkAdmissionEpoch{}, err
	}
	if expected != nil && !slices.Equal(expected, roster) {
		return benchmarkAdmissionEpoch{}, errors.New("serving API processes changed between admission proofs")
	}
	if err := verifyBenchmarkProviderEndpoints(ctx, os.Getenv("HCLOUD_TOKEN"), roster); err != nil {
		return benchmarkAdmissionEpoch{}, err
	}
	for _, endpoint := range roster {
		direct, address, err := load(endpoint.ExternalIP)
		if err != nil {
			return benchmarkAdmissionEpoch{}, err
		}
		proof := probe(ctx, direct, address)
		direct.CloseIdleConnections()
		if proof != nil {
			return benchmarkAdmissionEpoch{}, proof
		}
	}
	if err := rebindBenchmarkAPIServers(ctx, c, roster); err != nil {
		return benchmarkAdmissionEpoch{}, err
	}
	bound, err := observeBenchmarkReferenceFence(ctx, c, policy, receipt)
	if err != nil || before != bound {
		return benchmarkAdmissionEpoch{}, errors.New("the benchmark reference fence changed during native admission proof")
	}
	return before, sourceCurrent(ctx, c.run, source)
}

func rebindBenchmarkAPIServers(ctx context.Context, c client, expected []benchmarkAPIServer) error {
	actual, err := observeBenchmarkAPIServers(ctx, c)
	if err != nil || len(expected) != benchmarkControlPlaneCount || !slices.Equal(expected, actual) {
		return errors.New("serving API processes changed during benchmark admission proof")
	}
	return nil
}

func observeBenchmarkReferenceFence(ctx context.Context, c client, desired object, receipt benchmarkFenceReceipt) (benchmarkAdmissionEpoch, error) {
	unverified := errors.New("the exact Deny policy and binding for the original reference are unverified")
	name := text(desired, "metadata", "name")
	policy, err := c.get(ctx, "validatingadmissionpolicies.admissionregistration.k8s.io", "", name, false)
	if err != nil || !matchesOwnedBenchmarkPolicy(policy, desired, receipt.PolicyUID) {
		return benchmarkAdmissionEpoch{}, unverified
	}
	binding, err := c.get(ctx, "validatingadmissionpolicybindings.admissionregistration.k8s.io", "", name, false)
	if err != nil || !matchesOwnedBenchmarkFence(policy, binding, desired, receipt) {
		return benchmarkAdmissionEpoch{}, unverified
	}
	return benchmarkAdmissionEpoch{
		PolicyUID: text(policy, "metadata", "uid"), PolicyVersion: text(policy, "metadata", "resourceVersion"),
		BindingUID: text(binding, "metadata", "uid"), BindingVersion: text(binding, "metadata", "resourceVersion"),
	}, nil
}

func probeBenchmarkRetainedPVAdmission(ctx context.Context, client *http.Client, endpoint *url.URL, record benchmarkRecord, pv object) error {
	unverified := errors.New("the original Retain PV fence is unverified on this API server")
	identity := record.Resources["PersistentVolume"]
	version := text(pv, "metadata", "resourceVersion")
	if verifyRetirementReceipts(record) != nil || benchmarkIdentity(pv) != identity || version == "" ||
		text(pv, "apiVersion") != "v1" || text(pv, "kind") != "PersistentVolume" ||
		text(pv, "spec", "csi", "driver") != "driver.longhorn.io" ||
		text(pv, "spec", "csi", "volumeHandle") != record.Resources["LonghornVolume"].Name ||
		text(pv, "spec", "claimRef", "uid") != record.Resources["PersistentVolumeClaim"].UID ||
		text(pv, "spec", "claimRef", "name") != "fio-data" ||
		text(pv, "spec", "claimRef", "namespace") != record.Namespace ||
		text(pv, "spec", "storageClassName") != record.Resources["StorageClass"].Name ||
		text(pv, "spec", "persistentVolumeReclaimPolicy") != "Retain" {
		return unverified
	}

	path := "/api/v1/persistentvolumes/" + identity.Name
	tested := []object{{"op": "test", "path": "/metadata/uid", "value": identity.UID},
		{"op": "test", "path": "/metadata/resourceVersion", "value": version},
		{"op": "replace", "path": "/spec/persistentVolumeReclaimPolicy", "value": "Retain"}}
	code, raw, err := benchmarkAdmissionDryRun(ctx, client, endpoint, path, tested)
	var admitted object
	if err != nil || code != http.StatusOK || strictjson.Validate(raw, nil) != nil || json.Unmarshal(raw, &admitted) != nil ||
		benchmarkIdentity(admitted) != identity || text(admitted, "apiVersion") != "v1" ||
		text(admitted, "kind") != "PersistentVolume" || !reflect.DeepEqual(value(admitted, "spec"), value(pv, "spec")) {
		return unverified
	}
	tested[2]["value"] = "Delete"
	code, raw, err = benchmarkAdmissionDryRun(ctx, client, endpoint, path, tested)
	name := "lh-benchmark-retire-pv-" + record.Phase + "-" + record.Run
	if err != nil || !benchmarkDenialMatches(code, raw, "", "persistentvolumes", identity.Name, name, name, benchmarkReferenceFenceMessage) {
		return unverified
	}
	return nil
}

func probeBenchmarkDetachedBackendAdmission(ctx context.Context, client *http.Client, endpoint *url.URL, record benchmarkRecord, backend object) error {
	unverified := errors.New("the detached backend fence is unverified on this API server")
	identity := record.Resources["LonghornVolume"]
	const group = "longhorn.io"
	const version = group + "/v1beta2"
	resourceVersion := text(backend, "metadata", "resourceVersion")
	if verifyRetirementReceipts(record) != nil || benchmarkIdentity(backend) != identity || resourceVersion == "" ||
		text(backend, "apiVersion") != version || text(backend, "kind") != "Volume" ||
		text(backend, "spec", "dataEngine") != record.Phase ||
		verifyBenchmarkDetachedBackendState(backend) != nil ||
		verifyRecoveredBackendCascadeCleared(backend) != nil {
		return unverified
	}
	path := "/apis/" + version + "/namespaces/longhorn-system/volumes/" + identity.Name
	tested := []object{
		{"op": "test", "path": "/metadata/uid", "value": identity.UID},
		{"op": "test", "path": "/metadata/resourceVersion", "value": resourceVersion},
		{"op": "replace", "path": "/spec/dataEngine", "value": record.Phase},
	}
	code, raw, err := benchmarkAdmissionDryRun(ctx, client, endpoint, path, tested)
	var admitted object
	if err != nil || code != http.StatusOK || strictjson.Validate(raw, nil) != nil || json.Unmarshal(raw, &admitted) != nil ||
		benchmarkIdentity(admitted) != identity || text(admitted, "apiVersion") != version || text(admitted, "kind") != "Volume" ||
		!reflect.DeepEqual(value(admitted, "spec"), value(backend, "spec")) ||
		verifyBenchmarkDetachedBackendState(admitted) != nil || verifyRecoveredBackendCascadeCleared(admitted) != nil {
		return unverified
	}
	tested[2] = object{"op": "add", "path": "/spec/nodeID", "value": "prod-worker-3"}
	code, raw, err = benchmarkAdmissionDryRun(ctx, client, endpoint, path, tested)
	name := "lh-benchmark-retire-backend-" + record.Phase + "-" + record.Run
	if err != nil || !benchmarkDenialMatches(code, raw, group, "volumes", identity.Name, name, name, benchmarkReferenceFenceMessage) {
		return unverified
	}
	return nil
}

// Keep the native response in bounded memory. The caller accepts only its
// fixed object or admission-policy status and never emits the response.
func benchmarkAdmissionDryRun(ctx context.Context, client *http.Client, endpoint *url.URL, path string, operations []object) (int, []byte, error) {
	return benchmarkAdmissionRequest(ctx, client, endpoint, path, http.MethodPatch, "application/json-patch+json", operations)
}

func benchmarkAdmissionRequest(ctx context.Context, client *http.Client, endpoint *url.URL, path, method, contentType string, body any) (int, []byte, error) {
	const limit = 2 << 20
	unverified := errors.New("native admission dry-run did not return a bounded response")
	if client == nil || endpoint == nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil {
		return 0, nil, unverified
	}
	destination := url.URL{Scheme: "https", Host: endpoint.Host, Path: path, RawQuery: "dryRun=All"}
	payload, err := json.Marshal(body)
	if err != nil {
		return 0, nil, unverified
	}
	req, err := http.NewRequestWithContext(ctx, method, destination.String(), bytes.NewReader(payload))
	if err != nil {
		return 0, nil, unverified
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", contentType)
	res, err := client.Do(req)
	if err != nil {
		return 0, nil, unverified
	}
	raw, readErr := io.ReadAll(io.LimitReader(res.Body, limit+1))
	closeErr := res.Body.Close()
	if readErr != nil || closeErr != nil || len(raw) > limit {
		return 0, nil, unverified
	}
	return res.StatusCode, raw, nil
}
