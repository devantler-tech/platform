package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestRustFSFirstV2RouteRequiresTheWitnessedContainer(t *testing.T) {
	for _, restarted := range []bool{false, true} {
		t.Run(map[bool]string{false: "witnessed", true: "restarted in the same Pod"}[restarted], func(t *testing.T) {
			_, r := rustFSActivationFixture(t)
			r.Phase = "v2-verified"
			r.RetainedClaimFence.BindingUID = rustFSFixtureUID(31)
			pod := rustFSServingFixture().pods[0]
			r.ServingPod = benchmarkIdentity(pod)
			container := value(pod, "spec", "containers").([]any)[0].(object)
			for _, volume := range value(pod, "spec", "volumes").([]any) {
				if claim := valueObject(volume.(object), "persistentVolumeClaim"); text(claim, "claimName") == rustFSClaim {
					claim["claimName"] = rustFSTarget
				}
			}
			original, err := rustFSRunningProcess(pod)
			if err != nil || text(container, "name") != rustFSWorkload {
				t.Fatal("invalid fixture", err)
			}
			r.ServingContainer = original.Container
			if restarted {
				value(pod, "status", "containerStatuses").([]any)[0].(object)["containerID"] = "containerd://" + strings.Repeat("d", 64)
			}
			selector := rustFSServiceTarget()
			selector[rustFSServiceHold] = r.Run
			service := rustFSObject("v1", "Service", rustFSNamespace, rustFSWorkload, 29,
				object{"type": "ClusterIP", "clusterIP": "10.96.0.10", "selector": selector}, nil)
			valueObject(service, "metadata")["annotations"] = object{
				"meta.helm.sh/release-name": rustFSRelease, "meta.helm.sh/release-namespace": rustFSNamespace,
				rustFSServiceHold: r.Run + ":" + r.Source,
			}
			patched := false
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if program == "git" {
					return []byte(r.AttemptSource + "\trefs/heads/main\n"), nil
				}
				cmd := strings.Join(args[2:], " ")
				switch {
				case cmd == "get service rustfs --output=json --namespace=ate-system":
					return json.Marshal(service)
				case cmd == "get pod "+r.ServingPod.Name+" --output=json --namespace=ate-system --ignore-not-found":
					return json.Marshal(pod)
				case strings.HasPrefix(cmd, "patch service rustfs "):
					patched = true
					if !strings.Contains(string(data), r.Service.UID) {
						t.Fatalf("the patch must compare the exact Service: %s", data)
					}
					return nil, nil
				default:
					t.Fatalf("unexpected command: %s %v", program, args)
					return nil, nil
				}
			}}
			err = c.openRustFSServiceToVerifiedV2(t.Context(), r)
			if restarted {
				if patched || !errors.Is(err, errRustFSV2ProcessChanged) {
					t.Fatalf("a new container must not receive the old witness: patched=%t, err=%v", patched, err)
				}
			} else if err != nil || !patched {
				t.Fatalf("the witnessed writer must be eligible: patched=%t, err=%v", patched, err)
			}
		})
	}
}

func TestRustFSServiceFenceAcceptsOnlyTheOwnedSelector(t *testing.T) {
	tests := []struct {
		name        string
		change      func(object, rustFSCopyRecord)
		wantPaused  bool
		wantRefusal bool
	}{
		{name: "the normal Helm selector"},
		{name: "the owned hold", wantPaused: true, change: func(service object, r rustFSCopyRecord) {
			valueObject(service, "metadata", "annotations")[rustFSServiceHold] = r.Run + ":" + r.Source
			valueObject(service, "spec", "selector")[rustFSServiceHold] = r.Run
		}},
		{name: "a different Service UID", wantRefusal: true, change: func(service object, _ rustFSCopyRecord) {
			valueObject(service, "metadata")["uid"] = rustFSFixtureUID(30)
		}},
		{name: "a foreign hold", wantRefusal: true, change: func(service object, r rustFSCopyRecord) {
			valueObject(service, "metadata", "annotations")[rustFSServiceHold] = "different"
			valueObject(service, "spec", "selector")[rustFSServiceHold] = r.Run
		}},
		{name: "a changed selector", wantRefusal: true, change: func(service object, _ rustFSCopyRecord) {
			valueObject(service, "spec", "selector")["app"] = "different"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, r := rustFSActivationFixture(t)
			service := rustFSObject("v1", "Service", rustFSNamespace, rustFSWorkload, 29,
				object{"type": "ClusterIP", "clusterIP": "10.96.0.10", "selector": rustFSServiceTarget()}, nil)
			valueObject(service, "metadata")["annotations"] = object{
				"meta.helm.sh/release-name": rustFSRelease, "meta.helm.sh/release-namespace": rustFSNamespace,
			}
			if tt.change != nil {
				tt.change(service, r)
			}
			paused, err := rustFSServiceFenceState(service, r.Service, r.Run, r.Source)
			if paused != tt.wantPaused || (err != nil) != tt.wantRefusal {
				t.Fatalf("unexpected hold state: paused=%t error=%v", paused, err)
			}
		})
	}
}

func TestRustFSCopyRecognizesNativeEmptyEndpointSlices(t *testing.T) {
	for _, tc := range []struct {
		name      string
		endpoints any
		omit      bool
		unbound   bool
		refuse    bool
	}{
		{name: "native empty EndpointSlice encodes endpoints as null"},
		{name: "an explicit empty array", endpoints: []any{}},
		{name: "a missing endpoints field", omit: true, refuse: true},
		{name: "null from an unverified slice", unbound: true, refuse: true},
		{name: "a malformed endpoint collection", endpoints: object{}, refuse: true},
		{name: "a ready endpoint", endpoints: []any{object{"conditions": object{"ready": true}}}, refuse: true},
		{name: "a terminating endpoint still serving", endpoints: []any{object{
			"conditions": object{"ready": false, "serving": true, "terminating": true},
		}}, refuse: true},
		{name: "indeterminate readiness", endpoints: []any{object{"conditions": object{"serving": false}}}, refuse: true},
		{name: "an explicitly non-serving endpoint", endpoints: []any{object{
			"conditions": object{"ready": false, "serving": false},
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slice := rustFSObject("discovery.k8s.io/v1", "EndpointSlice", rustFSNamespace, "rustfs-placeholder", 45, nil, nil)
			valueObject(slice, "metadata")["labels"] = object{
				"kubernetes.io/service-name": rustFSWorkload, "endpointslice.kubernetes.io/managed-by": "endpointslice-controller.k8s.io",
			}
			slice["addressType"] = "IPv4"
			slice["ports"] = nil
			if tc.unbound {
				delete(valueObject(slice, "metadata"), "resourceVersion")
			}
			if !tc.omit {
				slice["endpoints"] = tc.endpoints
			}
			c := client{context: "oidc@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if data != nil || program != "kubectl" ||
					strings.Join(args, " ") != "--context=oidc@prod --request-timeout=20s get endpointslices.discovery.k8s.io --output=json --namespace=ate-system" {
					t.Fatalf("unexpected EndpointSlice observation: %s %v", program, args)
				}
				return json.Marshal(object{"apiVersion": "discovery.k8s.io/v1", "kind": "EndpointSliceList", "items": []object{slice}})
			}}
			err := c.verifyRustFSCopyNoReadyEndpoint(t.Context())
			if (err != nil) != tc.refuse {
				t.Fatalf("unexpected drain verification result: %v", err)
			}
		})
	}
}
