package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestServiceRequiresExactIdentityAndExposure(t *testing.T) {
	const uid = "00000000-0000-4000-8000-000000000001"
	sum := sha256.Sum256([]byte(uid))
	fingerprint := hex.EncodeToString(sum[:])
	raw := `{
	  "metadata": {
	    "name":"github-upstream", "namespace":"kagent-credentials", "uid":"` + uid + `","resourceVersion":"41",
	    "annotations":{"kustomize.toolkit.fluxcd.io/prune":"disabled"},
	    "labels":{"kustomize.toolkit.fluxcd.io/name":"infrastructure","kustomize.toolkit.fluxcd.io/namespace":"flux-system"}
	  },
	  "spec":{
	    "type":"ClusterIP","clusterIP":"10.0.0.1","selector":{"app.kubernetes.io/name":"model-proxy"},
	    "ports":[{"name":"github-upstream","protocol":"TCP","port":8082,"targetPort":"github-upstream"}]
	  }}`
	cases := []struct {
		name, old, updated string
		allowed            bool
	}{
		{name: "exact identity", allowed: true},
		{name: "replacement", old: uid, updated: "00000000-0000-4000-8000-000000000002"},
		{name: "API precondition unavailable", old: `"41"`, updated: `""`},
		{name: "new port", old: "8082", updated: "8083"},
		{name: "new owner or finalizer", old: `"resourceVersion":"41"`, updated: `"resourceVersion":"41","finalizers":["example.test/finalizer"]`},
		{name: "different Flux policy", old: `"disabled"`, updated: `"enabled"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := raw
			if tc.old != "" {
				data = strings.ReplaceAll(data, tc.old, tc.updated)
			}
			var service resource
			if err := json.Unmarshal([]byte(data), &service); err != nil {
				t.Fatal(err)
			}
			if err := checkService(service, fingerprint); (err == nil) != tc.allowed {
				t.Fatalf("got %v, allowed %t", err, tc.allowed)
			}
		})
	}
}

func TestReadyEndpointDoesNotExcuseAResolvedPort(t *testing.T) {
	var service resource
	service.Metadata.UID = "service-uid"
	raw := `{"metadata":{},"items":[{"metadata":{"ownerReferences":[{"apiVersion":"v1","kind":"Service","name":"github-upstream","uid":"service-uid"}]},"ports":[{"port":8082}],"endpoints":[{"conditions":{"ready":true}}]}]}`
	calls := 0
	call := func(_ context.Context, body []byte, args ...string) ([]byte, error) {
		calls++
		if body != nil || args[0] != "get" {
			return nil, errors.New("unexpected mutation")
		}
		return []byte(raw), nil
	}
	err := checkBackends(context.Background(), call, service)
	if err == nil || !strings.Contains(err.Error(), "resolved ports") || calls != 1 {
		t.Fatalf("got %v after %d calls", err, calls)
	}
}

func TestDeleteUsesIdentityAndVersion(t *testing.T) {
	var service resource
	service.Metadata.UID = "service-uid"
	service.Metadata.ResourceVersion = "4098"
	call := func(_ context.Context, body []byte, args ...string) ([]byte, error) {
		if len(args) != 4 || args[0] != "delete" || args[1] != "--raw="+servicePath || args[2] != "-f" || args[3] != "-" {
			t.Fatalf("unexpected operation %q", args)
		}
		var options struct {
			APIVersion, Kind string
			Preconditions    struct{ UID, ResourceVersion string }
		}
		if err := json.Unmarshal(body, &options); err != nil {
			t.Fatal(err)
		}
		if options.APIVersion != "v1" || options.Kind != "DeleteOptions" || options.Preconditions.UID != "service-uid" || options.Preconditions.ResourceVersion != "4098" {
			t.Fatalf("wrong preconditions: %+v", options)
		}
		return nil, nil
	}
	if err := deleteService(context.Background(), call, service); err != nil {
		t.Fatal(err)
	}
}
