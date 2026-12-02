package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

const prepareRun = "5678"
const prepareNamespaceUID = "10000000-0000-4000-8000-000000000001"
const preparePolicyUID = "10000000-0000-4000-8000-000000000002"

func TestPreparePairedHoldInstallsIsolationBeforeReader(t *testing.T) {
	f := &pairedPrepareFixture{}
	k := f.client(t)
	uid, err := k.createPairedNamespace(prepareRun)
	if err != nil || uid != prepareNamespaceUID || !reflect.DeepEqual(f.created, []string{"Namespace"}) {
		t.Fatalf("namespace receipt invalid: %q, %v, %v", uid, err, f.created)
	}
	hold, err := k.installPairedHold(prepareRun, uid)
	want := []string{"Namespace", "CiliumNetworkPolicy", "ServiceAccount", "Role", "RoleBinding", "ClusterRole", "ClusterRoleBinding"}
	if err != nil || hold.NamespaceUID != prepareNamespaceUID || hold.Policy != (pairedRestoreRevision{UID: preparePolicyUID, Generation: 1}) ||
		!reflect.DeepEqual(f.created, want) || f.policyReads < 2 {
		t.Fatalf("hold was not verified: %+v, %v, %v", hold, err, f.created)
	}
}

func TestPreparePairedHoldRefusesReplacementsAndIncompleteRBAC(t *testing.T) {
	for _, test := range []struct {
		fault  string
		writes int
	}{
		{fault: "namespace replaced", writes: 1},
		{fault: "policy drift", writes: 2},
		{fault: "reader role widened", writes: 6},
		{fault: "reader changed after installation", writes: 7},
		{fault: "final policy drift", writes: 7},
	} {
		t.Run(test.fault, func(t *testing.T) {
			f := &pairedPrepareFixture{fault: test.fault}
			k := f.client(t)
			if _, err := k.createPairedNamespace(prepareRun); err != nil {
				t.Fatal(err)
			}
			hold, err := k.installPairedHold(prepareRun, prepareNamespaceUID)
			if !errors.Is(err, errRefused) || hold != (pairedFixtureHold{}) || len(f.created) != test.writes {
				t.Fatalf("unexpected setup result: %+v, %v, %v", hold, err, f.created)
			}
		})
	}
}

type pairedPrepareFixture struct {
	fault       string
	created     []string
	resources   map[string]object
	policyReads int
}

func (f *pairedPrepareFixture) client(t *testing.T) client {
	f.resources = make(map[string]object)
	return client{ctx: t.Context(), command: func(_ context.Context, args []string, input []byte) ([]byte, error) {
		const ns = "portal-recovery-5678"
		suffix := strings.Join(args[3:], " ")
		switch suffix {
		case "create -f - -o json":
			var resource object
			if json.Unmarshal(input, &resource) != nil {
				t.Fatal("invalid created resource")
			}
			kind := str(resource, "kind")
			if f.resources[kind] != nil {
				t.Fatalf("duplicate create of %s", kind)
			}
			f.created = append(f.created, kind)
			f.resources[kind] = resource
			meta := resource["metadata"].(object)
			switch kind {
			case "Namespace":
				meta["uid"] = prepareNamespaceUID
				resource["status"] = object{"phase": "Active"}
			case "CiliumNetworkPolicy":
				meta["uid"] = preparePolicyUID
				meta["generation"] = 1
			case "ClusterRole":
				if f.fault == "reader role widened" {
					resource["rules"] = []object{{"verbs": []string{"*"}}}
				}
			}
			return json.Marshal(resource)
		case "get namespaces " + ns + " --ignore-not-found=true -o json":
			resource := f.resources["Namespace"]
			if f.fault == "namespace replaced" {
				resource["metadata"].(object)["uid"] = "10000000-0000-4000-8000-000000000009"
			}
			return json.Marshal(resource)
		case "--namespace " + ns + " get ciliumnetworkpolicies.cilium.io restore-isolation --ignore-not-found=true -o json":
			f.policyReads++
			resource := f.resources["CiliumNetworkPolicy"]
			if f.fault == "policy drift" || f.fault == "final policy drift" && f.policyReads >= 2 {
				resource["metadata"].(object)["generation"] = 2
			}
			return json.Marshal(resource)
		default:
			kind := map[string]string{
				"--namespace " + ns + " get serviceaccounts removal-replay --ignore-not-found=true -o json":                        "ServiceAccount",
				"--namespace " + ns + " get roles.rbac.authorization.k8s.io removal-replay --ignore-not-found=true -o json":        "Role",
				"--namespace " + ns + " get rolebindings.rbac.authorization.k8s.io removal-replay --ignore-not-found=true -o json": "RoleBinding",
				"get clusterroles.rbac.authorization.k8s.io " + ns + " --ignore-not-found=true -o json":                            "ClusterRole",
				"get clusterrolebindings.rbac.authorization.k8s.io " + ns + " --ignore-not-found=true -o json":                     "ClusterRoleBinding",
			}[suffix]
			if kind == "" {
				t.Fatalf("unexpected API call %q", args)
			}
			resource := f.resources[kind]
			if kind == "ClusterRole" && f.fault == "reader changed after installation" {
				resource["rules"] = []object{{"verbs": []string{"*"}}}
			}
			return json.Marshal(resource)
		}
	}}
}
